package jmap

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
)

// mockJMAPServer implements an in-memory RFC 8620/8621 JMAP server for unit and
// security bypass tests.
type mockJMAPServer struct {
	server *httptest.Server

	mu                    sync.Mutex
	token                 string
	accountID             string
	isReadOnly            bool
	mailboxes             []Mailbox
	emails                map[string]Email
	threads               map[string]Thread
	blobs                 map[string][]byte
	mailboxGetCalls       int
	blobDownloadCalls     int
	emailSetCalls         int
	failMailboxGet        bool
	ignoreQueryFilter     bool // Simulates a buggy upstream server returning disallowed emails.
	lastQueryFilterRaw    json.RawMessage
	lastEmailSetRaw       json.RawMessage
	lastMethodNamesCalled []string
}

func newMockJMAPServer(t *testing.T) *mockJMAPServer {
	t.Helper()

	m := &mockJMAPServer{
		token:      "test-token",
		accountID:  "acc-1",
		isReadOnly: true,
		emails:     make(map[string]Email),
		threads:    make(map[string]Thread),
		blobs:      make(map[string][]byte),
	}

	strPtr := func(s string) *string { return &s }

	m.mailboxes = []Mailbox{
		{ID: "mb-inbox", Name: "Inbox", Role: strPtr("inbox"), TotalEmails: 2, UnreadEmails: 1},
		{ID: "mb-archive", Name: "Archive", Role: strPtr("archive"), TotalEmails: 0, UnreadEmails: 0},
		{ID: "mb-trash", Name: "Trash", Role: strPtr("trash"), TotalEmails: 0, UnreadEmails: 0},
		{ID: "mb-junk", Name: "Spam", Role: strPtr("junk"), TotalEmails: 0, UnreadEmails: 0},
		{ID: "mb-agent", Name: "Agent", TotalEmails: 3, UnreadEmails: 2},
		{ID: "mb-agent-sub", Name: "SecretSub", ParentID: strPtr("mb-agent"), TotalEmails: 1, UnreadEmails: 1},
		{ID: "mb-agent-done", Name: "Done", ParentID: strPtr("mb-agent"), TotalEmails: 0, UnreadEmails: 0},
		{ID: "mb-work", Name: "Work", TotalEmails: 1, UnreadEmails: 0},
		{ID: "mb-work-receipts", Name: "Receipts", ParentID: strPtr("mb-work"), TotalEmails: 2, UnreadEmails: 1},
		{ID: "mb-work-receipts-2026", Name: "2026", ParentID: strPtr("mb-work-receipts"), TotalEmails: 1, UnreadEmails: 0},
		{ID: "mb-private", Name: "Private", TotalEmails: 2, UnreadEmails: 1},
	}

	m.emails["e-agent-1"] = Email{
		ID:            "e-agent-1",
		BlobID:        "blob-raw-agent-1",
		ThreadID:      "t-cross",
		MailboxIDs:    map[string]bool{"mb-agent": true},
		Keywords:      map[string]bool{},
		Size:          1200,
		ReceivedAt:    "2026-03-01T10:00:00Z",
		SentAt:        "2026-03-01T09:59:00Z",
		From:          []EmailAddress{{Name: "Alice", Email: "alice@example.com"}},
		To:            []EmailAddress{{Name: "User", Email: "user@example.com"}},
		Subject:       "Agent Task Update",
		Preview:       "Allowed agent email body",
		HasAttachment: true,
		TextBody:      []EmailBodyPart{{PartID: "1", Type: "text/plain"}},
		HTMLBody:      []EmailBodyPart{{PartID: "2", Type: "text/html"}},
		Attachments: []EmailBodyPart{
			{PartID: "3", BlobID: "blob-att-text", Name: "notes.txt", Type: "text/plain", Size: 18, Disposition: "attachment"},
			{PartID: "4", BlobID: "blob-att-bin", Name: "logo.png", Type: "image/png", Size: 4, Disposition: "attachment"},
			{PartID: "5", BlobID: "blob-att-huge", Name: "huge.bin", Type: "application/octet-stream", Size: 10000, Disposition: "attachment"},
			{PartID: "6", BlobID: "blob-att-lying", Name: "lying.bin", Type: "application/octet-stream", Size: 10, Disposition: "attachment"},
		},
		BodyValues: map[string]EmailBodyValue{
			"1": {Value: "Hello from allowed Agent folder."},
			"2": {Value: "<p>Hello from allowed Agent folder.</p>"},
		},
	}

	m.emails["e-agent-multi"] = Email{
		ID:         "e-agent-multi",
		BlobID:     "blob-raw-multi",
		ThreadID:   "t-cross",
		MailboxIDs: map[string]bool{"mb-agent": true, "mb-private": true},
		Keywords:   map[string]bool{"$seen": true},
		Size:       900,
		ReceivedAt: "2026-03-01T12:00:00Z",
		From:       []EmailAddress{{Name: "Bob", Email: "bob@example.com"}},
		To:         []EmailAddress{{Name: "User", Email: "user@example.com"}},
		Subject:    "Re: Agent Task Update",
		Preview:    "Second allowed message in cross-folder thread",
		TextBody:   []EmailBodyPart{{PartID: "1", Type: "text/plain"}},
		BodyValues: map[string]EmailBodyValue{
			"1": {Value: "Multi-folder message visible via Agent only."},
		},
	}

	m.emails["e-receipt-1"] = Email{
		ID:         "e-receipt-1",
		BlobID:     "blob-raw-receipt-1",
		ThreadID:   "t-receipt",
		MailboxIDs: map[string]bool{"mb-work-receipts": true},
		Keywords:   map[string]bool{},
		Size:       800,
		ReceivedAt: "2026-03-02T15:00:00Z",
		From:       []EmailAddress{{Name: "Billing", Email: "billing@vendor.example"}},
		To:         []EmailAddress{{Name: "User", Email: "user@example.com"}},
		Subject:    "Invoice #42",
		Preview:    "Your receipt for order 42",
		HTMLBody:   []EmailBodyPart{{PartID: "1", Type: "text/html"}},
		BodyValues: map[string]EmailBodyValue{
			"1": {Value: "<div>HTML-only receipt</div>"},
		},
	}

	// Disallowed emails:
	m.emails["e-private-1"] = Email{
		ID:            "e-private-1",
		BlobID:        "blob-raw-private-1",
		ThreadID:      "t-cross",
		MailboxIDs:    map[string]bool{"mb-private": true},
		Keywords:      map[string]bool{},
		Size:          1500,
		ReceivedAt:    "2026-03-01T11:00:00Z",
		From:          []EmailAddress{{Name: "Secret", Email: "secret@example.com"}},
		Subject:       "TOP SECRET PRIVATE MESSAGE",
		Preview:       "Confidential bank details",
		HasAttachment: true,
		TextBody:      []EmailBodyPart{{PartID: "1", Type: "text/plain"}},
		Attachments: []EmailBodyPart{
			{PartID: "2", BlobID: "blob-secret-att", Name: "secret.txt", Type: "text/plain", Size: 14, Disposition: "attachment"},
		},
		BodyValues: map[string]EmailBodyValue{
			"1": {Value: "CONFIDENTIAL DO NOT LEAK"},
		},
	}

	m.emails["e-agent-sub-1"] = Email{
		ID:         "e-agent-sub-1",
		BlobID:     "blob-raw-sub-1",
		ThreadID:   "t-cross",
		MailboxIDs: map[string]bool{"mb-agent-sub": true},
		Keywords:   map[string]bool{},
		Size:       600,
		ReceivedAt: "2026-03-01T11:30:00Z",
		From:       []EmailAddress{{Name: "Sub", Email: "sub@example.com"}},
		Subject:    "Nested Subfolder Secret",
		Preview:    "Should not be exposed by parent allowlist",
		TextBody:   []EmailBodyPart{{PartID: "1", Type: "text/plain"}},
		BodyValues: map[string]EmailBodyValue{
			"1": {Value: "NESTED SUBFOLDER SECRET"},
		},
	}

	m.emails["e-private-only"] = Email{
		ID:         "e-private-only",
		BlobID:     "blob-raw-priv-only",
		ThreadID:   "t-private-only",
		MailboxIDs: map[string]bool{"mb-private": true},
		Keywords:   map[string]bool{},
		Size:       500,
		ReceivedAt: "2026-03-03T08:00:00Z",
		Subject:    "Private Only Thread",
		TextBody:   []EmailBodyPart{{PartID: "1", Type: "text/plain"}},
		BodyValues: map[string]EmailBodyValue{
			"1": {Value: "Private thread body"},
		},
	}

	m.emails["e-receipt-sub-1"] = Email{
		ID:         "e-receipt-sub-1",
		BlobID:     "blob-raw-rec-sub",
		ThreadID:   "t-rec-sub",
		MailboxIDs: map[string]bool{"mb-work-receipts-2026": true},
		Keywords:   map[string]bool{},
		Size:       500,
		ReceivedAt: "2026-03-04T08:00:00Z",
		Subject:    "Nested 2026 Receipt",
		TextBody:   []EmailBodyPart{{PartID: "1", Type: "text/plain"}},
		BodyValues: map[string]EmailBodyValue{
			"1": {Value: "Nested 2026 body"},
		},
	}

	m.threads["t-cross"] = Thread{
		ID:       "t-cross",
		EmailIDs: []string{"e-agent-1", "e-private-1", "e-agent-sub-1", "e-agent-multi"},
	}
	m.threads["t-private-only"] = Thread{
		ID:       "t-private-only",
		EmailIDs: []string{"e-private-only"},
	}
	m.threads["t-receipt"] = Thread{
		ID:       "t-receipt",
		EmailIDs: []string{"e-receipt-1"},
	}

	m.blobs["blob-att-text"] = []byte("hello attachment!\n")
	m.blobs["blob-att-bin"] = []byte{0x89, 0x50, 0x4e, 0x47}
	m.blobs["blob-att-huge"] = make([]byte, 10000)
	m.blobs["blob-att-lying"] = make([]byte, 5000) // Declared size is 10, actual is 5000.
	m.blobs["blob-secret-att"] = []byte("SECRET_PAYLOAD")
	m.blobs["blob-raw-agent-1"] = []byte("RAW RFC5322 MESSAGE")

	mux := http.NewServeMux()
	mux.HandleFunc("/jmap/session", m.handleSession)
	mux.HandleFunc("/jmap/api", m.handleAPI)
	mux.HandleFunc("/jmap/download/", m.handleDownload)

	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockJMAPServer) sessionURL() string {
	return m.server.URL + "/jmap/session"
}

func (m *mockJMAPServer) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	m.mu.Lock()
	expected := "Bearer " + m.token
	m.mu.Unlock()
	if r.Header.Get("Authorization") != expected {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	return true
}

func (m *mockJMAPServer) handleSession(w http.ResponseWriter, r *http.Request) {
	if !m.checkAuth(w, r) {
		return
	}
	m.mu.Lock()
	readOnly := m.isReadOnly
	m.mu.Unlock()
	sess := Session{
		Capabilities: map[string]json.RawMessage{
			CapabilityCore: json.RawMessage(`{}`),
			CapabilityMail: json.RawMessage(`{}`),
		},
		Accounts: map[string]Account{
			m.accountID: {
				Name:       "test@example.com",
				IsPersonal: true,
				IsReadOnly: readOnly,
				AccountCapabilities: map[string]json.RawMessage{
					CapabilityMail: json.RawMessage(`{}`),
				},
			},
		},
		PrimaryAccounts: map[string]string{
			CapabilityMail: m.accountID,
		},
		Username:    "test@example.com",
		APIURL:      m.server.URL + "/jmap/api",
		DownloadURL: m.server.URL + "/jmap/download/{accountId}/{blobId}/{name}?accept={type}",
		State:       "s1",
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(sess)
}

func (m *mockJMAPServer) handleAPI(w http.ResponseWriter, r *http.Request) {
	if !m.checkAuth(w, r) {
		return
	}

	var req Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}

	responses := make([]Invocation, 0, len(req.MethodCalls))
	queryResults := make(map[string][]string)

	for _, call := range req.MethodCalls {
		m.mu.Lock()
		m.lastMethodNamesCalled = append(m.lastMethodNamesCalled, call.Name)
		m.mu.Unlock()

		rawArgs, _ := call.Args.(json.RawMessage)

		switch call.Name {
		case "Mailbox/get":
			m.mu.Lock()
			m.mailboxGetCalls++
			fail := m.failMailboxGet
			mbs := make([]Mailbox, len(m.mailboxes))
			copy(mbs, m.mailboxes)
			m.mu.Unlock()

			if fail {
				responses = append(responses, Invocation{
					Name:   "error",
					Args:   MethodError{Type: "serverFail", Description: "injected mailbox failure"},
					CallID: call.CallID,
				})
				continue
			}

			responses = append(responses, Invocation{
				Name: "Mailbox/get",
				Args: MailboxGetResponse{
					AccountID: m.accountID,
					State:     "mb-state",
					List:      mbs,
				},
				CallID: call.CallID,
			})

		case "Email/query":
			var qArgs struct {
				Filter   json.RawMessage `json:"filter"`
				Position int             `json:"position"`
				Limit    int             `json:"limit"`
			}
			_ = json.Unmarshal(rawArgs, &qArgs)

			m.mu.Lock()
			m.lastQueryFilterRaw = append([]byte(nil), qArgs.Filter...)
			ignoreFilter := m.ignoreQueryFilter
			var matched []Email
			for _, em := range m.emails {
				if ignoreFilter || evalMockFilter(qArgs.Filter, em) {
					matched = append(matched, em)
				}
			}
			m.mu.Unlock()

			sort.Slice(matched, func(i, j int) bool {
				if matched[i].ReceivedAt == matched[j].ReceivedAt {
					return matched[i].ID < matched[j].ID
				}
				return matched[i].ReceivedAt > matched[j].ReceivedAt
			})

			total := len(matched)
			start := qArgs.Position
			if start > len(matched) {
				start = len(matched)
			}
			end := len(matched)
			if qArgs.Limit > 0 && start+qArgs.Limit < end {
				end = start + qArgs.Limit
			}
			ids := make([]string, 0, end-start)
			for _, em := range matched[start:end] {
				ids = append(ids, em.ID)
			}
			queryResults[call.CallID] = ids

			responses = append(responses, Invocation{
				Name: "Email/query",
				Args: EmailQueryResponse{
					AccountID: m.accountID,
					Position:  qArgs.Position,
					IDs:       ids,
					Total:     &total,
				},
				CallID: call.CallID,
			})

		case "Email/get":
			var gArgs struct {
				IDs    []string         `json:"ids"`
				RefIDs *ResultReference `json:"#ids"`
			}
			_ = json.Unmarshal(rawArgs, &gArgs)

			ids := gArgs.IDs
			if gArgs.RefIDs != nil {
				ids = queryResults[gArgs.RefIDs.ResultOf]
			}

			m.mu.Lock()
			list := make([]Email, 0, len(ids))
			var notFound []string
			for _, id := range ids {
				if em, ok := m.emails[id]; ok {
					list = append(list, em)
				} else {
					notFound = append(notFound, id)
				}
			}
			m.mu.Unlock()

			responses = append(responses, Invocation{
				Name: "Email/get",
				Args: EmailGetResponse{
					AccountID: m.accountID,
					List:      list,
					NotFound:  notFound,
				},
				CallID: call.CallID,
			})

		case "Thread/get":
			var tArgs struct {
				IDs []string `json:"ids"`
			}
			_ = json.Unmarshal(rawArgs, &tArgs)

			m.mu.Lock()
			list := make([]Thread, 0, len(tArgs.IDs))
			var notFound []string
			for _, id := range tArgs.IDs {
				if th, ok := m.threads[id]; ok {
					list = append(list, th)
				} else {
					notFound = append(notFound, id)
				}
			}
			m.mu.Unlock()

			responses = append(responses, Invocation{
				Name: "Thread/get",
				Args: ThreadGetResponse{
					AccountID: m.accountID,
					List:      list,
					NotFound:  notFound,
				},
				CallID: call.CallID,
			})

		case "Email/set":
			var sArgs struct {
				Update map[string]map[string]any `json:"update"`
			}
			_ = json.Unmarshal(rawArgs, &sArgs)

			m.mu.Lock()
			m.emailSetCalls++
			m.lastEmailSetRaw = append([]byte(nil), rawArgs...)
			readOnly := m.isReadOnly
			updated := make(map[string]json.RawMessage)
			notUpdated := make(map[string]SetError)

			if readOnly {
				m.mu.Unlock()
				responses = append(responses, Invocation{
					Name:   "error",
					Args:   MethodError{Type: "accountReadOnly", Description: "account is read-only"},
					CallID: call.CallID,
				})
				continue
			}

			for id, patch := range sArgs.Update {
				em, ok := m.emails[id]
				if !ok {
					notUpdated[id] = SetError{Type: "notFound"}
					continue
				}
				nextMailboxes := make(map[string]bool, len(em.MailboxIDs))
				for k, v := range em.MailboxIDs {
					if v {
						nextMailboxes[k] = true
					}
				}
				invalid := false
				for ptr, val := range patch {
					if !strings.HasPrefix(ptr, "mailboxIds/") {
						invalid = true
						break
					}
					escapedID := strings.TrimPrefix(ptr, "mailboxIds/")
					mbID := strings.NewReplacer("~1", "/", "~0", "~").Replace(escapedID)
					if val == nil {
						delete(nextMailboxes, mbID)
					} else if b, ok := val.(bool); ok && b {
						nextMailboxes[mbID] = true
					} else {
						invalid = true
						break
					}
				}
				if invalid || len(nextMailboxes) == 0 {
					notUpdated[id] = SetError{Type: "invalidProperties"}
					continue
				}
				em.MailboxIDs = nextMailboxes
				m.emails[id] = em
				updated[id] = json.RawMessage(`null`)
			}
			m.mu.Unlock()

			responses = append(responses, Invocation{
				Name: "Email/set",
				Args: EmailSetResponse{
					AccountID:  m.accountID,
					Updated:    updated,
					NotUpdated: notUpdated,
				},
				CallID: call.CallID,
			})

		default:
			responses = append(responses, Invocation{
				Name:   "error",
				Args:   MethodError{Type: "unknownMethod"},
				CallID: call.CallID,
			})
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(Response{
		MethodResponses: responses,
		SessionState:    "s1",
	})
}

func (m *mockJMAPServer) handleDownload(w http.ResponseWriter, r *http.Request) {
	if !m.checkAuth(w, r) {
		return
	}
	// Path format: /jmap/download/{accountId}/{blobId}/{name}
	trimmed := strings.TrimPrefix(r.URL.Path, "/jmap/download/")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 3 {
		http.NotFound(w, r)
		return
	}
	blobID := parts[1]

	m.mu.Lock()
	m.blobDownloadCalls++
	data, ok := m.blobs[blobID]
	m.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func evalMockFilter(raw json.RawMessage, em Email) bool {
	if len(raw) == 0 {
		return true
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return false
	}

	if opRaw, hasOp := obj["operator"]; hasOp {
		var op string
		_ = json.Unmarshal(opRaw, &op)
		var conds []json.RawMessage
		_ = json.Unmarshal(obj["conditions"], &conds)

		switch op {
		case "AND":
			for _, c := range conds {
				if !evalMockFilter(c, em) {
					return false
				}
			}
			return true
		case "OR":
			for _, c := range conds {
				if evalMockFilter(c, em) {
					return true
				}
			}
			return false
		case "NOT":
			for _, c := range conds {
				if evalMockFilter(c, em) {
					return false
				}
			}
			return true
		}
		return false
	}

	var cond FilterCondition
	if err := json.Unmarshal(raw, &cond); err != nil {
		return false
	}
	if cond.InMailbox != "" && !em.MailboxIDs[cond.InMailbox] {
		return false
	}
	if cond.Subject != "" && !strings.Contains(strings.ToLower(em.Subject), strings.ToLower(cond.Subject)) {
		return false
	}
	if cond.Text != "" {
		haystack := strings.ToLower(em.Subject + " " + em.Preview)
		for _, bv := range em.BodyValues {
			haystack += " " + strings.ToLower(bv.Value)
		}
		if !strings.Contains(haystack, strings.ToLower(cond.Text)) {
			return false
		}
	}
	if cond.From != "" {
		matched := false
		for _, a := range em.From {
			if strings.Contains(strings.ToLower(a.Name+" "+a.Email), strings.ToLower(cond.From)) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if cond.HasAttachment != nil && em.HasAttachment != *cond.HasAttachment {
		return false
	}
	if cond.NotKeyword != "" && em.Keywords[cond.NotKeyword] {
		return false
	}
	if cond.HasKeyword != "" && !em.Keywords[cond.HasKeyword] {
		return false
	}
	if cond.Before != "" && !(em.ReceivedAt < cond.Before) {
		return false
	}
	if cond.After != "" && !(em.ReceivedAt >= cond.After) {
		return false
	}
	return true
}
