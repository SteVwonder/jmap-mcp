package jmap

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// AllowedFolder is an allowlisted mailbox together with its resolved exact folder path.
type AllowedFolder struct {
	Path    string
	Mailbox Mailbox
}

// AllowlistSnapshot is an immutable, point-in-time resolution of the configured
// folder allowlist to concrete JMAP mailbox IDs.
type AllowlistSnapshot struct {
	// Folders is ordered to match the configured allowlist order.
	Folders []AllowedFolder
	// ByID maps allowed mailbox ID -> AllowedFolder.
	ByID map[string]AllowedFolder
	// ByPath maps exact folder path -> AllowedFolder.
	ByPath map[string]AllowedFolder
	// SortedIDs is a deterministic slice of allowed mailbox IDs.
	SortedIDs []string
	// Archive is the resolved archive destination mailbox when archival is enabled.
	// It is intentionally NOT added to Folders/ByID/ByPath/SortedIDs unless also
	// explicitly configured in JMAP_ALLOWED_FOLDERS.
	Archive *AllowedFolder
	// FetchedAt is when this snapshot was refreshed.
	FetchedAt time.Time
}

// ContainsAny reports whether the email's mailboxIds map overlaps the allowed mailbox set.
func (s *AllowlistSnapshot) ContainsAny(mailboxIDs map[string]bool) bool {
	if s == nil || len(s.ByID) == 0 || len(mailboxIDs) == 0 {
		return false
	}
	for id, present := range mailboxIDs {
		if !present {
			continue
		}
		if _, ok := s.ByID[id]; ok {
			return true
		}
	}
	return false
}

// AllowedPathsFor returns only the allowlisted folder paths that match the given mailboxIds.
// Disallowed mailboxes are never included.
func (s *AllowlistSnapshot) AllowedPathsFor(mailboxIDs map[string]bool) []string {
	if s == nil || len(mailboxIDs) == 0 {
		return nil
	}
	var paths []string
	for id, present := range mailboxIDs {
		if !present {
			continue
		}
		if folder, ok := s.ByID[id]; ok {
			paths = append(paths, folder.Path)
		}
	}
	sort.Strings(paths)
	return paths
}

// MailboxFetcher abstracts Mailbox/get for testing and caching.
type MailboxFetcher interface {
	GetMailboxes(ctx context.Context) ([]Mailbox, error)
}

// AllowlistCache resolves configured exact folder paths to JMAP mailbox IDs.
// It validates eagerly on startup and refreshes lazily on demand when the TTL
// expires, coalescing concurrent refreshes under a mutex and failing closed on
// any error or missing/renamed folder.
type AllowlistCache struct {
	fetcher        MailboxFetcher
	allowedFolders []string
	allowArchive   bool
	archiveFolder  string
	ttl            time.Duration
	now            func() time.Time

	mu       sync.RWMutex
	snapshot *AllowlistSnapshot
}

// NewAllowlistCache creates a new AllowlistCache.
func NewAllowlistCache(fetcher MailboxFetcher, allowedFolders []string, ttl time.Duration) (*AllowlistCache, error) {
	return NewAllowlistCacheWithArchive(fetcher, allowedFolders, false, "", ttl)
}

// NewAllowlistCacheWithArchive creates an AllowlistCache that also validates and
// resolves an archive destination mailbox when allowArchive is true.
func NewAllowlistCacheWithArchive(fetcher MailboxFetcher, allowedFolders []string, allowArchive bool, archiveFolder string, ttl time.Duration) (*AllowlistCache, error) {
	if fetcher == nil {
		return nil, errors.New("mailbox fetcher is required")
	}
	if len(allowedFolders) == 0 {
		return nil, errors.New("at least one allowed folder path is required")
	}
	if ttl <= 0 {
		return nil, fmt.Errorf("cache TTL must be positive, got %s", ttl)
	}
	archiveFolder = strings.TrimSpace(archiveFolder)
	if archiveFolder != "" && !allowArchive {
		return nil, errors.New("archive folder cannot be set when archiving is disabled")
	}
	copied := make([]string, len(allowedFolders))
	copy(copied, allowedFolders)
	return &AllowlistCache{
		fetcher:        fetcher,
		allowedFolders: copied,
		allowArchive:   allowArchive,
		archiveFolder:  archiveFolder,
		ttl:            ttl,
		now:            time.Now,
	}, nil
}

// Refresh unconditionally fetches mailboxes and re-resolves the allowlist.
// On any error (including missing or renamed configured folders), the cache is
// invalidated so subsequent calls remain fail-closed until a refresh succeeds.
func (c *AllowlistCache) Refresh(ctx context.Context) (*AllowlistSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refreshLocked(ctx)
}

// Get returns the cached allowlist snapshot if fresh, or refreshes lazily on
// demand when the cache is uninitialized or exceeds TTL. Concurrent callers
// arriving after TTL expiration coalesce onto a single Mailbox/get call.
func (c *AllowlistCache) Get(ctx context.Context) (*AllowlistSnapshot, error) {
	now := c.now()

	c.mu.RLock()
	if c.snapshot != nil && now.Sub(c.snapshot.FetchedAt) < c.ttl {
		snap := c.snapshot
		c.mu.RUnlock()
		return snap, nil
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()

	// Double-check after acquiring write lock in case another goroutine just refreshed.
	now = c.now()
	if c.snapshot != nil && now.Sub(c.snapshot.FetchedAt) < c.ttl {
		return c.snapshot, nil
	}

	return c.refreshLocked(ctx)
}

func (c *AllowlistCache) refreshLocked(ctx context.Context) (*AllowlistSnapshot, error) {
	mailboxes, err := c.fetcher.GetMailboxes(ctx)
	if err != nil {
		c.snapshot = nil // Fail closed: never serve stale data after refresh failure.
		return nil, fmt.Errorf("refresh mailbox allowlist: %w", err)
	}

	snap, err := ResolveAllowlistWithArchive(mailboxes, c.allowedFolders, c.allowArchive, c.archiveFolder, c.now())
	if err != nil {
		c.snapshot = nil // Fail closed: invalidate stale mappings if folders disappeared or renamed.
		return nil, err
	}

	c.snapshot = snap
	return snap, nil
}

// ResolveAllowlist builds exact slash-delimited folder paths from a JMAP Mailbox
// list and resolves every configured folder path. Fails if any configured folder
// does not exist, if a mailbox hierarchy contains a cycle, or if an allowed path
// is ambiguous.
func ResolveAllowlist(mailboxes []Mailbox, allowedFolders []string, fetchedAt time.Time) (*AllowlistSnapshot, error) {
	return ResolveAllowlistWithArchive(mailboxes, allowedFolders, false, "", fetchedAt)
}

// ResolveAllowlistWithArchive resolves the configured folder allowlist and, when
// allowArchive is true, resolves the archive destination mailbox (either by exact
// archiveFolder path or by JMAP role "archive"). Archive targets with destructive
// roles ("trash" or "junk") are rejected.
func ResolveAllowlistWithArchive(mailboxes []Mailbox, allowedFolders []string, allowArchive bool, archiveFolder string, fetchedAt time.Time) (*AllowlistSnapshot, error) {
	byID := make(map[string]Mailbox, len(mailboxes))
	for _, mb := range mailboxes {
		if strings.TrimSpace(mb.ID) == "" {
			continue
		}
		byID[mb.ID] = mb
	}

	pathToMailboxes := make(map[string][]Mailbox, len(mailboxes))
	idToPath := make(map[string]string, len(mailboxes))
	for _, mb := range mailboxes {
		if strings.TrimSpace(mb.ID) == "" {
			continue
		}
		path, err := buildMailboxPath(mb.ID, byID)
		if err != nil {
			return nil, err
		}
		pathToMailboxes[path] = append(pathToMailboxes[path], mb)
		idToPath[mb.ID] = path
	}

	snap := &AllowlistSnapshot{
		Folders:   make([]AllowedFolder, 0, len(allowedFolders)),
		ByID:      make(map[string]AllowedFolder, len(allowedFolders)),
		ByPath:    make(map[string]AllowedFolder, len(allowedFolders)),
		SortedIDs: make([]string, 0, len(allowedFolders)),
		FetchedAt: fetchedAt,
	}

	var missing []string
	for _, targetPath := range allowedFolders {
		matches := pathToMailboxes[targetPath]
		if len(matches) == 0 {
			missing = append(missing, targetPath)
			continue
		}
		if len(matches) > 1 {
			return nil, fmt.Errorf("ambiguous mailbox path %q matched %d mailboxes", targetPath, len(matches))
		}
		af := AllowedFolder{
			Path:    targetPath,
			Mailbox: matches[0],
		}
		snap.Folders = append(snap.Folders, af)
		snap.ByID[af.Mailbox.ID] = af
		snap.ByPath[af.Path] = af
		snap.SortedIDs = append(snap.SortedIDs, af.Mailbox.ID)
	}

	if len(missing) > 0 {
		return nil, fmt.Errorf("configured allowed folder(s) not found: %s", strings.Join(missing, ", "))
	}

	if allowArchive {
		archive, err := resolveArchiveMailbox(mailboxes, pathToMailboxes, idToPath, strings.TrimSpace(archiveFolder))
		if err != nil {
			return nil, err
		}
		snap.Archive = archive
	}

	sort.Strings(snap.SortedIDs)
	return snap, nil
}

func resolveArchiveMailbox(mailboxes []Mailbox, pathToMailboxes map[string][]Mailbox, idToPath map[string]string, archiveFolder string) (*AllowedFolder, error) {
	var target AllowedFolder
	if archiveFolder != "" {
		matches := pathToMailboxes[archiveFolder]
		if len(matches) == 0 {
			return nil, fmt.Errorf("configured archive folder %q not found", archiveFolder)
		}
		if len(matches) > 1 {
			return nil, fmt.Errorf("ambiguous archive folder path %q matched %d mailboxes", archiveFolder, len(matches))
		}
		target = AllowedFolder{
			Path:    archiveFolder,
			Mailbox: matches[0],
		}
	} else {
		var matches []Mailbox
		for _, mb := range mailboxes {
			if strings.TrimSpace(mb.ID) == "" || mb.Role == nil {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(*mb.Role), "archive") {
				matches = append(matches, mb)
			}
		}
		if len(matches) == 0 {
			return nil, errors.New(`no mailbox with JMAP role "archive" found; set JMAP_ARCHIVE_FOLDER explicitly`)
		}
		if len(matches) > 1 {
			return nil, fmt.Errorf(`multiple mailboxes (%d) with JMAP role "archive" found; set JMAP_ARCHIVE_FOLDER explicitly`, len(matches))
		}
		target = AllowedFolder{
			Path:    idToPath[matches[0].ID],
			Mailbox: matches[0],
		}
	}

	if target.Mailbox.Role != nil {
		role := strings.ToLower(strings.TrimSpace(*target.Mailbox.Role))
		if role == "trash" || role == "junk" {
			return nil, fmt.Errorf("archive folder %q cannot target mailbox with role %q", target.Path, role)
		}
	}

	return &target, nil
}

func buildMailboxPath(id string, byID map[string]Mailbox) (string, error) {
	var segments []string
	visited := make(map[string]struct{})
	currID := id

	for currID != "" {
		if _, seen := visited[currID]; seen {
			return "", fmt.Errorf("cycle detected in mailbox hierarchy involving mailbox %q", currID)
		}
		visited[currID] = struct{}{}

		mb, ok := byID[currID]
		if !ok {
			return "", fmt.Errorf("dangling parentId %q referenced in mailbox hierarchy", currID)
		}
		segments = append(segments, mb.Name)
		if mb.ParentID == nil || *mb.ParentID == "" {
			break
		}
		currID = *mb.ParentID
	}

	// Reverse segments from leaf->root to root->leaf.
	for i, j := 0, len(segments)-1; i < j; i, j = i+1, j-1 {
		segments[i], segments[j] = segments[j], segments[i]
	}
	return strings.Join(segments, "/"), nil
}
