package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSimpleAuthMiddleware(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	cases := []struct {
		name       string
		header     string
		url        string
		allowQuery string
		want       int
	}{
		{"bearer ok", "Bearer s3cret", "/mcp", "", http.StatusOK},
		{"bearer wrong", "Bearer nope", "/mcp", "", http.StatusUnauthorized},
		{"no scheme", "s3cret", "/mcp", "", http.StatusUnauthorized},
		{"none", "", "/mcp", "", http.StatusUnauthorized},
		{"query refused by default", "", "/mcp?token=s3cret", "", http.StatusUnauthorized},
		{"query when allowed", "", "/mcp?token=s3cret", "true", http.StatusOK},
		{"empty query when allowed", "", "/mcp?token=", "true", http.StatusUnauthorized},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("AH_MCP_ALLOW_QUERY_TOKEN", c.allowQuery)
			req := httptest.NewRequest(http.MethodPost, c.url, nil)
			if c.header != "" {
				req.Header.Set("Authorization", c.header)
			}
			rec := httptest.NewRecorder()
			simpleAuthMiddleware("s3cret", ok).ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Errorf("got %d, want %d", rec.Code, c.want)
			}
		})
	}
}

func TestTokenMatchesEmptyToken(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/mcp?token=", nil)
	req.Header.Set("Authorization", "Bearer ")
	if tokenMatches(req, "", true) {
		t.Error("an empty server token must never match")
	}
}
