package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mrserzhan/ah-mcp/skillsext"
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

func TestSkillsBehindAuth(t *testing.T) {
	skills := &skillsext.Registry{}
	if err := skills.Add("demo", func() (map[string][]byte, error) {
		return map[string][]byte{"SKILL.md": []byte("---\nname: demo\ndescription: d\n---\nbody\n")}, nil
	}); err != nil {
		t.Fatal(err)
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h := streamableHandler("s3cret", skills, next)
	body := `{"jsonrpc":"2.0","id":1,"method":"skills/get","params":{"uri":"skill://demo/SKILL.md"}}`
	for _, tc := range []struct {
		auth string
		want int
	}{{"", http.StatusUnauthorized}, {"Bearer wrong", http.StatusUnauthorized}, {"Bearer s3cret", http.StatusOK}} {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("auth %q: got %d, want %d", tc.auth, rec.Code, tc.want)
		}
		if tc.want == http.StatusOK && !strings.Contains(rec.Body.String(), `"skill://demo/SKILL.md"`) {
			t.Errorf("body: %s", rec.Body.String())
		}
	}
}
