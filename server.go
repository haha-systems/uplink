package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sys/unix"
)

const version = "0.1.0"

var errPageFull = errors.New("page full")

type service struct {
	config    config
	projects  map[string]*project
	slots     chan struct{}
	audit     *slog.Logger
	auditFile *os.File
	rg        string
}

func newService(c config, configPath string) (*service, error) {
	s := &service{
		config: c, projects: map[string]*project{}, slots: make(chan struct{}, c.MaxConcurrent),
		rg: ripgrepPath(), audit: slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}
	ready := false
	defer func() {
		if !ready {
			s.close()
		}
	}()
	privatePaths := []string{configPath, configPath + ".lock"}
	if c.Audit {
		privatePaths = append(privatePaths, auditFilename(c, configPath))
	}

	for alias, spec := range c.Projects {
		root, err := openProjectRoot(spec.Root)
		if err != nil {
			return nil, fmt.Errorf("open project %q: %w", alias, err)
		}

		exclude := slices.Concat(c.Exclude, spec.Exclude, []string{".uplink-*"})
		for _, local := range privatePaths {
			abs, err := filepath.Abs(local)
			if err != nil {
				_ = root.Close()
				return nil, err
			}

			if parent, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
				abs = filepath.Join(parent, filepath.Base(abs))
			}

			rel, err := filepath.Rel(spec.Root, abs)
			if err == nil && validPath(rel) && rel != "." {
				exclude = append(exclude, globLiteral(rel))
			}
		}

		for i := range exclude {
			exclude[i] = normalized(exclude[i])
		}

		s.projects[alias] = &project{name: alias, description: spec.Description, root: root, exclude: exclude}
	}

	if c.Audit {
		file, err := openAudit(auditFilename(c, configPath))
		if err != nil {
			return nil, err
		}

		s.auditFile = file
		s.audit = slog.New(slog.NewJSONHandler(file, nil))
	}

	ready = true
	return s, nil
}

func globLiteral(name string) string {
	return strings.NewReplacer("\\", "\\\\", "*", "\\*", "?", "\\?", "[", "\\[", "]", "\\]",
		"{", "\\{", "}", "\\}").Replace(name)
}

func openAudit(name string) (*os.File, error) {
	fd, err := unix.Open(name, unix.O_WRONLY|unix.O_APPEND|unix.O_CREAT|unix.O_CLOEXEC|
		unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}

	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	if err == nil {
		stat, ok := info.Sys().(*syscall.Stat_t)
		if info.Mode().IsRegular() && info.Mode().Perm()&0o077 == 0 &&
			ok && stat.Nlink == 1 && int(stat.Uid) == os.Geteuid() {

			return file, nil
		}
	}

	_ = file.Close()
	return nil, errors.New("audit log must be a private, user-owned regular file")
}

func (s *service) close() {
	for _, p := range s.projects {
		_ = p.root.Close()
	}

	if s.auditFile != nil {
		_ = s.auditFile.Close()
	}
}

func (s *service) project(alias string) (*project, error) {
	p := s.projects[alias]
	if p == nil {
		return nil, requestError("unknown project alias")
	}

	return p, nil
}

func (s *service) selectProjects(alias string) ([]*project, error) {
	if alias != "" {
		p, err := s.project(alias)
		return []*project{p}, err
	}

	names := slices.Sorted(maps.Keys(s.projects))
	projects := make([]*project, 0, len(names))
	for _, name := range names {
		projects = append(projects, s.projects[name])
	}

	return projects, nil
}

type result struct {
	Items      []json.RawMessage `json:"items"`
	Truncated  bool              `json:"truncated"`
	NextOffset *int              `json:"next_offset,omitempty"`
	Metadata   any               `json:"metadata,omitempty"`
	Notice     string            `json:"notice,omitempty"`
}

type page struct {
	result
	skip      int
	seen      int
	limit     int
	remaining int
}

func (s *service) page(offset, limit int, metadata any) *page {
	if limit <= 0 || limit > s.config.MaxSearchResults {
		limit = s.config.MaxSearchResults
	}

	meta, _ := json.Marshal(metadata)
	return &page{
		result: result{Items: []json.RawMessage{}, Metadata: metadata},
		skip:   offset, limit: limit, remaining: (s.config.MaxResponseBytes-384)/2 - len(meta)*2,
	}
}

func (p *page) add(value any) bool {
	if p.seen < p.skip {
		p.seen++
		return true
	}

	raw, err := json.Marshal(value)
	if err != nil || len(p.Items) >= p.limit || wireCost(raw) > p.remaining {
		if len(p.Items) == 0 {
			p.Items = append(p.Items, json.RawMessage(`{"omitted":"item exceeds byte budget"}`))
			p.seen++
		}

		p.Truncated = true
		p.NextOffset = new(p.seen)
		return false
	}

	p.remaining -= wireCost(raw) + 1
	p.Items = append(p.Items, raw)
	p.seen++
	return true
}

func wireCost(raw []byte) int {
	quoted, _ := json.Marshal(string(raw))
	return max(len(raw), len(quoted))
}

func (p *page) finish(err error) (result, error) {
	switch {
	case err == nil, errors.Is(err, errPageFull):
	case errors.Is(err, errScan):
		p.Truncated = true
		p.Notice = "Directory exceeds the scan limit."

	default:
		return result{}, err
	}

	return p.result, nil
}

type requestMeta struct {
	alias  string
	path   string
	offset int
}

func register[In any](s *service, server *mcp.Server, name, description string,
	meta func(In) requestMeta, run func(context.Context, In) (result, error),
) {
	mcp.AddTool(server, &mcp.Tool{
		Name: name, Description: description,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		start := time.Now()
		request := meta(in)
		outcome := "rejected"
		defer func() {
			alias, namePath := s.auditFields(request)
			s.audit.Info("tool call", "tool", name, "project", alias, "path", namePath,
				"outcome", outcome, "duration_ms", time.Since(start).Milliseconds())
		}()
		ctx, cancel := context.WithTimeout(ctx, time.Duration(s.config.TimeoutSeconds)*time.Second)
		defer cancel()
		if request.offset < 0 || request.offset > 1_000_000 {
			return toolError("offset out of range", nil), nil, nil
		}

		select {
		case s.slots <- struct{}{}:
			defer func() { <-s.slots }()
		case <-ctx.Done():
			outcome = "cancelled"
			return toolError("request cancelled or timed out", nil), nil, nil

		default:
			outcome = "busy"
			return toolError("server busy", nil), nil, nil
		}

		out, err := run(ctx, in)
		if ctx.Err() != nil {
			outcome = "cancelled"
			return toolError("request cancelled or timed out", nil), nil, nil
		}

		if err != nil {
			outcome = "error"
			return toolError("request failed", err), nil, nil
		}

		raw, err := json.Marshal(out)
		if err != nil {
			outcome = "error"
			return toolError("response encoding failed", nil), nil, nil
		}

		reply := &mcp.CallToolResult{
			StructuredContent: json.RawMessage(raw),
			Content:           []mcp.Content{&mcp.TextContent{Text: string(raw)}},
		}
		wire, err := json.Marshal(reply)
		if err != nil || len(wire)+128 > s.config.MaxResponseBytes {
			outcome = "truncated"
			return toolError("response metadata exceeds the byte budget", nil), nil, nil
		}

		outcome = "ok"
		if out.Truncated {
			outcome = "truncated"
		}

		return reply, nil, nil
	})
}

func (s *service) auditFields(request requestMeta) (string, string) {
	alias := request.alias
	p := s.projects[alias]
	if p == nil && alias != "" {
		alias = "[unknown]"
	}

	name := request.path
	if name != "" && (p == nil || !p.allowed(name)) {
		name = "[redacted]"
	}

	return alias, name
}

func toolError(message string, err error) *mcp.CallToolResult {
	// Never return internal filesystem, Git, executable, or decoder errors.
	if safe, ok := errors.AsType[requestError](err); ok {
		message = string(safe)
	}

	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: message}}}
}

type requestError string

func (e requestError) Error() string { return string(e) }

func (s *service) httpHandler(address string) http.Handler {
	server := s.server()
	mcpHTTP := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	gate := make(chan struct{}, s.config.MaxConcurrent*2)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}

		if !validHTTPHost(r.Host, address) || len(r.Header.Values("Origin")) != 0 {
			http.Error(w, "forbidden host or origin", http.StatusForbidden)
			return
		}

		select {
		case gate <- struct{}{}:
			defer func() { <-gate }()
		default:
			http.Error(w, "server busy", http.StatusServiceUnavailable)
			return
		}

		if r.Method == http.MethodPost {
			body := http.MaxBytesReader(w, r.Body, 64<<10)
			payload, err := io.ReadAll(body)
			_ = body.Close()
			if err != nil {
				http.Error(w, "request body exceeds limit or cannot be read", http.StatusRequestEntityTooLarge)
				return
			}

			r.Body = io.NopCloser(bytes.NewReader(payload))
		}

		mcpHTTP.ServeHTTP(w, r)
	})
}

func validHTTPHost(host, address string) bool {
	name, port, err := net.SplitHostPort(host)
	_, wantPort, addrErr := net.SplitHostPort(address)
	if err != nil || addrErr != nil || port != wantPort {
		return false
	}

	ip := net.ParseIP(name)
	return strings.EqualFold(name, "localhost") || (ip != nil && ip.IsLoopback())
}
