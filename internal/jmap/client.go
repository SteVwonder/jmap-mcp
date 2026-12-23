package jmap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	maxJSONResponseBytes = 32 * 1024 * 1024 // 32 MiB
)

// allowedReadOnlyMethods enforces read-only JMAP usage at the transport layer
// as defense-in-depth.
var allowedReadOnlyMethods = map[string]struct{}{
	"Mailbox/get": {},
	"Email/query": {},
	"Email/get":   {},
	"Thread/get":  {},
}

// Client is a minimal, read-only JMAP RFC 8620/8621 HTTP client.
type Client struct {
	sessionURL string
	token      string
	accountID  string
	httpClient *http.Client

	mu      sync.RWMutex
	session *Session
}

// ClientOptions configures a JMAP Client.
type ClientOptions struct {
	SessionURL string
	Token      string
	AccountID  string
	Timeout    time.Duration
	HTTPClient *http.Client
}

// NewClient constructs a JMAP Client.
func NewClient(opts ClientOptions) (*Client, error) {
	if strings.TrimSpace(opts.SessionURL) == "" {
		return nil, errors.New("jmap session URL is required")
	}
	if strings.TrimSpace(opts.Token) == "" {
		return nil, errors.New("jmap API token is required")
	}
	u, err := url.Parse(opts.SessionURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("invalid jmap session URL %q", opts.SessionURL)
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		timeout := opts.Timeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		httpClient = &http.Client{
			Timeout: timeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("stopped after 5 redirects")
				}
				// Strip bearer token if redirected to a different host.
				if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
					req.Header.Del("Authorization")
				}
				return nil
			},
		}
	}

	return &Client{
		sessionURL: opts.SessionURL,
		token:      opts.Token,
		accountID:  strings.TrimSpace(opts.AccountID),
		httpClient: httpClient,
	}, nil
}

// DiscoverSession fetches and validates the JMAP Session document.
func (c *Client) DiscoverSession(ctx context.Context) (*Session, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.sessionURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create session request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch jmap session: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("jmap session returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var sess Session
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONResponseBytes)).Decode(&sess); err != nil {
		return nil, fmt.Errorf("decode jmap session: %w", err)
	}

	if err := c.validateSession(&sess); err != nil {
		return nil, err
	}

	accountID, err := c.resolveAccountID(&sess)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	c.session = &sess
	c.accountID = accountID
	c.mu.Unlock()

	return &sess, nil
}

func (c *Client) validateSession(sess *Session) error {
	if _, ok := sess.Capabilities[CapabilityMail]; !ok {
		return fmt.Errorf("jmap session does not advertise mail capability (%s)", CapabilityMail)
	}
	if strings.TrimSpace(sess.APIURL) == "" {
		return errors.New("jmap session missing apiUrl")
	}
	if err := c.validateUpstreamURL("apiUrl", sess.APIURL); err != nil {
		return err
	}
	if strings.TrimSpace(sess.DownloadURL) != "" {
		// Validate template prefix scheme/host (replace template tokens for URL parsing).
		probe := replaceTemplateVars(sess.DownloadURL, "acc", "blob", "name", "application/octet-stream")
		if err := c.validateUpstreamURL("downloadUrl", probe); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) validateUpstreamURL(label, rawURL string) error {
	base, err := url.Parse(c.sessionURL)
	if err != nil {
		return err
	}
	target, err := url.Parse(rawURL)
	if err != nil || target.Host == "" {
		return fmt.Errorf("jmap session has invalid %s %q", label, rawURL)
	}
	if target.Scheme == "https" {
		return nil
	}
	if target.Scheme == "http" && base.Scheme == "http" {
		return nil
	}
	return fmt.Errorf("jmap session %s uses disallowed scheme %q", label, target.Scheme)
}

func (c *Client) resolveAccountID(sess *Session) (string, error) {
	accountID := c.accountID
	if accountID == "" {
		accountID = sess.PrimaryAccounts[CapabilityMail]
	}
	if accountID == "" {
		return "", errors.New("jmap session has no primary mail account; set JMAP_ACCOUNT_ID explicitly")
	}
	acct, ok := sess.Accounts[accountID]
	if !ok {
		return "", fmt.Errorf("jmap account %q not found in session", accountID)
	}
	if _, hasMail := acct.AccountCapabilities[CapabilityMail]; !hasMail {
		return "", fmt.Errorf("jmap account %q does not have mail capability (%s)", accountID, CapabilityMail)
	}
	return accountID, nil
}

// AccountID returns the resolved JMAP mail account ID.
func (c *Client) AccountID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.accountID
}

// Call executes one or more read-only JMAP method calls against the discovered apiUrl.
func (c *Client) Call(ctx context.Context, calls ...Invocation) (*Response, error) {
	if len(calls) == 0 {
		return nil, errors.New("jmap call requires at least one method invocation")
	}
	for _, inv := range calls {
		if _, ok := allowedReadOnlyMethods[inv.Name]; !ok {
			return nil, fmt.Errorf("disallowed JMAP method %q (read-only client)", inv.Name)
		}
	}

	c.mu.RLock()
	sess := c.session
	c.mu.RUnlock()
	if sess == nil {
		return nil, errors.New("jmap session not initialized")
	}

	payload := Request{
		Using:       []string{CapabilityCore, CapabilityMail},
		MethodCalls: calls,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal jmap request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sess.APIURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create jmap API request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("execute jmap request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("jmap API returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	var jmapResp Response
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONResponseBytes)).Decode(&jmapResp); err != nil {
		return nil, fmt.Errorf("decode jmap response: %w", err)
	}
	return &jmapResp, nil
}

// GetMailboxes fetches all mailboxes for the account via Mailbox/get.
func (c *Client) GetMailboxes(ctx context.Context) ([]Mailbox, error) {
	resp, err := c.Call(ctx, Invocation{
		Name: "Mailbox/get",
		Args: map[string]any{
			"accountId": c.AccountID(),
			"ids":       nil,
		},
		CallID: "m0",
	})
	if err != nil {
		return nil, err
	}

	var out MailboxGetResponse
	if err := decodeMethodResponse(resp, "m0", "Mailbox/get", &out); err != nil {
		return nil, err
	}
	return out.List, nil
}

// DownloadBlob downloads a verified attachment blob using the session downloadUrl
// template, enforcing maxBytes on the response body.
func (c *Client) DownloadBlob(ctx context.Context, blobID, name, contentType string, maxBytes int64) ([]byte, error) {
	c.mu.RLock()
	sess := c.session
	accountID := c.accountID
	c.mu.RUnlock()

	if sess == nil {
		return nil, errors.New("jmap session not initialized")
	}
	if strings.TrimSpace(sess.DownloadURL) == "" {
		return nil, errors.New("jmap session does not provide a downloadUrl")
	}
	if strings.TrimSpace(blobID) == "" {
		return nil, errors.New("blobId is required")
	}
	if name == "" {
		name = "attachment"
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	downloadURL := expandDownloadURL(sess.DownloadURL, accountID, blobID, name, contentType)
	if err := c.validateUpstreamURL("downloadUrl", downloadURL); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create blob download request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download blob: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("blob download returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	if resp.ContentLength > 0 && resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("attachment exceeds maximum allowed size (%d > %d bytes)", resp.ContentLength, maxBytes)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read blob body: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("attachment exceeds maximum allowed size (%d bytes)", maxBytes)
	}
	return data, nil
}

// decodeMethodResponse finds the response matching callID and decodes it into dst.
// If the JMAP server returned an "error" invocation, a descriptive error is returned.
func decodeMethodResponse(resp *Response, callID, expectedMethod string, dst any) error {
	for _, inv := range resp.MethodResponses {
		if inv.CallID != callID {
			continue
		}
		raw, ok := inv.Args.(json.RawMessage)
		if !ok {
			return fmt.Errorf("unexpected response args type for %s", callID)
		}
		if inv.Name == "error" {
			var merr MethodError
			if err := json.Unmarshal(raw, &merr); err != nil {
				return fmt.Errorf("jmap method %s returned error: %s", expectedMethod, string(raw))
			}
			if merr.Description != "" {
				return fmt.Errorf("jmap method %s error (%s): %s", expectedMethod, merr.Type, merr.Description)
			}
			return fmt.Errorf("jmap method %s error: %s", expectedMethod, merr.Type)
		}
		if inv.Name != expectedMethod {
			return fmt.Errorf("expected jmap method response %q for %s, got %q", expectedMethod, callID, inv.Name)
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			return fmt.Errorf("decode %s response: %w", expectedMethod, err)
		}
		return nil
	}
	return fmt.Errorf("missing jmap response for call %q (%s)", callID, expectedMethod)
}

// expandDownloadURL performs RFC 6570 simple string expansion for JMAP downloadUrl
// templates (e.g., https://api.fastmail.com/jmap/download/{accountId}/{blobId}/{name}?accept={type}).
func expandDownloadURL(tmpl, accountID, blobID, name, contentType string) string {
	qIdx := strings.IndexByte(tmpl, '?')
	if qIdx < 0 {
		return replaceTemplateVars(
			tmpl,
			url.PathEscape(accountID),
			url.PathEscape(blobID),
			url.PathEscape(name),
			url.PathEscape(contentType),
		)
	}
	pathPart := replaceTemplateVars(
		tmpl[:qIdx],
		url.PathEscape(accountID),
		url.PathEscape(blobID),
		url.PathEscape(name),
		url.PathEscape(contentType),
	)
	queryPart := replaceTemplateVars(
		tmpl[qIdx:],
		url.QueryEscape(accountID),
		url.QueryEscape(blobID),
		url.QueryEscape(name),
		url.QueryEscape(contentType),
	)
	return pathPart + queryPart
}

func replaceTemplateVars(s, accountID, blobID, name, contentType string) string {
	r := strings.NewReplacer(
		"{accountId}", accountID,
		"{blobId}", blobID,
		"{name}", name,
		"{type}", contentType,
	)
	return r.Replace(s)
}
