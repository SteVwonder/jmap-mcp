package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SteVwonder/jmap-mcp/internal/jmap"
)

type stubMailService struct {
	folders    []jmap.FolderSummary
	searchRes  *jmap.SearchResult
	email      *jmap.EmailDetail
	thread     *jmap.ThreadDetail
	attachment *jmap.AttachmentContent
	err        error
	lastSearch jmap.SearchParams
}

func (s *stubMailService) ListFolders(context.Context) ([]jmap.FolderSummary, error) {
	return s.folders, s.err
}

func (s *stubMailService) SearchEmails(_ context.Context, params jmap.SearchParams) (*jmap.SearchResult, error) {
	s.lastSearch = params
	return s.searchRes, s.err
}

func (s *stubMailService) ReadEmail(context.Context, jmap.ReadEmailParams) (*jmap.EmailDetail, error) {
	return s.email, s.err
}

func (s *stubMailService) ReadThread(context.Context, jmap.ReadThreadParams) (*jmap.ThreadDetail, error) {
	return s.thread, s.err
}

func (s *stubMailService) ReadAttachment(context.Context, jmap.ReadAttachmentParams) (*jmap.AttachmentContent, error) {
	return s.attachment, s.err
}

func newTestMCPServer(mail MailService) *Server {
	srv := NewServer(ServerOptions{Name: "jmap-mcp", Version: "test"})
	RegisterMailTools(srv, mail)
	return srv
}

func TestServer_InitializeAndToolsListReadOnly(t *testing.T) {
	srv := newTestMCPServer(&stubMailService{})

	// Initialize negotiates supported protocol version.
	payload, ok := srv.HandlePayload(context.Background(), []byte(`{
		"jsonrpc":"2.0",
		"id":1,
		"method":"initialize",
		"params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"test","version":"1.0"}}
	}`))
	if !ok {
		t.Fatal("expected initialize response")
	}
	var initResp struct {
		Result InitializeResult `json:"result"`
		Error  *RPCError        `json:"error"`
	}
	if err := json.Unmarshal(payload, &initResp); err != nil {
		t.Fatalf("unmarshal initialize response: %v", err)
	}
	if initResp.Error != nil {
		t.Fatalf("unexpected error: %#v", initResp.Error)
	}
	if initResp.Result.ProtocolVersion != "2025-06-18" {
		t.Fatalf("got protocolVersion %q, want 2025-06-18", initResp.Result.ProtocolVersion)
	}

	// Notification produces no response.
	if _, ok := srv.HandlePayload(context.Background(), []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)); ok {
		t.Fatal("expected no response for notification")
	}

	// tools/list exposes exactly the 5 read-only tools.
	listPayload, ok := srv.HandlePayload(context.Background(), []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	if !ok {
		t.Fatal("expected tools/list response")
	}
	var listResp struct {
		Result ListToolsResult `json:"result"`
	}
	if err := json.Unmarshal(listPayload, &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	wantTools := []string{"list_folders", "search_email", "read_email", "read_thread", "read_attachment"}
	if len(listResp.Result.Tools) != len(wantTools) {
		t.Fatalf("got %d tools, want %d", len(listResp.Result.Tools), len(wantTools))
	}
	for i, tool := range listResp.Result.Tools {
		if tool.Name != wantTools[i] {
			t.Fatalf("tool[%d] = %q, want %q", i, tool.Name, wantTools[i])
		}
		if tool.Annotations == nil || tool.Annotations.ReadOnlyHint == nil || !*tool.Annotations.ReadOnlyHint {
			t.Fatalf("tool %q missing readOnlyHint=true", tool.Name)
		}
		if tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
			t.Fatalf("tool %q missing destructiveHint=false", tool.Name)
		}
	}
}

func TestToolsCall_StrictArgumentValidationBlocksInjectedFields(t *testing.T) {
	stub := &stubMailService{
		searchRes: &jmap.SearchResult{Emails: []jmap.EmailSummary{}},
	}
	srv := newTestMCPServer(stub)

	// Passing an injected JMAP field like inMailbox must fail with -32602 Invalid params.
	payload, ok := srv.HandlePayload(context.Background(), []byte(`{
		"jsonrpc":"2.0",
		"id":10,
		"method":"tools/call",
		"params":{
			"name":"search_email",
			"arguments":{"query":"hello","inMailbox":"mb-private"}
		}
	}`))
	if !ok {
		t.Fatal("expected response")
	}
	var resp RPCResponse
	if err := json.Unmarshal(payload, &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Error == nil || resp.Error.Code != CodeInvalidParams {
		t.Fatalf("expected CodeInvalidParams (-32602) for unknown injected field, got: %s", string(payload))
	}

	// Service error returns CallToolResult with isError=true (MCP spec).
	stub.err = jmap.ErrAccessDenied
	errPayload, _ := srv.HandlePayload(context.Background(), []byte(`{
		"jsonrpc":"2.0",
		"id":11,
		"method":"tools/call",
		"params":{"name":"read_email","arguments":{"email_id":"e-private-1"}}
	}`))
	var callResp struct {
		Result CallToolResult `json:"result"`
		Error  *RPCError      `json:"error"`
	}
	if err := json.Unmarshal(errPayload, &callResp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if callResp.Error != nil {
		t.Fatalf("expected tool-level isError result, got RPC error: %#v", callResp.Error)
	}
	if !callResp.Result.IsError || len(callResp.Result.Content) == 0 {
		t.Fatalf("expected isError=true tool result, got: %#v", callResp.Result)
	}
}

func TestStreamableHTTP_AuthHealthzMethodsAndSSE(t *testing.T) {
	stub := &stubMailService{
		folders: []jmap.FolderSummary{{Path: "Agent", ID: "mb-agent", Name: "Agent"}},
	}
	srv := newTestMCPServer(stub)
	ts := httptest.NewServer(NewHTTPHandler(srv, HTTPOptions{
		EndpointPath: "/mcp",
		AuthToken:    "secret-bearer",
	}))
	defer ts.Close()

	// /healthz works without auth.
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", resp.StatusCode)
	}

	// POST /mcp without auth fails with 401.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp unauth: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST /mcp status = %d, want 401", resp.StatusCode)
	}

	// GET and DELETE return 405 Method Not Allowed when authenticated.
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		req, _ := http.NewRequest(method, ts.URL+"/mcp", nil)
		req.Header.Set("Authorization", "Bearer secret-bearer")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s /mcp: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s /mcp status = %d, want 405", method, resp.StatusCode)
		}
	}

	// Notification returns 202 Accepted.
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	req.Header.Set("Authorization", "Bearer secret-bearer")
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST notification: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", resp.StatusCode)
	}

	// Authenticated tools/call returns 200 JSON.
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_folders","arguments":{}}}`))
	req.Header.Set("Authorization", "Bearer secret-bearer")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST list_folders: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST list_folders status = %d, want 200", resp.StatusCode)
	}
	var toolResp struct {
		Result CallToolResult `json:"result"`
	}
	if err := json.Unmarshal(body, &toolResp); err != nil {
		t.Fatalf("unmarshal tool response: %v", err)
	}
	if len(toolResp.Result.Content) != 1 || !strings.Contains(toolResp.Result.Content[0].Text, `"Agent"`) {
		t.Fatalf("expected Agent folder in tool content, got %s", string(body))
	}

	// SSE-only Accept header returns text/event-stream.
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer secret-bearer")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST ping SSE: %v", err)
	}
	sseBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("got Content-Type %q, want text/event-stream", ct)
	}
	if !strings.HasPrefix(string(sseBody), "event: message\ndata: ") {
		t.Fatalf("unexpected SSE body: %q", string(sseBody))
	}
}

func TestServeStdio_HandlesMultipleLinesAndNotifications(t *testing.T) {
	stub := &stubMailService{
		folders: []jmap.FolderSummary{{Path: "Agent", ID: "mb-agent", Name: "Agent"}},
	}
	srv := newTestMCPServer(stub)

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"ping"}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_folders","arguments":{}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 output lines (notification produces none), got %d:\n%s", len(lines), out.String())
	}
	var line2 struct {
		ID     int            `json:"id"`
		Result CallToolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &line2); err != nil {
		t.Fatalf("unmarshal stdio line 2: %v", err)
	}
	if !strings.Contains(lines[0], `"id":1`) || line2.ID != 2 || len(line2.Result.Content) != 1 || !strings.Contains(line2.Result.Content[0].Text, `"Agent"`) {
		t.Fatalf("unexpected stdio output:\n%s", out.String())
	}
}

type stubArchiveService struct {
	stubMailService
	archiveRes  *jmap.ArchiveResult
	lastArchive jmap.ArchiveEmailParams
}

func (s *stubArchiveService) ArchiveEmail(_ context.Context, params jmap.ArchiveEmailParams) (*jmap.ArchiveResult, error) {
	s.lastArchive = params
	return s.archiveRes, s.err
}

func TestArchiveTool_OptInValidationAndExecution(t *testing.T) {
	stub := &stubArchiveService{
		archiveRes: &jmap.ArchiveResult{
			EmailID:       "e-agent-1",
			ArchiveFolder: "Archive",
			RemovedFrom:   []string{"Agent"},
			Archived:      true,
		},
	}
	srv := NewServer(ServerOptions{Name: "jmap-mcp", Version: "test"})
	RegisterMailTools(srv, stub)
	RegisterArchiveTool(srv, stub)

	// tools/list includes archive_email with expected non-destructive annotations.
	listPayload, ok := srv.HandlePayload(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if !ok {
		t.Fatal("expected tools/list response")
	}
	var listResp struct {
		Result ListToolsResult `json:"result"`
	}
	if err := json.Unmarshal(listPayload, &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 6 {
		t.Fatalf("got %d tools, want 6", len(listResp.Result.Tools))
	}
	archTool := listResp.Result.Tools[5]
	if archTool.Name != "archive_email" {
		t.Fatalf("tool[5] = %q, want archive_email", archTool.Name)
	}
	if archTool.Annotations == nil || archTool.Annotations.ReadOnlyHint == nil || *archTool.Annotations.ReadOnlyHint {
		t.Fatalf("expected archive_email readOnlyHint=false, got %#v", archTool.Annotations)
	}
	if archTool.Annotations.DestructiveHint == nil || *archTool.Annotations.DestructiveHint {
		t.Fatalf("expected archive_email destructiveHint=false, got %#v", archTool.Annotations)
	}
	if archTool.Annotations.IdempotentHint == nil || !*archTool.Annotations.IdempotentHint {
		t.Fatalf("expected archive_email idempotentHint=true, got %#v", archTool.Annotations)
	}

	// Valid archive_email call succeeds.
	callPayload, _ := srv.HandlePayload(context.Background(), []byte(`{
		"jsonrpc":"2.0",
		"id":2,
		"method":"tools/call",
		"params":{"name":"archive_email","arguments":{"email_id":"e-agent-1"}}
	}`))
	var callResp struct {
		Result CallToolResult `json:"result"`
		Error  *RPCError      `json:"error"`
	}
	if err := json.Unmarshal(callPayload, &callResp); err != nil {
		t.Fatalf("unmarshal archive_email response: %v", err)
	}
	if callResp.Error != nil || callResp.Result.IsError {
		t.Fatalf("unexpected error response: %s", string(callPayload))
	}
	if stub.lastArchive.EmailID != "e-agent-1" {
		t.Fatalf("got EmailID %q, want e-agent-1", stub.lastArchive.EmailID)
	}
	if len(callResp.Result.Content) != 1 || !strings.Contains(callResp.Result.Content[0].Text, `"archiveFolder": "Archive"`) {
		t.Fatalf("unexpected archive result content: %#v", callResp.Result.Content)
	}

	// Injected fields (destination folder, mailboxIds, destroy, keywords) must fail with -32602.
	for _, badArgs := range []string{
		`{"email_id":"e-agent-1","folder":"Trash"}`,
		`{"email_id":"e-agent-1","mailboxIds":{"mb-trash":true}}`,
		`{"email_id":"e-agent-1","destroy":["e-agent-1"]}`,
		`{"email_id":"e-agent-1","keywords":{"$seen":true}}`,
		`{"email_id":""}`,
		`{}`,
	} {
		payload, _ := srv.HandlePayload(context.Background(), []byte(`{
			"jsonrpc":"2.0",
			"id":3,
			"method":"tools/call",
			"params":{"name":"archive_email","arguments":`+badArgs+`}
		}`))
		var resp RPCResponse
		if err := json.Unmarshal(payload, &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.Error == nil || resp.Error.Code != CodeInvalidParams {
			t.Fatalf("args %s: expected CodeInvalidParams (-32602), got %s", badArgs, string(payload))
		}
	}

	// Access denied returns tool-level isError=true.
	stub.err = jmap.ErrAccessDenied
	errPayload, _ := srv.HandlePayload(context.Background(), []byte(`{
		"jsonrpc":"2.0",
		"id":4,
		"method":"tools/call",
		"params":{"name":"archive_email","arguments":{"email_id":"e-private-1"}}
	}`))
	var errResp struct {
		Result CallToolResult `json:"result"`
		Error  *RPCError      `json:"error"`
	}
	if err := json.Unmarshal(errPayload, &errResp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if errResp.Error != nil || !errResp.Result.IsError {
		t.Fatalf("expected tool-level isError=true, got %s", string(errPayload))
	}
}
