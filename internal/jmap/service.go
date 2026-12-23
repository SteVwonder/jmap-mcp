package jmap

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	DefaultSearchLimit       = 20
	MaxSearchLimit           = 100
	DefaultReadBodyChars     = 50_000
	MaxReadBodyChars         = 200_000
	DefaultThreadBodyChars   = 20_000
	MaxThreadBodyChars       = 100_000
	maxBodyValueBytesPerPart = 256 * 1024 // 256 KiB per JMAP body part
)

// ErrAccessDenied is returned when an email, thread, folder, or attachment is
// not found or outside the configured folder allowlist. The message is
// deliberately uniform so callers cannot probe whether a disallowed ID exists.
var ErrAccessDenied = errors.New("resource not found or not accessible within allowed folders")

// Service provides strictly folder-scoped email operations over JMAP.
// Read-only by default; narrow archive-only moves can be enabled via ServiceOptions.AllowArchive.
type Service struct {
	client             *Client
	cache              *AllowlistCache
	maxAttachmentBytes int64
	allowArchive       bool
}

// ServiceOptions configures a JMAP Service.
type ServiceOptions struct {
	Client             *Client
	AllowedFolders     []string
	AllowArchive       bool
	ArchiveFolder      string
	CacheTTL           time.Duration
	MaxAttachmentBytes int64
}

// NewService creates a new folder-scoped JMAP Service.
func NewService(opts ServiceOptions) (*Service, error) {
	if opts.Client == nil {
		return nil, errors.New("jmap client is required")
	}
	if opts.AllowArchive && !opts.Client.allowArchive {
		return nil, errors.New("jmap client must have AllowArchive enabled when ServiceOptions.AllowArchive is true")
	}
	if opts.MaxAttachmentBytes <= 0 {
		return nil, fmt.Errorf("max attachment bytes must be positive, got %d", opts.MaxAttachmentBytes)
	}
	cache, err := NewAllowlistCacheWithArchive(opts.Client, opts.AllowedFolders, opts.AllowArchive, opts.ArchiveFolder, opts.CacheTTL)
	if err != nil {
		return nil, err
	}
	return &Service{
		client:             opts.Client,
		cache:              cache,
		maxAttachmentBytes: opts.MaxAttachmentBytes,
		allowArchive:       opts.AllowArchive,
	}, nil
}

// ArchiveEnabled reports whether opt-in email archival is enabled on this service.
func (s *Service) ArchiveEnabled() bool {
	return s.allowArchive
}

// Initialize eagerly discovers the JMAP session and validates that all configured
// allowed folders exist. Call this at startup to fail fast on invalid credentials
// or misconfigured folder paths.
func (s *Service) Initialize(ctx context.Context) (*AllowlistSnapshot, error) {
	if _, err := s.client.DiscoverSession(ctx); err != nil {
		return nil, err
	}
	return s.cache.Refresh(ctx)
}

// FolderSummary is the sanitized mailbox representation returned by ListFolders.
type FolderSummary struct {
	Path          string `json:"path"`
	ID            string `json:"id"`
	Name          string `json:"name"`
	Role          string `json:"role,omitempty"`
	TotalEmails   int    `json:"totalEmails"`
	UnreadEmails  int    `json:"unreadEmails"`
	TotalThreads  int    `json:"totalThreads"`
	UnreadThreads int    `json:"unreadThreads"`
}

// ListFolders returns only the mailboxes resolved in the allowlist.
func (s *Service) ListFolders(ctx context.Context) ([]FolderSummary, error) {
	snap, err := s.cache.Get(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]FolderSummary, 0, len(snap.Folders))
	for _, af := range snap.Folders {
		role := ""
		if af.Mailbox.Role != nil {
			role = *af.Mailbox.Role
		}
		out = append(out, FolderSummary{
			Path:          af.Path,
			ID:            af.Mailbox.ID,
			Name:          af.Mailbox.Name,
			Role:          role,
			TotalEmails:   af.Mailbox.TotalEmails,
			UnreadEmails:  af.Mailbox.UnreadEmails,
			TotalThreads:  af.Mailbox.TotalThreads,
			UnreadThreads: af.Mailbox.UnreadThreads,
		})
	}
	return out, nil
}

// SearchParams defines typed, safe search inputs for SearchEmails.
type SearchParams struct {
	Folder        string
	Query         string
	From          string
	To            string
	CC            string
	Subject       string
	Body          string
	HasAttachment *bool
	Unread        *bool
	Before        string
	After         string
	Limit         int
	Offset        int
}

// EmailSummary is the sanitized search result metadata for an email.
type EmailSummary struct {
	ID            string         `json:"id"`
	ThreadID      string         `json:"threadId"`
	Folders       []string       `json:"folders"`
	Subject       string         `json:"subject"`
	From          []EmailAddress `json:"from,omitempty"`
	To            []EmailAddress `json:"to,omitempty"`
	CC            []EmailAddress `json:"cc,omitempty"`
	ReceivedAt    string         `json:"receivedAt"`
	Preview       string         `json:"preview,omitempty"`
	HasAttachment bool           `json:"hasAttachment"`
	Unread        bool           `json:"unread"`
	Size          int64          `json:"size"`
}

// SearchResult contains paginated search results restricted to allowed folders.
type SearchResult struct {
	Emails  []EmailSummary `json:"emails"`
	Total   int            `json:"total"`
	Offset  int            `json:"offset"`
	Limit   int            `json:"limit"`
	HasMore bool           `json:"hasMore"`
}

// SearchEmails queries emails strictly scoped to the configured folder allowlist
// using a structured JMAP FilterOperator: AND(OR(inMailbox: allowed_1, ...), userFilter).
// Every returned email is also post-verified against the allowlist before returning.
func (s *Service) SearchEmails(ctx context.Context, params SearchParams) (*SearchResult, error) {
	snap, err := s.cache.Get(ctx)
	if err != nil {
		return nil, err
	}

	limit := params.Limit
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	if limit > MaxSearchLimit {
		limit = MaxSearchLimit
	}
	if params.Offset < 0 {
		return nil, errors.New("offset must be non-negative")
	}

	if params.Before != "" {
		if _, err := time.Parse(time.RFC3339, params.Before); err != nil {
			return nil, fmt.Errorf("invalid before timestamp %q: expected RFC3339 (e.g. 2026-01-01T00:00:00Z)", params.Before)
		}
	}
	if params.After != "" {
		if _, err := time.Parse(time.RFC3339, params.After); err != nil {
			return nil, fmt.Errorf("invalid after timestamp %q: expected RFC3339 (e.g. 2026-01-01T00:00:00Z)", params.After)
		}
	}

	// Determine target mailbox IDs strictly within the allowlist.
	var targetMailboxIDs []string
	if folder := strings.TrimSpace(params.Folder); folder != "" {
		af, ok := snap.ByPath[folder]
		if !ok {
			return nil, fmt.Errorf("%w: folder %q is not in the allowlist", ErrAccessDenied, folder)
		}
		targetMailboxIDs = []string{af.Mailbox.ID}
	} else {
		targetMailboxIDs = snap.SortedIDs
	}

	filter := buildScopedSearchFilter(targetMailboxIDs, params)

	accountID := s.client.AccountID()
	resp, err := s.client.Call(
		ctx,
		Invocation{
			Name: "Email/query",
			Args: map[string]any{
				"accountId": accountID,
				"filter":    filter,
				"sort": []Comparator{
					{Property: "receivedAt", IsAscending: false},
				},
				"position":       params.Offset,
				"limit":          limit,
				"calculateTotal": true,
			},
			CallID: "q0",
		},
		Invocation{
			Name: "Email/get",
			Args: map[string]any{
				"accountId": accountID,
				"#ids": ResultReference{
					ResultOf: "q0",
					Name:     "Email/query",
					Path:     "/ids",
				},
				"properties": []string{
					"id", "threadId", "mailboxIds", "keywords", "size",
					"receivedAt", "from", "to", "cc", "subject", "preview", "hasAttachment",
				},
			},
			CallID: "g0",
		},
	)
	if err != nil {
		return nil, err
	}

	var qResp EmailQueryResponse
	if err := decodeMethodResponse(resp, "q0", "Email/query", &qResp); err != nil {
		return nil, err
	}
	var gResp EmailGetResponse
	if err := decodeMethodResponse(resp, "g0", "Email/get", &gResp); err != nil {
		return nil, err
	}

	// Index fetched emails by ID so we preserve the sort order returned by Email/query.
	emailByID := make(map[string]Email, len(gResp.List))
	for _, em := range gResp.List {
		emailByID[em.ID] = em
	}

	// If a specific folder was requested, enforce that specific mailbox ID on post-check too.
	allowedTargetIDs := make(map[string]struct{}, len(targetMailboxIDs))
	for _, id := range targetMailboxIDs {
		allowedTargetIDs[id] = struct{}{}
	}

	summaries := make([]EmailSummary, 0, len(qResp.IDs))
	for _, id := range qResp.IDs {
		em, ok := emailByID[id]
		if !ok {
			continue
		}
		// Defense-in-depth fail-closed post-verification.
		if !snap.ContainsAny(em.MailboxIDs) || !matchesTargetMailboxes(em.MailboxIDs, allowedTargetIDs) {
			continue
		}
		summaries = append(summaries, EmailSummary{
			ID:            em.ID,
			ThreadID:      em.ThreadID,
			Folders:       snap.AllowedPathsFor(em.MailboxIDs),
			Subject:       em.Subject,
			From:          em.From,
			To:            em.To,
			CC:            em.CC,
			ReceivedAt:    em.ReceivedAt,
			Preview:       em.Preview,
			HasAttachment: em.HasAttachment,
			Unread:        !em.Keywords["$seen"],
			Size:          em.Size,
		})
	}

	total := len(summaries)
	if qResp.Total != nil {
		total = *qResp.Total
		if dropped := len(qResp.IDs) - len(summaries); dropped > 0 {
			total -= dropped
			if total < len(summaries) {
				total = len(summaries)
			}
		}
	}
	hasMore := params.Offset+len(qResp.IDs) < total

	return &SearchResult{
		Emails:  summaries,
		Total:   total,
		Offset:  params.Offset,
		Limit:   limit,
		HasMore: hasMore,
	}, nil
}

// buildScopedSearchFilter constructs a structured JMAP FilterOperator:
// AND(OR(inMailbox: id_1, ...), userFilter).
// Because userFilter is built exclusively from typed FilterCondition fields
// (and never contains inMailbox/inMailboxOtherThan or raw JSON), caller queries
// cannot escape the allowed mailbox set.
func buildScopedSearchFilter(allowedMailboxIDs []string, params SearchParams) FilterOperator {
	mailboxConditions := make([]Filter, 0, len(allowedMailboxIDs))
	for _, id := range allowedMailboxIDs {
		mailboxConditions = append(mailboxConditions, FilterCondition{InMailbox: id})
	}

	scopeClause := FilterOperator{
		Operator:   "OR",
		Conditions: mailboxConditions,
	}

	userCond, hasUserFilter := buildUserFilterCondition(params)
	conditions := []Filter{scopeClause}
	if hasUserFilter {
		conditions = append(conditions, userCond)
	}

	return FilterOperator{
		Operator:   "AND",
		Conditions: conditions,
	}
}

func buildUserFilterCondition(params SearchParams) (FilterCondition, bool) {
	var cond FilterCondition
	var used bool

	if v := strings.TrimSpace(params.Query); v != "" {
		cond.Text = v
		used = true
	}
	if v := strings.TrimSpace(params.From); v != "" {
		cond.From = v
		used = true
	}
	if v := strings.TrimSpace(params.To); v != "" {
		cond.To = v
		used = true
	}
	if v := strings.TrimSpace(params.CC); v != "" {
		cond.CC = v
		used = true
	}
	if v := strings.TrimSpace(params.Subject); v != "" {
		cond.Subject = v
		used = true
	}
	if v := strings.TrimSpace(params.Body); v != "" {
		cond.Body = v
		used = true
	}
	if params.HasAttachment != nil {
		v := *params.HasAttachment
		cond.HasAttachment = &v
		used = true
	}
	if params.Unread != nil {
		if *params.Unread {
			cond.NotKeyword = "$seen"
		} else {
			cond.HasKeyword = "$seen"
		}
		used = true
	}
	if v := strings.TrimSpace(params.Before); v != "" {
		cond.Before = v
		used = true
	}
	if v := strings.TrimSpace(params.After); v != "" {
		cond.After = v
		used = true
	}

	return cond, used
}

func matchesTargetMailboxes(mailboxIDs map[string]bool, target map[string]struct{}) bool {
	for id, present := range mailboxIDs {
		if !present {
			continue
		}
		if _, ok := target[id]; ok {
			return true
		}
	}
	return false
}

// ReadEmailParams configures ReadEmail.
type ReadEmailParams struct {
	EmailID      string
	IncludeHTML  bool
	MaxBodyChars int
}

// AttachmentMeta describes an attachment on a verified allowed email.
type AttachmentMeta struct {
	BlobID      string `json:"blobId"`
	PartID      string `json:"partId,omitempty"`
	Name        string `json:"name,omitempty"`
	Type        string `json:"type,omitempty"`
	Size        int64  `json:"size"`
	Disposition string `json:"disposition,omitempty"`
}

// EmailDetail is the sanitized full representation of an email in an allowed folder.
type EmailDetail struct {
	ID          string           `json:"id"`
	ThreadID    string           `json:"threadId"`
	Folders     []string         `json:"folders"`
	Subject     string           `json:"subject"`
	From        []EmailAddress   `json:"from,omitempty"`
	To          []EmailAddress   `json:"to,omitempty"`
	CC          []EmailAddress   `json:"cc,omitempty"`
	ReplyTo     []EmailAddress   `json:"replyTo,omitempty"`
	ReceivedAt  string           `json:"receivedAt"`
	SentAt      string           `json:"sentAt,omitempty"`
	MessageID   []string         `json:"messageId,omitempty"`
	Unread      bool             `json:"unread"`
	Size        int64            `json:"size"`
	TextBody    string           `json:"textBody,omitempty"`
	HTMLBody    string           `json:"htmlBody,omitempty"`
	Truncated   bool             `json:"truncated,omitempty"`
	Attachments []AttachmentMeta `json:"attachments,omitempty"`
}

// ReadEmail fetches a single email by ID and verifies its mailboxIds overlap
// the allowed folder set before returning any content.
func (s *Service) ReadEmail(ctx context.Context, params ReadEmailParams) (*EmailDetail, error) {
	emailID := strings.TrimSpace(params.EmailID)
	if emailID == "" {
		return nil, errors.New("email_id is required")
	}

	snap, err := s.cache.Get(ctx)
	if err != nil {
		return nil, err
	}

	maxChars := params.MaxBodyChars
	if maxChars <= 0 {
		maxChars = DefaultReadBodyChars
	}
	if maxChars > MaxReadBodyChars {
		maxChars = MaxReadBodyChars
	}

	emails, err := s.getEmailsFull(ctx, []string{emailID})
	if err != nil {
		return nil, err
	}

	if len(emails) != 1 || emails[0].ID != emailID || !snap.ContainsAny(emails[0].MailboxIDs) {
		return nil, ErrAccessDenied
	}

	detail := buildEmailDetail(emails[0], snap, params.IncludeHTML, maxChars)
	return &detail, nil
}

// ReadThreadParams configures ReadThread.
type ReadThreadParams struct {
	ThreadID     string
	IncludeHTML  bool
	MaxBodyChars int
}

// ThreadDetail contains only the allowlisted emails belonging to a thread.
type ThreadDetail struct {
	ThreadID string        `json:"threadId"`
	Emails   []EmailDetail `json:"emails"`
}

// ReadThread fetches a thread by ID and strips any emails whose mailboxIds do
// not overlap the allowed folder set. If no emails in the thread are allowed,
// returns ErrAccessDenied.
func (s *Service) ReadThread(ctx context.Context, params ReadThreadParams) (*ThreadDetail, error) {
	threadID := strings.TrimSpace(params.ThreadID)
	if threadID == "" {
		return nil, errors.New("thread_id is required")
	}

	snap, err := s.cache.Get(ctx)
	if err != nil {
		return nil, err
	}

	maxChars := params.MaxBodyChars
	if maxChars <= 0 {
		maxChars = DefaultThreadBodyChars
	}
	if maxChars > MaxThreadBodyChars {
		maxChars = MaxThreadBodyChars
	}

	resp, err := s.client.Call(ctx, Invocation{
		Name: "Thread/get",
		Args: map[string]any{
			"accountId": s.client.AccountID(),
			"ids":       []string{threadID},
		},
		CallID: "t0",
	})
	if err != nil {
		return nil, err
	}

	var tResp ThreadGetResponse
	if err := decodeMethodResponse(resp, "t0", "Thread/get", &tResp); err != nil {
		return nil, err
	}
	if len(tResp.List) == 0 || len(tResp.List[0].EmailIDs) == 0 {
		return nil, ErrAccessDenied
	}

	thread := tResp.List[0]
	emails, err := s.getEmailsFull(ctx, thread.EmailIDs)
	if err != nil {
		return nil, err
	}

	byID := make(map[string]Email, len(emails))
	for _, em := range emails {
		byID[em.ID] = em
	}

	allowed := make([]EmailDetail, 0, len(thread.EmailIDs))
	for _, eid := range thread.EmailIDs {
		em, ok := byID[eid]
		if !ok {
			continue
		}
		// Strip disallowed emails from cross-folder threads.
		if !snap.ContainsAny(em.MailboxIDs) {
			continue
		}
		allowed = append(allowed, buildEmailDetail(em, snap, params.IncludeHTML, maxChars))
	}

	if len(allowed) == 0 {
		return nil, ErrAccessDenied
	}

	sort.SliceStable(allowed, func(i, j int) bool {
		return allowed[i].ReceivedAt < allowed[j].ReceivedAt
	})

	return &ThreadDetail{
		ThreadID: thread.ID,
		Emails:   allowed,
	}, nil
}

// ReadAttachmentParams configures ReadAttachment.
// Both EmailID and BlobID are required so folder scoping is verified on the
// owning email before downloading the attachment blob.
type ReadAttachmentParams struct {
	EmailID string
	BlobID  string
}

// AttachmentContent is the returned attachment metadata and payload.
type AttachmentContent struct {
	EmailID  string `json:"emailId"`
	BlobID   string `json:"blobId"`
	Name     string `json:"name,omitempty"`
	Type     string `json:"type"`
	Size     int64  `json:"size"`
	Encoding string `json:"encoding"` // "utf-8" or "base64"
	Content  string `json:"content"`
}

// ReadAttachment verifies that email_id is within an allowed folder AND that
// blob_id is an attachment belonging to that email before downloading the blob.
func (s *Service) ReadAttachment(ctx context.Context, params ReadAttachmentParams) (*AttachmentContent, error) {
	emailID := strings.TrimSpace(params.EmailID)
	blobID := strings.TrimSpace(params.BlobID)
	if emailID == "" {
		return nil, errors.New("email_id is required")
	}
	if blobID == "" {
		return nil, errors.New("blob_id is required")
	}

	snap, err := s.cache.Get(ctx)
	if err != nil {
		return nil, err
	}

	resp, err := s.client.Call(ctx, Invocation{
		Name: "Email/get",
		Args: map[string]any{
			"accountId":  s.client.AccountID(),
			"ids":        []string{emailID},
			"properties": []string{"id", "mailboxIds", "attachments"},
		},
		CallID: "a0",
	})
	if err != nil {
		return nil, err
	}

	var gResp EmailGetResponse
	if err := decodeMethodResponse(resp, "a0", "Email/get", &gResp); err != nil {
		return nil, err
	}
	if len(gResp.List) != 1 || gResp.List[0].ID != emailID || !snap.ContainsAny(gResp.List[0].MailboxIDs) {
		return nil, ErrAccessDenied
	}

	var matched *EmailBodyPart
	for i := range gResp.List[0].Attachments {
		att := &gResp.List[0].Attachments[i]
		if att.BlobID == blobID {
			matched = att
			break
		}
	}
	if matched == nil {
		return nil, ErrAccessDenied
	}

	if matched.Size > s.maxAttachmentBytes {
		return nil, fmt.Errorf("attachment %q exceeds maximum allowed size (%d > %d bytes)", matched.Name, matched.Size, s.maxAttachmentBytes)
	}

	contentType := matched.Type
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	data, err := s.client.DownloadBlob(ctx, matched.BlobID, matched.Name, contentType, s.maxAttachmentBytes)
	if err != nil {
		return nil, err
	}

	encoding := "base64"
	content := ""
	if isTextMIME(contentType) && utf8.Valid(data) {
		encoding = "utf-8"
		content = string(data)
	} else {
		content = base64.StdEncoding.EncodeToString(data)
	}

	return &AttachmentContent{
		EmailID:  emailID,
		BlobID:   matched.BlobID,
		Name:     matched.Name,
		Type:     contentType,
		Size:     int64(len(data)),
		Encoding: encoding,
		Content:  content,
	}, nil
}

// ArchiveEmailParams configures ArchiveEmail.
type ArchiveEmailParams struct {
	EmailID string
}

// ArchiveResult describes the outcome of archiving an email.
type ArchiveResult struct {
	EmailID         string   `json:"emailId"`
	ArchiveFolder   string   `json:"archiveFolder"`
	RemovedFrom     []string `json:"removedFrom,omitempty"`
	Archived        bool     `json:"archived"`
	AlreadyArchived bool     `json:"alreadyArchived,omitempty"`
}

// ArchiveEmail verifies that email_id belongs to an allowlisted folder, then
// moves it out of its allowlisted folder(s) into the resolved archive folder
// without touching non-allowlisted mailbox memberships, keywords, or destroying
// the message.
func (s *Service) ArchiveEmail(ctx context.Context, params ArchiveEmailParams) (*ArchiveResult, error) {
	if !s.allowArchive {
		return nil, errors.New("archiving is disabled")
	}

	emailID := strings.TrimSpace(params.EmailID)
	if emailID == "" {
		return nil, errors.New("email_id is required")
	}

	snap, err := s.cache.Get(ctx)
	if err != nil {
		return nil, err
	}
	if snap.Archive == nil {
		return nil, errors.New("archive mailbox is not configured")
	}

	resp, err := s.client.Call(ctx, Invocation{
		Name: "Email/get",
		Args: map[string]any{
			"accountId":  s.client.AccountID(),
			"ids":        []string{emailID},
			"properties": []string{"id", "mailboxIds"},
		},
		CallID: "ar0",
	})
	if err != nil {
		return nil, err
	}

	var gResp EmailGetResponse
	if err := decodeMethodResponse(resp, "ar0", "Email/get", &gResp); err != nil {
		return nil, err
	}
	if len(gResp.List) != 1 || gResp.List[0].ID != emailID || !snap.ContainsAny(gResp.List[0].MailboxIDs) {
		return nil, ErrAccessDenied
	}

	em := gResp.List[0]
	archiveID := snap.Archive.Mailbox.ID

	var removeIDs []string
	var removedPaths []string
	for id, present := range em.MailboxIDs {
		if !present || id == archiveID {
			continue
		}
		if af, ok := snap.ByID[id]; ok {
			removeIDs = append(removeIDs, id)
			removedPaths = append(removedPaths, af.Path)
		}
	}
	sort.Strings(removeIDs)
	sort.Strings(removedPaths)

	if len(removeIDs) == 0 && em.MailboxIDs[archiveID] {
		return &ArchiveResult{
			EmailID:         emailID,
			ArchiveFolder:   snap.Archive.Path,
			Archived:        true,
			AlreadyArchived: true,
		}, nil
	}

	if err := s.client.ArchiveEmail(ctx, emailID, removeIDs, archiveID); err != nil {
		return nil, err
	}

	return &ArchiveResult{
		EmailID:       emailID,
		ArchiveFolder: snap.Archive.Path,
		RemovedFrom:   removedPaths,
		Archived:      true,
	}, nil
}

func (s *Service) getEmailsFull(ctx context.Context, ids []string) ([]Email, error) {
	resp, err := s.client.Call(ctx, Invocation{
		Name: "Email/get",
		Args: map[string]any{
			"accountId": s.client.AccountID(),
			"ids":       ids,
			"properties": []string{
				"id", "threadId", "mailboxIds", "keywords", "size",
				"receivedAt", "sentAt", "messageId",
				"from", "to", "cc", "replyTo", "subject", "preview",
				"hasAttachment", "textBody", "htmlBody", "attachments", "bodyValues",
			},
			"fetchTextBodyValues": true,
			"fetchHTMLBodyValues": true,
			"maxBodyValueBytes":   maxBodyValueBytesPerPart,
		},
		CallID: "e0",
	})
	if err != nil {
		return nil, err
	}

	var gResp EmailGetResponse
	if err := decodeMethodResponse(resp, "e0", "Email/get", &gResp); err != nil {
		return nil, err
	}
	return gResp.List, nil
}

func buildEmailDetail(em Email, snap *AllowlistSnapshot, includeHTML bool, maxChars int) EmailDetail {
	textBody, textTruncated := extractBody(em.TextBody, em.BodyValues, maxChars)
	var htmlBody string
	var htmlTruncated bool
	if includeHTML || textBody == "" {
		htmlBody, htmlTruncated = extractBody(em.HTMLBody, em.BodyValues, maxChars)
	}

	attachments := make([]AttachmentMeta, 0, len(em.Attachments))
	for _, att := range em.Attachments {
		if att.BlobID == "" {
			continue
		}
		attachments = append(attachments, AttachmentMeta{
			BlobID:      att.BlobID,
			PartID:      att.PartID,
			Name:        att.Name,
			Type:        att.Type,
			Size:        att.Size,
			Disposition: att.Disposition,
		})
	}

	return EmailDetail{
		ID:          em.ID,
		ThreadID:    em.ThreadID,
		Folders:     snap.AllowedPathsFor(em.MailboxIDs),
		Subject:     em.Subject,
		From:        em.From,
		To:          em.To,
		CC:          em.CC,
		ReplyTo:     em.ReplyTo,
		ReceivedAt:  em.ReceivedAt,
		SentAt:      em.SentAt,
		MessageID:   em.MessageID,
		Unread:      !em.Keywords["$seen"],
		Size:        em.Size,
		TextBody:    textBody,
		HTMLBody:    htmlBody,
		Truncated:   textTruncated || htmlTruncated,
		Attachments: attachments,
	}
}

func extractBody(parts []EmailBodyPart, values map[string]EmailBodyValue, maxChars int) (string, bool) {
	var b strings.Builder
	var truncated bool
	for _, p := range parts {
		bv, ok := values[p.PartID]
		if !ok || bv.Value == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(bv.Value)
		if bv.IsTruncated {
			truncated = true
		}
	}

	out := b.String()
	if maxChars > 0 && utf8.RuneCountInString(out) > maxChars {
		runes := []rune(out)
		out = string(runes[:maxChars])
		truncated = true
	}
	return out, truncated
}

func isTextMIME(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(contentType))
	}
	if strings.HasPrefix(mediaType, "text/") {
		return true
	}
	switch mediaType {
	case "application/json", "application/xml", "application/xhtml+xml",
		"application/javascript", "application/yaml", "application/x-yaml",
		"application/csv", "message/rfc822":
		return true
	default:
		return false
	}
}
