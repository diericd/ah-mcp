package skillsext

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const skillMD = "---\nname: demo\ndescription: Demo skill for tests.\nmetadata:\n  owner: test\n---\n\n# Demo\n\nDo the thing.\n"

func newRegistry(t *testing.T) (*Registry, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "SKILL.md")
	if err := os.WriteFile(p, []byte(skillMD), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Registry{}
	err := r.Add("demo", func() (map[string][]byte, error) {
		b, err := os.ReadFile(p)
		return map[string][]byte{"SKILL.md": b}, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return r, p
}

func newServer(r *Registry) *server.MCPServer {
	s := server.NewMCPServer("t", "1", r.Capability())
	r.RegisterResources(s)
	return s
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// TestHTTPConformance drives the server with mcp-go's own skills client.
func TestHTTPConformance(t *testing.T) {
	r, p := newRegistry(t)
	ts := httptest.NewServer(r.HTTP(server.NewStreamableHTTPServer(newServer(r))))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := client.NewStreamableHttpClient(ts.URL + "/mcp")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	init, err := c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{
		ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
		ClientInfo:      mcp.Implementation{Name: "test", Version: "1"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if init.ProtocolVersion != mcp.LATEST_PROTOCOL_VERSION {
		t.Errorf("protocol %s, want %s", init.ProtocolVersion, mcp.LATEST_PROTOCOL_VERSION)
	}
	if _, ok := init.Capabilities.Extensions[mcp.ExtensionSkills]; !ok {
		t.Errorf("extension not declared: %+v", init.Capabilities.Extensions)
	}
	if init.Capabilities.Resources == nil {
		t.Error("resources capability missing")
	}

	list, err := c.ListSkills(ctx, mcp.ListSkillsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Skills) != 1 {
		t.Fatalf("skills: %+v", list.Skills)
	}
	sk := list.Skills[0]
	if err := sk.Validate(); err != nil {
		t.Fatal(err)
	}
	if sk.URI != "skill://demo/SKILL.md" || sk.Name() != "demo" || sk.Description() != "Demo skill for tests." {
		t.Errorf("entry: %+v", sk)
	}
	if md, _ := sk.Frontmatter["metadata"].(map[string]any); md["owner"] != "test" {
		t.Errorf("frontmatter not verbatim: %+v", sk.Frontmatter)
	}

	got, err := c.GetSkill(ctx, mcp.GetSkillRequest{Params: mcp.GetSkillParams{URI: sk.URI}})
	if err != nil {
		t.Fatal(err)
	}
	f, ok := got.Skill.File(sk.URI)
	if !ok {
		t.Fatal("manifest lacks SKILL.md")
	}
	rr, err := c.ReadSkillResource(ctx, sk.URI)
	if err != nil {
		t.Fatal(err)
	}
	text := rr.Contents[0].(mcp.TextResourceContents).Text
	if digest([]byte(text)) != f.Digest || int64(len(text)) != f.Size {
		t.Errorf("read content does not match manifest: %s/%d vs %s/%d", digest([]byte(text)), len(text), f.Digest, f.Size)
	}

	// An edit shows up without a restart, digest included.
	if err := os.WriteFile(p, []byte(skillMD+"More.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got2, err := c.GetSkill(ctx, mcp.GetSkillRequest{Params: mcp.GetSkillParams{URI: sk.URI}})
	if err != nil {
		t.Fatal(err)
	}
	if f2, _ := got2.Skill.File(sk.URI); f2.Digest == f.Digest {
		t.Error("digest did not follow the edit")
	}

	_, err = c.GetSkill(ctx, mcp.GetSkillRequest{Params: mcp.GetSkillParams{URI: "skill://nope/SKILL.md"}})
	if err == nil || !strings.Contains(err.Error(), "unknown skill") {
		t.Errorf("unknown skill: %v", err)
	}
}

func TestHandleErrorCodeAndPassThrough(t *testing.T) {
	r, _ := newRegistry(t)
	resp, ok := r.Handle([]byte(`{"jsonrpc":"2.0","id":7,"method":"skills/get","params":{"uri":"skill://x/SKILL.md"}}`))
	if !ok {
		t.Fatal("not handled")
	}
	var out struct {
		ID    int `json:"id"`
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(resp, &out); err != nil || out.ID != 7 || out.Error.Code != -32602 {
		t.Errorf("got %s", resp)
	}
	if _, ok := r.Handle([]byte(`{"jsonrpc":"2.0","id":8,"method":"tools/list"}`)); ok {
		t.Error("tools/list must pass through")
	}
	if resp, ok := r.Handle([]byte(`{"jsonrpc":"2.0","method":"skills/list"}`)); !ok || resp != nil {
		t.Error("notification must be swallowed without a reply")
	}
}

func TestAddRejectsBadSkill(t *testing.T) {
	r := &Registry{}
	if err := r.Add("demo", func() (map[string][]byte, error) {
		return map[string][]byte{"SKILL.md": []byte("# no frontmatter\n")}, nil
	}); err == nil {
		t.Error("missing frontmatter accepted")
	}
	if err := r.Add("demo", func() (map[string][]byte, error) {
		return map[string][]byte{"SKILL.md": []byte("---\nname: other\ndescription: d\n---\n")}, nil
	}); err == nil {
		t.Error("name/path mismatch accepted")
	}
}

// TestStdio checks that skills calls are answered and everything else still reaches the server.
func TestStdio(t *testing.T) {
	r, _ := newRegistry(t)
	s := newServer(r)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	in, out := r.Stdio(inR, outW)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = server.NewStdioServer(s).Listen(ctx, in, out) }()

	lines := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + mcp.LATEST_PROTOCOL_VERSION + `","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"skills/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"skill://demo/SKILL.md"}}`,
	}
	go func() {
		for _, l := range lines {
			_, _ = inW.Write([]byte(l + "\n"))
		}
	}()
	got := map[float64]map[string]any{}
	sc := bufio.NewScanner(outR)
	done := make(chan struct{})
	go func() {
		for len(got) < 3 && sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				if id, ok := m["id"].(float64); ok {
					got[id] = m
				}
			}
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("timeout, got %v", got)
	}
	caps := got[1]["result"].(map[string]any)["capabilities"].(map[string]any)
	if _, ok := caps["extensions"].(map[string]any)[mcp.ExtensionSkills]; !ok {
		t.Errorf("initialize: %v", got[1])
	}
	skills := got[2]["result"].(map[string]any)["skills"].([]any)
	lr := got[2]["result"].(map[string]any)
	if lr["ttlMs"] != float64(0) || lr["cacheScope"] != "private" {
		t.Errorf("skills/list cache hints: %v", lr)
	}
	if len(skills) != 1 || lr["resultType"] != "complete" {
		t.Errorf("skills/list: %v", got[2])
	}
	if got[3]["result"] == nil {
		t.Errorf("resources/read: %v", got[3])
	}
}
