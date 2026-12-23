package mcp

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
)

const maxHTTPBodyBytes = 1 * 1024 * 1024 // 1 MiB

// HTTPOptions configures the Streamable HTTP MCP handler.
type HTTPOptions struct {
	EndpointPath string
	AuthToken    string
}

// NewHTTPHandler constructs an http.Handler serving the MCP Streamable HTTP
// endpoint and an unauthenticated /healthz probe.
func NewHTTPHandler(srv *Server, opts HTTPOptions) http.Handler {
	endpoint := strings.TrimSpace(opts.EndpointPath)
	if endpoint == "" {
		endpoint = "/mcp"
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", handleHealthz)
	mux.HandleFunc(endpoint, func(w http.ResponseWriter, r *http.Request) {
		if opts.AuthToken != "" && !validBearerToken(r.Header.Get("Authorization"), opts.AuthToken) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="jmap-mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		switch r.Method {
		case http.MethodPost:
			handleMCPPost(srv, w, r)
		case http.MethodGet, http.MethodDelete:
			// Stateless Streamable HTTP server: no unsolicited SSE streams or
			// server-side sessions.
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		default:
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	return mux
}

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
	}
}

func handleMCPPost(srv *Server, w http.ResponseWriter, r *http.Request) {
	if ct := r.Header.Get("Content-Type"); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "application/json" {
			http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
			return
		}
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxHTTPBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}

	respPayload, hasResp := srv.HandlePayload(r.Context(), body)
	if !hasResp {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	if prefersSSEOnly(r.Header.Get("Accept")) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", respPayload)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(respPayload)
}

func validBearerToken(authHeader, expected string) bool {
	if authHeader == "" || expected == "" {
		return false
	}
	scheme, token, found := strings.Cut(authHeader, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	token = strings.TrimSpace(token)
	return subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1
}

// prefersSSEOnly returns true only when the client explicitly asks for
// text/event-stream and does NOT accept application/json or */*.
func prefersSSEOnly(accept string) bool {
	if strings.TrimSpace(accept) == "" {
		return false
	}
	lower := strings.ToLower(accept)
	wantsSSE := strings.Contains(lower, "text/event-stream")
	acceptsJSON := strings.Contains(lower, "application/json") || strings.Contains(lower, "*/*")
	return wantsSSE && !acceptsJSON
}
