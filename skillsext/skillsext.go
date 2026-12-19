// Package skillsext serves Agent Skills over MCP per the Skills extension
// (io.modelcontextprotocol/skills, SEP-2640). mcp-go v1.10 has the types but no
// server dispatch for skills/list and skills/get, so this package answers those two
// methods in front of the transport. Skill files are plain resources, read with
// resources/read.
package skillsext

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"gopkg.in/yaml.v3"
)

// Loader returns a skill's files keyed by path within the skill directory.
// It must include "SKILL.md". It is called on every request, so edits show up
// without a restart.
type Loader func() (map[string][]byte, error)

type skill struct {
	name  string
	load  Loader
	files []string
}

// Registry holds the skills a server publishes.
type Registry struct {
	skills []skill
}

// Add registers a skill. The file list is fixed here; contents are re-read per request.
func (r *Registry) Add(name string, load Loader) error {
	files, err := load()
	if err != nil {
		return err
	}
	if _, ok := files["SKILL.md"]; !ok {
		return fmt.Errorf("skill %s: no SKILL.md", name)
	}
	sk := skill{name: name, load: load}
	for p := range files {
		sk.files = append(sk.files, p)
	}
	sort.Strings(sk.files)
	if _, err := sk.entry(files); err != nil {
		return err
	}
	r.skills = append(r.skills, sk)
	return nil
}

// Capability is the server option that declares the extension.
func (r *Registry) Capability() server.ServerOption {
	return server.WithExtensions(map[string]any{mcp.ExtensionSkills: map[string]any{}})
}

// RegisterResources exposes every skill file as a skill:// resource.
func (r *Registry) RegisterResources(s *server.MCPServer) {
	for _, sk := range r.skills {
		for _, p := range sk.files {
			uri := sk.uri(p)
			res := mcp.NewResource(uri, p, mcp.WithMIMEType(mimeType(p)))
			if p == "SKILL.md" {
				res = mcp.NewResource(uri, sk.name, mcp.WithMIMEType("text/markdown"),
					mcp.WithResourceDescription(sk.description()))
			}
			s.AddResource(res, func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
				files, err := sk.load()
				if err != nil {
					return nil, err
				}
				b, ok := files[p]
				if !ok {
					return nil, fmt.Errorf("%s: gone", uri)
				}
				return []mcp.ResourceContents{mcp.TextResourceContents{URI: uri, MIMEType: res.MIMEType, Text: string(b)}}, nil
			})
		}
	}
}

func (sk skill) uri(p string) string { return "skill://" + sk.name + "/" + p }

func (sk skill) description() string {
	files, err := sk.load()
	if err != nil {
		return ""
	}
	fm, _ := frontmatter(files["SKILL.md"])
	d, _ := fm["description"].(string)
	return d
}

// entry builds the skills/list and skills/get entry from one load, so digests,
// sizes and the frontmatter describe the same bytes resources/read returns.
func (sk skill) entry(files map[string][]byte) (mcp.Skill, error) {
	fm, err := frontmatter(files["SKILL.md"])
	if err != nil {
		return mcp.Skill{}, fmt.Errorf("skill %s: %w", sk.name, err)
	}
	e := mcp.Skill{URI: sk.uri("SKILL.md"), Frontmatter: fm}
	for _, p := range sk.files {
		b := files[p]
		sum := sha256.Sum256(b)
		e.Resources.Files = append(e.Resources.Files, mcp.SkillFile{
			URI: sk.uri(p), Digest: "sha256:" + hex.EncodeToString(sum[:]), Size: int64(len(b)),
		})
	}
	if err := e.Validate(); err != nil {
		return mcp.Skill{}, fmt.Errorf("skill %s: %w", sk.name, err)
	}
	return e, nil
}

// frontmatter parses the leading YAML block of a SKILL.md.
func frontmatter(b []byte) (map[string]any, error) {
	s := strings.ReplaceAll(string(b), "\r\n", "\n")
	if !strings.HasPrefix(s, "---\n") {
		return nil, errors.New("SKILL.md has no frontmatter")
	}
	end := strings.Index(s[4:], "\n---")
	if end < 0 {
		return nil, errors.New("SKILL.md frontmatter is not closed")
	}
	fm := map[string]any{}
	if err := yaml.Unmarshal([]byte(s[4:4+end]), &fm); err != nil {
		return nil, fmt.Errorf("SKILL.md frontmatter: %w", err)
	}
	return fm, nil
}

func mimeType(p string) string {
	switch path.Ext(p) {
	case ".md":
		return "text/markdown"
	case ".json":
		return "application/json"
	}
	return "text/plain"
}

type rpcRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		URI string `json:"uri"`
	} `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Handle answers one JSON-RPC message if it is skills/list or skills/get.
// ok is false for every other message, which the caller passes on unchanged.
// resp is nil for a notification.
func (r *Registry) Handle(raw []byte) (resp []byte, ok bool) {
	var req rpcRequest
	if json.Unmarshal(raw, &req) != nil {
		return nil, false
	}
	switch mcp.MCPMethod(req.Method) {
	case mcp.MethodSkillsList, mcp.MethodSkillsGet:
	default:
		return nil, false
	}
	if len(req.ID) == 0 || string(req.ID) == "null" {
		return nil, true
	}
	out := rpcResponse{JSONRPC: mcp.JSONRPC_VERSION, ID: req.ID}
	result, rerr := r.answer(req)
	if rerr != nil {
		out.Error = rerr
	} else {
		out.Result = result
	}
	b, err := json.Marshal(out)
	if err != nil {
		b, _ = json.Marshal(rpcResponse{JSONRPC: mcp.JSONRPC_VERSION, ID: req.ID,
			Error: &rpcError{Code: mcp.INTERNAL_ERROR, Message: err.Error()}})
	}
	return b, true
}

func (r *Registry) answer(req rpcRequest) (any, *rpcError) {
	complete := mcp.Result{ResultType: mcp.ResultTypeComplete}
	if mcp.MCPMethod(req.Method) == mcp.MethodSkillsList {
		res := mcp.ListSkillsResult{Skills: []mcp.Skill{}}
		res.Result = complete
		// Contents are re-read per request, so a listing is stale at once.
		res.SetCacheHints(0, mcp.CacheScopePrivate)
		for _, sk := range r.skills {
			e, err := sk.current()
			if err != nil {
				return nil, &rpcError{Code: mcp.INTERNAL_ERROR, Message: err.Error()}
			}
			res.Skills = append(res.Skills, e)
		}
		return res, nil
	}
	for _, sk := range r.skills {
		if sk.uri("SKILL.md") != req.Params.URI {
			continue
		}
		e, err := sk.current()
		if err != nil {
			return nil, &rpcError{Code: mcp.INTERNAL_ERROR, Message: err.Error()}
		}
		res := mcp.GetSkillResult{Skill: e}
		res.Result = complete
		return res, nil
	}
	return nil, &rpcError{Code: mcp.INVALID_PARAMS, Message: "unknown skill: " + req.Params.URI}
}

func (sk skill) current() (mcp.Skill, error) {
	files, err := sk.load()
	if err != nil {
		return mcp.Skill{}, err
	}
	return sk.entry(files)
}

// maxBody bounds the request body the HTTP wrapper buffers.
const maxBody = 4 << 20

// HTTP answers skills methods on a streamable-HTTP endpoint and passes the rest
// to next. Put it behind the auth middleware: skills/get returns skill content.
func (r *Registry) HTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			next.ServeHTTP(w, req)
			return
		}
		body, err := io.ReadAll(io.LimitReader(req.Body, maxBody+1))
		req.Body.Close()
		if err != nil || len(body) > maxBody {
			http.Error(w, "request body too large or unreadable", http.StatusRequestEntityTooLarge)
			return
		}
		if resp, ok := r.Handle(body); ok {
			if resp == nil {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			if sid := req.Header.Get(server.HeaderKeySessionID); sid != "" {
				w.Header().Set(server.HeaderKeySessionID, sid)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(resp)
			return
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.ContentLength = int64(len(body))
		next.ServeHTTP(w, req)
	})
}

// Stdio filters a stdio stream: skills methods are answered here, everything
// else reaches the server through the returned reader. Pass the returned writer
// to the server too, so both sides write whole lines under one lock.
func (r *Registry) Stdio(in io.Reader, out io.Writer) (io.Reader, io.Writer) {
	w := &lockedWriter{w: out}
	pr, pw := io.Pipe()
	go func() {
		br := bufio.NewReader(in)
		for {
			line, err := br.ReadBytes('\n')
			if len(line) > 0 {
				if resp, ok := r.Handle(bytes.TrimSpace(line)); ok {
					if resp != nil {
						_, _ = w.Write(append(resp, '\n'))
					}
				} else if _, werr := pw.Write(line); werr != nil {
					return
				}
			}
			if err != nil {
				if err == io.EOF {
					err = nil
				}
				pw.CloseWithError(err)
				return
			}
		}
	}()
	return pr, w
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Len is the number of registered skills.
func (r *Registry) Len() int { return len(r.skills) }
