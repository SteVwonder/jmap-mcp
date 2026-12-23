package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestRunHealthcheck(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	err = runHealthcheck(func(key string) string {
		if key == "MCP_LISTEN_ADDR" {
			return u.Host
		}
		return ""
	})
	if err != nil {
		t.Fatalf("runHealthcheck failed: %v", err)
	}
}
