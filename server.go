package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const version = "0.1.0"

var errPageFull = errors.New("page full")

func globLiteral(name string) string {
	return strings.NewReplacer("\\", "\\\\", "*", "\\*", "?", "\\?", "[", "\\[", "]", "\\]",
		"{", "\\{", "}", "\\}").Replace(name)
}

func (s *snapshot) project(alias string) (*project, error) {
	p := s.projects[alias]
	if p == nil {
		return nil, requestError("unknown project alias")
	}

	return p, nil
}

func (s *snapshot) selectProjects(alias string) ([]*project, error) {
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
	Incomplete bool              `json:"incomplete,omitempty"`
	NextCursor string            `json:"next_cursor,omitempty"`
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
	lastEntry string
}

func (s *snapshot) page(offset, limit int, metadata any) *page {
	if limit <= 0 || limit > s.config.MaxSearchResults {
		limit = s.config.MaxSearchResults
	}

	metaCost := 0
	if metadata != nil {
		meta, _ := json.Marshal(metadata)
		metaCost = dualWireCost(meta) + 26
	}

	return &page{
		result: result{Items: []json.RawMessage{}, Metadata: metadata},
		skip:   offset, limit: limit, remaining: s.config.MaxResponseBytes - 300 - metaCost,
	}
}

func (p *page) add(value any) bool {
	if p.seen < p.skip {
		p.seen++
		return true
	}

	raw, err := json.Marshal(value)
	if err != nil || len(p.Items) >= p.limit || dualWireCost(raw) > p.remaining {
		return p.omit()
	}

	return p.addRaw(raw)
}

func (p *page) addEntry(item entry) bool {
	before := len(p.Items)
	ok := p.add(item)
	if ok && len(p.Items) > before {
		p.lastEntry = item.Project + "/" + item.Path
	}

	return ok
}

func (p *page) unavailableEntry() {
	p.markIncomplete("Some directory entries could not be inspected.")
}

func (p *page) addRaw(raw []byte) bool {
	p.remaining -= dualWireCost(raw) + 2
	p.Items = append(p.Items, raw)
	p.seen++
	return true
}

func (p *page) omit() bool {
	if len(p.Items) == 0 {
		p.addRaw(json.RawMessage(`{"omitted":"item exceeds byte budget"}`))
		p.markIncomplete("An item exceeds the response byte budget.")
	}

	return p.full()
}

func (p *page) full() bool {
	p.Truncated = true
	p.NextOffset = new(p.seen)
	return false
}

func (p *page) markIncomplete(notice string) {
	if !p.Incomplete {
		p.Incomplete = true
		p.remaining -= 38
	}

	if p.Notice == "" && notice != "" {
		p.Notice = notice
		raw, _ := json.Marshal(notice)
		p.remaining -= dualWireCost(raw) + 22
	}
}

func dualWireCost(raw []byte) int {
	// StructuredContent holds raw JSON and Content holds the same JSON quoted
	// as MCP text. Quoting escapes quotes and backslashes.
	size := 2 * len(raw)
	for _, b := range raw {
		if b == '"' || b == '\\' {
			size++
		}
	}

	return size
}

func (p *page) finish(err error) (result, error) {
	switch {
	case err == nil, errors.Is(err, errPageFull):
	case errors.Is(err, errScan):
		p.Truncated = true
		p.markIncomplete("Directory exceeds the scan limit.")
		for p.remaining < 0 && len(p.Items) > 0 {
			last := p.Items[len(p.Items)-1]
			p.Items = p.Items[:len(p.Items)-1]
			p.remaining += dualWireCost(last) + 2
			p.seen--
			p.Truncated = true
			p.NextOffset = new(p.seen)
			p.lastEntry = ""
		}

		if len(p.Items) == 0 {
			p.NextOffset = nil
		}

	default:
		return result{}, err
	}

	if p.NextOffset != nil && p.lastEntry != "" {
		raw, _ := json.Marshal(p.lastEntry)
		if dualWireCost(raw)+40 <= p.remaining {
			p.NextCursor = p.lastEntry
		}
	}

	return p.result, nil
}

type requestMeta struct {
	alias  string
	path   string
	offset int
	task   string
}

func register[In any](s *service, server *mcp.Server, name, description string,
	meta func(In) requestMeta, run func(*snapshot, context.Context, In) (result, error),
) {
	registerWithAnnotations(s, server, name, description,
		&mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: new(false)},
		meta, run)
}

func registerWithAnnotations[In any](s *service, server *mcp.Server, name, description string,
	annotations *mcp.ToolAnnotations,
	meta func(In) requestMeta, run func(*snapshot, context.Context, In) (result, error),
) {
	mcp.AddTool(server, &mcp.Tool{
		Name: name, Description: description,
		Annotations: annotations,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (reply *mcp.CallToolResult, _ any, _ error) {
		start := time.Now()
		request := meta(in)
		call, ok := s.begin(ctx, request.alias)
		if !ok {
			if err := s.record(name, request, "busy", start); err != nil {
				return toolError("audit logging failed", nil), nil, nil
			}

			return toolError("server busy", nil), nil, nil
		}

		outcome := "rejected"
		defer func() {
			if failure := s.finish(call, name, request, outcome, start); failure != "" {
				reply = toolError(failure, nil)
			}
		}()
		if request.offset < 0 || request.offset > 1_000_000 {
			return toolError("offset out of range", nil), nil, nil
		}

		out, err := run(call.snapshot, call.ctx, in)
		if err != nil {
			outcome = "error"
			return toolError("request failed", err), nil, nil
		}

		raw, err := json.Marshal(out)
		if err != nil {
			outcome = "error"
			return toolError("response encoding failed", nil), nil, nil
		}

		reply = &mcp.CallToolResult{
			StructuredContent: json.RawMessage(raw),
			Content:           []mcp.Content{&mcp.TextContent{Text: string(raw)}},
		}
		wire, err := json.Marshal(reply)
		if err != nil || len(wire)+128 > call.snapshot.config.MaxResponseBytes {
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

func (s *snapshot) auditFields(request requestMeta) (string, string, string) {
	alias := request.alias
	p := s.projects[alias]
	if p == nil && alias != "" {
		alias = "[unknown]"
	}

	name := request.path
	if name != "" && (p == nil || !p.allowed(name)) {
		name = "[redacted]"
	}

	task := request.task
	if task != "" {
		if p == nil {
			task = "[unknown]"
		} else if _, ok := p.tasks[task]; !ok {
			task = "[unknown]"
		}
	}

	return alias, name, task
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
	gate := make(chan struct{}, 64)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		var rpcMethod, reason string
		defer func() {
			s.logHTTPRequest(r.Method, r.URL.Path, rec.status, rpcMethod, reason, time.Since(start))
		}()

		if r.URL.Path != "/mcp" {
			reason = "not found"
			http.NotFound(rec, r)
			return
		}

		if !validHTTPHost(r.Host, address) || len(r.Header.Values("Origin")) != 0 {
			reason = "forbidden"
			http.Error(rec, "forbidden host or origin", http.StatusForbidden)
			return
		}

		if !s.httpAuth.permits(r.Header) {
			reason = "unauthorized"
			rec.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(rec, "unauthorized", http.StatusUnauthorized)
			return
		}

		r.Header.Del("Authorization")

		select {
		case gate <- struct{}{}:
			defer func() { <-gate }()
		default:
			reason = "busy"
			http.Error(rec, "server busy", http.StatusServiceUnavailable)
			return
		}

		if r.Method == http.MethodPost {
			body := http.MaxBytesReader(rec, r.Body, 64<<10)
			payload, err := io.ReadAll(body)
			_ = body.Close()
			if err != nil {
				reason = "body too large"
				http.Error(rec, "request body exceeds limit or cannot be read", http.StatusRequestEntityTooLarge)
				return
			}

			rpcMethod = extractRPCMethod(payload)
			r.Body = io.NopCloser(bytes.NewReader(payload))
		}

		r.Trailer.Del("Authorization")
		mcpHTTP.ServeHTTP(rec, r)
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
