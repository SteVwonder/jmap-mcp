package jmap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestService(t *testing.T, mock *mockJMAPServer, folders []string, ttl time.Duration, maxAttBytes int64) *Service {
	t.Helper()
	client, err := NewClient(ClientOptions{
		SessionURL: mock.sessionURL(),
		Token:      mock.token,
		Timeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	svc, err := NewService(ServiceOptions{
		Client:             client,
		AllowedFolders:     folders,
		CacheTTL:           ttl,
		MaxAttachmentBytes: maxAttBytes,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if _, err := svc.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	return svc
}

func TestStartupValidation_FailsFastOnBadTokenOrMissingFolder(t *testing.T) {
	mock := newMockJMAPServer(t)

	t.Run("invalid token fails fast", func(t *testing.T) {
		client, err := NewClient(ClientOptions{
			SessionURL: mock.sessionURL(),
			Token:      "wrong-token",
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		svc, err := NewService(ServiceOptions{
			Client:             client,
			AllowedFolders:     []string{"Agent"},
			CacheTTL:           time.Minute,
			MaxAttachmentBytes: 1024,
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		if _, err := svc.Initialize(context.Background()); err == nil {
			t.Fatal("expected Initialize to fail with invalid token")
		}
	})

	t.Run("missing folder fails fast", func(t *testing.T) {
		client, err := NewClient(ClientOptions{
			SessionURL: mock.sessionURL(),
			Token:      mock.token,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		svc, err := NewService(ServiceOptions{
			Client:             client,
			AllowedFolders:     []string{"Agent", "DoesNotExist"},
			CacheTTL:           time.Minute,
			MaxAttachmentBytes: 1024,
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		_, err = svc.Initialize(context.Background())
		if err == nil || !strings.Contains(err.Error(), "DoesNotExist") {
			t.Fatalf("expected missing folder error for DoesNotExist, got: %v", err)
		}
	})
}

func TestListFolders_OnlyAllowlistedAndNoImplicitSubfolders(t *testing.T) {
	mock := newMockJMAPServer(t)
	svc := newTestService(t, mock, []string{"Agent", "Work/Receipts"}, time.Minute, 1024)

	folders, err := svc.ListFolders(context.Background())
	if err != nil {
		t.Fatalf("ListFolders: %v", err)
	}
	if len(folders) != 2 {
		t.Fatalf("expected 2 allowed folders, got %d: %#v", len(folders), folders)
	}
	if folders[0].Path != "Agent" || folders[0].ID != "mb-agent" {
		t.Fatalf("unexpected first folder: %#v", folders[0])
	}
	if folders[1].Path != "Work/Receipts" || folders[1].ID != "mb-work-receipts" {
		t.Fatalf("unexpected second folder: %#v", folders[1])
	}
}

func TestReadEmail_BlocksDisallowedAndSubfolderIDs(t *testing.T) {
	mock := newMockJMAPServer(t)
	svc := newTestService(t, mock, []string{"Agent", "Work/Receipts"}, time.Minute, 1024)

	// Allowed email succeeds.
	detail, err := svc.ReadEmail(context.Background(), ReadEmailParams{EmailID: "e-agent-1"})
	if err != nil {
		t.Fatalf("ReadEmail(e-agent-1): %v", err)
	}
	if detail.Subject != "Agent Task Update" || detail.TextBody != "Hello from allowed Agent folder." {
		t.Fatalf("unexpected email detail: %#v", detail)
	}
	if detail.HTMLBody != "" {
		t.Fatalf("expected HTMLBody omitted when textBody present and include_html=false, got %q", detail.HTMLBody)
	}

	// HTML-only email falls back to HTML body automatically.
	htmlOnly, err := svc.ReadEmail(context.Background(), ReadEmailParams{EmailID: "e-receipt-1"})
	if err != nil {
		t.Fatalf("ReadEmail(e-receipt-1): %v", err)
	}
	if htmlOnly.HTMLBody != "<div>HTML-only receipt</div>" {
		t.Fatalf("expected HTML fallback body, got %q", htmlOnly.HTMLBody)
	}

	// Multi-folder email (Agent + Private) is readable but strips disallowed folder path.
	multi, err := svc.ReadEmail(context.Background(), ReadEmailParams{EmailID: "e-agent-multi"})
	if err != nil {
		t.Fatalf("ReadEmail(e-agent-multi): %v", err)
	}
	if len(multi.Folders) != 1 || multi.Folders[0] != "Agent" {
		t.Fatalf("expected only allowed folder [Agent], got %#v", multi.Folders)
	}

	// Bypass vectors: arbitrary emailId in Private, nested subfolder of Agent, nested subfolder of Work/Receipts, nonexistent ID.
	for _, blockedID := range []string{"e-private-1", "e-agent-sub-1", "e-receipt-sub-1", "e-does-not-exist"} {
		_, err := svc.ReadEmail(context.Background(), ReadEmailParams{EmailID: blockedID})
		if !errors.Is(err, ErrAccessDenied) {
			t.Fatalf("ReadEmail(%q): expected ErrAccessDenied, got %v", blockedID, err)
		}
	}
}

func TestReadThread_StripsDisallowedMessagesFromCrossFolderThreads(t *testing.T) {
	mock := newMockJMAPServer(t)
	svc := newTestService(t, mock, []string{"Agent"}, time.Minute, 1024)

	// t-cross contains e-agent-1 (allowed), e-private-1 (disallowed),
	// e-agent-sub-1 (disallowed subfolder), e-agent-multi (allowed).
	thread, err := svc.ReadThread(context.Background(), ReadThreadParams{ThreadID: "t-cross"})
	if err != nil {
		t.Fatalf("ReadThread(t-cross): %v", err)
	}
	if len(thread.Emails) != 2 {
		t.Fatalf("expected exactly 2 allowed emails in cross-folder thread, got %d: %#v", len(thread.Emails), thread.Emails)
	}
	if thread.Emails[0].ID != "e-agent-1" || thread.Emails[1].ID != "e-agent-multi" {
		t.Fatalf("unexpected emails in thread: %q, %q", thread.Emails[0].ID, thread.Emails[1].ID)
	}
	for _, em := range thread.Emails {
		if strings.Contains(em.TextBody, "CONFIDENTIAL") || strings.Contains(em.TextBody, "NESTED") {
			t.Fatalf("leaked disallowed email content: %#v", em)
		}
		if len(em.Folders) != 1 || em.Folders[0] != "Agent" {
			t.Fatalf("leaked disallowed folder name on %s: %#v", em.ID, em.Folders)
		}
	}

	// Thread with ZERO allowed emails must fail closed with ErrAccessDenied.
	if _, err := svc.ReadThread(context.Background(), ReadThreadParams{ThreadID: "t-private-only"}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("expected ErrAccessDenied for private-only thread, got %v", err)
	}
}

func TestSearchEmails_ScopedFilterStructureAndInjectionDefense(t *testing.T) {
	mock := newMockJMAPServer(t)
	svc := newTestService(t, mock, []string{"Agent", "Work/Receipts"}, time.Minute, 1024)

	// Unfiltered search returns only emails in Agent and Work/Receipts (never Private or subfolders).
	res, err := svc.SearchEmails(context.Background(), SearchParams{})
	if err != nil {
		t.Fatalf("SearchEmails: %v", err)
	}
	if len(res.Emails) != 3 {
		t.Fatalf("expected 3 allowed emails, got %d: %#v", len(res.Emails), res.Emails)
	}
	for _, em := range res.Emails {
		if em.ID == "e-private-1" || em.ID == "e-agent-sub-1" || em.ID == "e-receipt-sub-1" || em.ID == "e-private-only" {
			t.Fatalf("search leaked disallowed email %q", em.ID)
		}
	}

	// Filter injection attempt: caller tries passing JMAP JSON operators or folder syntax inside query.
	injRes, err := svc.SearchEmails(context.Background(), SearchParams{
		Query: `{"inMailbox":"mb-private"} OR inMailboxOtherThan:mb-agent`,
	})
	if err != nil {
		t.Fatalf("SearchEmails injection: %v", err)
	}
	if len(injRes.Emails) != 0 {
		t.Fatalf("expected 0 emails for injection string, got %d", len(injRes.Emails))
	}

	// Verify exact structured FilterOperator sent to JMAP: AND(OR(inMailbox...), userFilter).
	mock.mu.Lock()
	rawFilter := string(mock.lastQueryFilterRaw)
	mock.mu.Unlock()

	var parsed struct {
		Operator   string            `json:"operator"`
		Conditions []json.RawMessage `json:"conditions"`
	}
	if err := json.Unmarshal([]byte(rawFilter), &parsed); err != nil {
		t.Fatalf("unmarshal recorded filter: %v", err)
	}
	if parsed.Operator != "AND" || len(parsed.Conditions) != 2 {
		t.Fatalf("expected AND with 2 conditions, got %s", rawFilter)
	}
	var orClause struct {
		Operator   string            `json:"operator"`
		Conditions []FilterCondition `json:"conditions"`
	}
	if err := json.Unmarshal(parsed.Conditions[0], &orClause); err != nil {
		t.Fatalf("unmarshal OR clause: %v", err)
	}
	if orClause.Operator != "OR" || len(orClause.Conditions) != 2 {
		t.Fatalf("expected OR with 2 allowed mailboxes, got %s", string(parsed.Conditions[0]))
	}
	if orClause.Conditions[0].InMailbox != "mb-agent" || orClause.Conditions[1].InMailbox != "mb-work-receipts" {
		t.Fatalf("unexpected OR mailbox IDs: %#v", orClause.Conditions)
	}

	// Requesting a disallowed folder explicitly must fail closed.
	for _, badFolder := range []string{"Private", "Agent/SecretSub", "Work", "Work/Receipts/2026"} {
		_, err := svc.SearchEmails(context.Background(), SearchParams{Folder: badFolder})
		if !errors.Is(err, ErrAccessDenied) {
			t.Fatalf("SearchEmails(folder=%q): expected ErrAccessDenied, got %v", badFolder, err)
		}
	}

	// Defense-in-depth: even if upstream JMAP ignores filter and returns ALL emails,
	// post-verification drops every disallowed email.
	mock.mu.Lock()
	mock.ignoreQueryFilter = true
	mock.mu.Unlock()
	defer func() {
		mock.mu.Lock()
		mock.ignoreQueryFilter = false
		mock.mu.Unlock()
	}()

	postRes, err := svc.SearchEmails(context.Background(), SearchParams{Folder: "Work/Receipts"})
	if err != nil {
		t.Fatalf("SearchEmails with rogue upstream: %v", err)
	}
	if len(postRes.Emails) != 1 || postRes.Emails[0].ID != "e-receipt-1" {
		t.Fatalf("post-verification failed to drop disallowed emails: %#v", postRes.Emails)
	}
}

func TestReadAttachment_EnforcesEmailAndBlobOwnershipAndSizeCaps(t *testing.T) {
	mock := newMockJMAPServer(t)
	svc := newTestService(t, mock, []string{"Agent"}, time.Minute, 1024)

	// Valid UTF-8 text attachment.
	txt, err := svc.ReadAttachment(context.Background(), ReadAttachmentParams{
		EmailID: "e-agent-1",
		BlobID:  "blob-att-text",
	})
	if err != nil {
		t.Fatalf("ReadAttachment(text): %v", err)
	}
	if txt.Encoding != "utf-8" || txt.Content != "hello attachment!\n" {
		t.Fatalf("unexpected text attachment: %#v", txt)
	}

	// Valid binary attachment is base64-encoded.
	bin, err := svc.ReadAttachment(context.Background(), ReadAttachmentParams{
		EmailID: "e-agent-1",
		BlobID:  "blob-att-bin",
	})
	if err != nil {
		t.Fatalf("ReadAttachment(bin): %v", err)
	}
	if bin.Encoding != "base64" || bin.Content != base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4e, 0x47}) {
		t.Fatalf("unexpected binary attachment: %#v", bin)
	}

	mock.mu.Lock()
	downloadsBefore := mock.blobDownloadCalls
	mock.mu.Unlock()

	// Bypass 1: disallowed email_id + its own blob_id -> rejected without downloading.
	if _, err := svc.ReadAttachment(context.Background(), ReadAttachmentParams{
		EmailID: "e-private-1",
		BlobID:  "blob-secret-att",
	}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("expected ErrAccessDenied for disallowed email attachment, got %v", err)
	}

	// Bypass 2: ALLOWED email_id + blob_id from a DISALLOWED email -> rejected without downloading!
	if _, err := svc.ReadAttachment(context.Background(), ReadAttachmentParams{
		EmailID: "e-agent-1",
		BlobID:  "blob-secret-att",
	}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("expected ErrAccessDenied for cross-email blob_id bypass, got %v", err)
	}

	// Bypass 3: ALLOWED email_id + raw message blobId (not an attachment) -> rejected without downloading!
	if _, err := svc.ReadAttachment(context.Background(), ReadAttachmentParams{
		EmailID: "e-agent-1",
		BlobID:  "blob-raw-agent-1",
	}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("expected ErrAccessDenied for raw message blobId, got %v", err)
	}

	// Oversized attachment rejected before download based on declared size.
	if _, err := svc.ReadAttachment(context.Background(), ReadAttachmentParams{
		EmailID: "e-agent-1",
		BlobID:  "blob-att-huge",
	}); err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed size") {
		t.Fatalf("expected size limit error for huge attachment, got %v", err)
	}

	mock.mu.Lock()
	downloadsAfterBlocks := mock.blobDownloadCalls
	mock.mu.Unlock()
	if downloadsAfterBlocks != downloadsBefore {
		t.Fatalf("expected 0 blob downloads during blocked calls, got %d", downloadsAfterBlocks-downloadsBefore)
	}

	// Attachment whose declared size is small (10) but streamed body exceeds maxAttachmentBytes (5000 > 1024).
	if _, err := svc.ReadAttachment(context.Background(), ReadAttachmentParams{
		EmailID: "e-agent-1",
		BlobID:  "blob-att-lying",
	}); err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed size") {
		t.Fatalf("expected streaming size limit error, got %v", err)
	}
}

func TestAllowlistCache_LazyTTLCoalescingAndFailClosedOnRenameOrError(t *testing.T) {
	mock := newMockJMAPServer(t)
	svc := newTestService(t, mock, []string{"Agent", "Work/Receipts"}, 60*time.Second, 1024)

	currentTime := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	svc.cache.now = func() time.Time { return currentTime }
	// Sync snapshot timestamp with fake clock.
	if _, err := svc.cache.Refresh(context.Background()); err != nil {
		t.Fatalf("initial Refresh: %v", err)
	}

	mock.mu.Lock()
	callsAfterInit := mock.mailboxGetCalls
	mock.mu.Unlock()

	// Within TTL: multiple calls should hit cache with 0 extra Mailbox/get calls.
	currentTime = currentTime.Add(30 * time.Second)
	for range 5 {
		if _, err := svc.ListFolders(context.Background()); err != nil {
			t.Fatalf("ListFolders within TTL: %v", err)
		}
	}
	mock.mu.Lock()
	if mock.mailboxGetCalls != callsAfterInit {
		t.Fatalf("expected 0 Mailbox/get calls within TTL, got %d", mock.mailboxGetCalls-callsAfterInit)
	}
	mock.mu.Unlock()

	// Past TTL: 10 concurrent callers should coalesce into exactly 1 Mailbox/get call.
	currentTime = currentTime.Add(31 * time.Second)
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := svc.ListFolders(context.Background())
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent ListFolders error: %v", err)
		}
	}
	mock.mu.Lock()
	if mock.mailboxGetCalls != callsAfterInit+1 {
		t.Fatalf("expected exactly 1 coalesced Mailbox/get call after TTL expiry, got %d", mock.mailboxGetCalls-callsAfterInit)
	}
	mock.mu.Unlock()

	// Fail closed on upstream Mailbox/get error after TTL expires (never serve stale cache).
	currentTime = currentTime.Add(61 * time.Second)
	mock.mu.Lock()
	mock.failMailboxGet = true
	mock.mu.Unlock()

	if _, err := svc.ReadEmail(context.Background(), ReadEmailParams{EmailID: "e-agent-1"}); err == nil {
		t.Fatal("expected ReadEmail to fail closed when Mailbox/get refresh fails")
	}

	// Recover upstream, then rename configured folder "Agent" -> "AgentRenamed".
	mock.mu.Lock()
	mock.failMailboxGet = false
	for i := range mock.mailboxes {
		if mock.mailboxes[i].ID == "mb-agent" {
			mock.mailboxes[i].Name = "AgentRenamed"
		}
	}
	mock.mu.Unlock()

	// Because "Agent" no longer exists, service MUST fail closed across all tools.
	if _, err := svc.ListFolders(context.Background()); err == nil || !strings.Contains(err.Error(), "Agent") {
		t.Fatalf("expected fail-closed missing folder error after rename, got %v", err)
	}
	if _, err := svc.ReadEmail(context.Background(), ReadEmailParams{EmailID: "e-receipt-1"}); err == nil {
		t.Fatal("expected ReadEmail to remain fail-closed while allowlist has missing/renamed folder")
	}
}

func TestClient_BlocksWriteMethods(t *testing.T) {
	mock := newMockJMAPServer(t)
	client, err := NewClient(ClientOptions{
		SessionURL: mock.sessionURL(),
		Token:      mock.token,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := client.DiscoverSession(context.Background()); err != nil {
		t.Fatalf("DiscoverSession: %v", err)
	}

	for _, writeMethod := range []string{"Email/set", "EmailSubmission/set", "Mailbox/set"} {
		_, err := client.Call(context.Background(), Invocation{
			Name:   writeMethod,
			Args:   map[string]any{"accountId": client.AccountID()},
			CallID: "w0",
		})
		if err == nil || !strings.Contains(err.Error(), "disallowed JMAP method") {
			t.Fatalf("expected read-only client to reject %s, got: %v", writeMethod, err)
		}
	}
}

func TestResolveAllowlist_CycleDetection(t *testing.T) {
	idA := "a"
	idB := "b"
	_, err := ResolveAllowlist([]Mailbox{
		{ID: idA, Name: "A", ParentID: &idB},
		{ID: idB, Name: "B", ParentID: &idA},
	}, []string{"A"}, time.Now())
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected cycle detection error, got: %v", err)
	}
}

func newArchiveTestService(t *testing.T, mock *mockJMAPServer, folders []string, archiveFolder string) *Service {
	t.Helper()
	mock.mu.Lock()
	mock.isReadOnly = false
	mock.mu.Unlock()

	client, err := NewClient(ClientOptions{
		SessionURL:   mock.sessionURL(),
		Token:        mock.token,
		AllowArchive: true,
		Timeout:      5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	svc, err := NewService(ServiceOptions{
		Client:             client,
		AllowedFolders:     folders,
		AllowArchive:       true,
		ArchiveFolder:      archiveFolder,
		CacheTTL:           time.Minute,
		MaxAttachmentBytes: 1024,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if _, err := svc.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	return svc
}

func TestArchiveEmail_DisabledByDefaultAndCallStillBlocksWrites(t *testing.T) {
	mock := newMockJMAPServer(t)
	svc := newTestService(t, mock, []string{"Agent"}, time.Minute, 1024)

	if svc.ArchiveEnabled() {
		t.Fatal("expected ArchiveEnabled()=false by default")
	}
	if _, err := svc.ArchiveEmail(context.Background(), ArchiveEmailParams{EmailID: "e-agent-1"}); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("expected archive disabled error, got %v", err)
	}
	if err := svc.client.ArchiveEmail(context.Background(), "e-agent-1", []string{"mb-agent"}, "mb-archive"); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("expected client archive disabled error, got %v", err)
	}

	// Even with AllowArchive=true, generic Client.Call MUST still reject Email/set and other write methods.
	archSvc := newArchiveTestService(t, mock, []string{"Agent"}, "")
	for _, writeMethod := range []string{"Email/set", "EmailSubmission/set", "Mailbox/set"} {
		_, err := archSvc.client.Call(context.Background(), Invocation{
			Name:   writeMethod,
			Args:   map[string]any{"accountId": archSvc.client.AccountID()},
			CallID: "w0",
		})
		if err == nil || !strings.Contains(err.Error(), "disallowed JMAP method") {
			t.Fatalf("expected Client.Call to still block %s even when AllowArchive=true, got: %v", writeMethod, err)
		}
	}

	mock.mu.Lock()
	calls := mock.emailSetCalls
	mock.mu.Unlock()
	if calls != 0 {
		t.Fatalf("expected 0 Email/set calls, got %d", calls)
	}
}

func TestArchiveEmail_StartupValidation(t *testing.T) {
	t.Run("fails fast on read-only account", func(t *testing.T) {
		mock := newMockJMAPServer(t) // isReadOnly defaults to true
		client, err := NewClient(ClientOptions{
			SessionURL:   mock.sessionURL(),
			Token:        mock.token,
			AllowArchive: true,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		svc, err := NewService(ServiceOptions{
			Client:             client,
			AllowedFolders:     []string{"Agent"},
			AllowArchive:       true,
			CacheTTL:           time.Minute,
			MaxAttachmentBytes: 1024,
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		if _, err := svc.Initialize(context.Background()); err == nil || !strings.Contains(err.Error(), "read-only") {
			t.Fatalf("expected read-only account startup error, got: %v", err)
		}
	})

	t.Run("fails fast when no archive role mailbox exists", func(t *testing.T) {
		mock := newMockJMAPServer(t)
		mock.mu.Lock()
		mock.isReadOnly = false
		filtered := mock.mailboxes[:0]
		for _, mb := range mock.mailboxes {
			if mb.ID != "mb-archive" {
				filtered = append(filtered, mb)
			}
		}
		mock.mailboxes = filtered
		mock.mu.Unlock()

		client, _ := NewClient(ClientOptions{SessionURL: mock.sessionURL(), Token: mock.token, AllowArchive: true})
		svc, _ := NewService(ServiceOptions{
			Client:             client,
			AllowedFolders:     []string{"Agent"},
			AllowArchive:       true,
			CacheTTL:           time.Minute,
			MaxAttachmentBytes: 1024,
		})
		if _, err := svc.Initialize(context.Background()); err == nil || !strings.Contains(err.Error(), `role "archive"`) {
			t.Fatalf("expected missing archive role error, got: %v", err)
		}
	})

	t.Run("rejects trash and junk roles as archive destination", func(t *testing.T) {
		for _, badFolder := range []string{"Trash", "Spam"} {
			mock := newMockJMAPServer(t)
			mock.mu.Lock()
			mock.isReadOnly = false
			mock.mu.Unlock()

			client, _ := NewClient(ClientOptions{SessionURL: mock.sessionURL(), Token: mock.token, AllowArchive: true})
			svc, _ := NewService(ServiceOptions{
				Client:             client,
				AllowedFolders:     []string{"Agent"},
				AllowArchive:       true,
				ArchiveFolder:      badFolder,
				CacheTTL:           time.Minute,
				MaxAttachmentBytes: 1024,
			})
			if _, err := svc.Initialize(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot target mailbox with role") {
				t.Fatalf("archive folder %q: expected disallowed role error, got: %v", badFolder, err)
			}
		}
	})

	t.Run("fails fast on missing explicit archive folder", func(t *testing.T) {
		mock := newMockJMAPServer(t)
		mock.mu.Lock()
		mock.isReadOnly = false
		mock.mu.Unlock()

		client, _ := NewClient(ClientOptions{SessionURL: mock.sessionURL(), Token: mock.token, AllowArchive: true})
		svc, _ := NewService(ServiceOptions{
			Client:             client,
			AllowedFolders:     []string{"Agent"},
			AllowArchive:       true,
			ArchiveFolder:      "DoesNotExist",
			CacheTTL:           time.Minute,
			MaxAttachmentBytes: 1024,
		})
		if _, err := svc.Initialize(context.Background()); err == nil || !strings.Contains(err.Error(), "DoesNotExist") {
			t.Fatalf("expected missing archive folder error, got: %v", err)
		}
	})
}

func TestArchiveEmail_MovesOnlyAllowlistedFoldersAndPreservesNonAllowedAndKeywords(t *testing.T) {
	mock := newMockJMAPServer(t)
	svc := newArchiveTestService(t, mock, []string{"Agent"}, "")

	// Enabling archival must NOT expose Archive in list_folders or search_email.
	folders, err := svc.ListFolders(context.Background())
	if err != nil {
		t.Fatalf("ListFolders: %v", err)
	}
	if len(folders) != 1 || folders[0].Path != "Agent" {
		t.Fatalf("expected only [Agent] in ListFolders, got %#v", folders)
	}
	if _, err := svc.SearchEmails(context.Background(), SearchParams{Folder: "Archive"}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("expected SearchEmails(Archive) to fail with ErrAccessDenied, got %v", err)
	}

	// Archive single-folder allowed email e-agent-1.
	res, err := svc.ArchiveEmail(context.Background(), ArchiveEmailParams{EmailID: "e-agent-1"})
	if err != nil {
		t.Fatalf("ArchiveEmail(e-agent-1): %v", err)
	}
	if !res.Archived || res.AlreadyArchived || res.ArchiveFolder != "Archive" {
		t.Fatalf("unexpected archive result: %#v", res)
	}
	if len(res.RemovedFrom) != 1 || res.RemovedFrom[0] != "Agent" {
		t.Fatalf("expected RemovedFrom=[Agent], got %#v", res.RemovedFrom)
	}

	// Verify exact JMAP Email/set payload: ONLY accountId + update with mailboxIds patches;
	// NO create, NO destroy, NO keywords.
	mock.mu.Lock()
	rawSet := string(mock.lastEmailSetRaw)
	em1 := mock.emails["e-agent-1"]
	mock.mu.Unlock()

	var setArgs map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rawSet), &setArgs); err != nil {
		t.Fatalf("unmarshal recorded Email/set args: %v", err)
	}
	if _, hasCreate := setArgs["create"]; hasCreate {
		t.Fatalf("Email/set unexpectedly contained create: %s", rawSet)
	}
	if _, hasDestroy := setArgs["destroy"]; hasDestroy {
		t.Fatalf("Email/set unexpectedly contained destroy: %s", rawSet)
	}
	var updates map[string]map[string]any
	if err := json.Unmarshal(setArgs["update"], &updates); err != nil {
		t.Fatalf("unmarshal update map: %v", err)
	}
	patch := updates["e-agent-1"]
	if len(patch) != 2 || patch["mailboxIds/mb-agent"] != nil || patch["mailboxIds/mb-archive"] != true {
		t.Fatalf("unexpected Email/set patch: %#v (raw: %s)", patch, rawSet)
	}
	if em1.MailboxIDs["mb-agent"] || !em1.MailboxIDs["mb-archive"] {
		t.Fatalf("expected e-agent-1 in mb-archive only, got %#v", em1.MailboxIDs)
	}

	// Once archived (and Archive is not in allowed folders), e-agent-1 is no longer accessible.
	if _, err := svc.ReadEmail(context.Background(), ReadEmailParams{EmailID: "e-agent-1"}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("expected ReadEmail(e-agent-1) after archive to return ErrAccessDenied, got %v", err)
	}

	// Archive multi-folder email (Agent + Private): removes Agent, adds Archive, preserves Private and $seen keyword!
	multiRes, err := svc.ArchiveEmail(context.Background(), ArchiveEmailParams{EmailID: "e-agent-multi"})
	if err != nil {
		t.Fatalf("ArchiveEmail(e-agent-multi): %v", err)
	}
	if len(multiRes.RemovedFrom) != 1 || multiRes.RemovedFrom[0] != "Agent" {
		t.Fatalf("expected RemovedFrom=[Agent] without leaking Private, got %#v", multiRes.RemovedFrom)
	}
	mock.mu.Lock()
	emMulti := mock.emails["e-agent-multi"]
	mock.mu.Unlock()
	if emMulti.MailboxIDs["mb-agent"] || !emMulti.MailboxIDs["mb-archive"] || !emMulti.MailboxIDs["mb-private"] {
		t.Fatalf("expected multi-folder email in {mb-archive, mb-private}, got %#v", emMulti.MailboxIDs)
	}
	if !emMulti.Keywords["$seen"] {
		t.Fatalf("expected $seen keyword preserved, got %#v", emMulti.Keywords)
	}
}

func TestArchiveEmail_BlocksDisallowedIDsAndSupportsCustomFolderAndIdempotency(t *testing.T) {
	mock := newMockJMAPServer(t)
	svc := newArchiveTestService(t, mock, []string{"Agent", "Agent/Done"}, "Agent/Done")

	// Disallowed emails (Private, nested SecretSub, Work/Receipts, nonexistent) MUST fail closed with 0 Email/set calls.
	for _, blockedID := range []string{"e-private-1", "e-agent-sub-1", "e-receipt-1", "e-does-not-exist"} {
		if _, err := svc.ArchiveEmail(context.Background(), ArchiveEmailParams{EmailID: blockedID}); !errors.Is(err, ErrAccessDenied) {
			t.Fatalf("ArchiveEmail(%q): expected ErrAccessDenied, got %v", blockedID, err)
		}
	}
	mock.mu.Lock()
	if mock.emailSetCalls != 0 {
		t.Fatalf("expected 0 Email/set calls for blocked IDs, got %d", mock.emailSetCalls)
	}
	mock.mu.Unlock()

	// Archive into custom folder Agent/Done (which is also in AllowedFolders).
	res, err := svc.ArchiveEmail(context.Background(), ArchiveEmailParams{EmailID: "e-agent-1"})
	if err != nil {
		t.Fatalf("ArchiveEmail(e-agent-1): %v", err)
	}
	if !res.Archived || res.AlreadyArchived || res.ArchiveFolder != "Agent/Done" {
		t.Fatalf("unexpected result: %#v", res)
	}

	// Archiving again is an idempotent no-op (0 additional Email/set calls).
	mock.mu.Lock()
	callsBefore := mock.emailSetCalls
	mock.mu.Unlock()

	res2, err := svc.ArchiveEmail(context.Background(), ArchiveEmailParams{EmailID: "e-agent-1"})
	if err != nil {
		t.Fatalf("second ArchiveEmail(e-agent-1): %v", err)
	}
	if !res2.Archived || !res2.AlreadyArchived {
		t.Fatalf("expected AlreadyArchived=true, got %#v", res2)
	}
	mock.mu.Lock()
	callsAfter := mock.emailSetCalls
	mock.mu.Unlock()
	if callsAfter != callsBefore {
		t.Fatalf("expected 0 Email/set calls on idempotent archive, got %d", callsAfter-callsBefore)
	}
}

func TestArchiveEmail_EscapesJSONPointerMailboxIDs(t *testing.T) {
	mock := newMockJMAPServer(t)
	roleArchive := "archive"
	mock.mu.Lock()
	mock.mailboxes = []Mailbox{
		{ID: "src/1~a", Name: "Agent"},
		{ID: "dst/2~b", Name: "Archive", Role: &roleArchive},
	}
	mock.emails["e-special"] = Email{
		ID:         "e-special",
		ThreadID:   "t-special",
		MailboxIDs: map[string]bool{"src/1~a": true},
		ReceivedAt: "2026-03-01T10:00:00Z",
		Subject:    "Special IDs",
	}
	mock.mu.Unlock()

	svc := newArchiveTestService(t, mock, []string{"Agent"}, "")
	if _, err := svc.ArchiveEmail(context.Background(), ArchiveEmailParams{EmailID: "e-special"}); err != nil {
		t.Fatalf("ArchiveEmail(e-special): %v", err)
	}

	mock.mu.Lock()
	rawSet := string(mock.lastEmailSetRaw)
	em := mock.emails["e-special"]
	mock.mu.Unlock()

	if !strings.Contains(rawSet, `"mailboxIds/src~11~0a":null`) || !strings.Contains(rawSet, `"mailboxIds/dst~12~0b":true`) {
		t.Fatalf("expected escaped JSON pointer keys in Email/set, got: %s", rawSet)
	}
	if em.MailboxIDs["src/1~a"] || !em.MailboxIDs["dst/2~b"] {
		t.Fatalf("expected e-special moved to dst/2~b, got %#v", em.MailboxIDs)
	}
}
