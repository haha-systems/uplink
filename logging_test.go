package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/colorprofile"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

type bearerRoundTripper struct {
	token string
	base  http.RoundTripper
}

func (rt bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.Header.Set("Authorization", "Bearer "+rt.token)

	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}

	return base.RoundTrip(cloned)
}

func TestHTTPAndToolRequestLogging(t *testing.T) {
	t.Setenv(tokenEnv, fixtureHTTPToken)
	name, c, _ := fixture(t)
	s := startTestService(t, c, name)

	var logBuf syncBuffer
	s.logger = newRequestLogger(&logBuf)

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	mux.Handle("/", s.httpHandler(address.Host))

	// 1. 404 on unknown path
	resp, err := server.Client().Get(server.URL + "/nope")
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	expect(t, logBuf.String(), []string{"WARN", "http", "path=/nope", "status=404", `reason="not found"`}, nil)
	logBuf.Reset()

	// 2. 401 on missing and invalid Authorization header (no token leakage)
	for _, headers := range [][]string{nil, {"Bearer synthetic-invalid"}} {
		req := postMCP(t, server.URL, strings.NewReader(listProjectsRPC), headers...)
		r, doErr := server.Client().Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}

		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}

	expect(t, logBuf.String(),
		[]string{"WARN", "http", "status=401", "reason=unauthorized"},
		[]string{fixtureHTTPToken, "synthetic-invalid"},
	)
	logBuf.Reset()

	// 3. 403 on forbidden host and origin
	for _, tc := range []struct {
		host, origin string
	}{
		{host: "example.invalid:" + address.Port()},
		{origin: "https://evil.example"},
	} {
		req := postMCP(t, server.URL, strings.NewReader(listProjectsRPC), "Bearer "+fixtureHTTPToken)
		if tc.host != "" {
			req.Host = tc.host
		}

		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}

		r, doErr := server.Client().Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}

		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}

	expect(t, logBuf.String(), []string{"WARN", "http", "status=403", "reason=forbidden"}, []string{fixtureHTTPToken})
	logBuf.Reset()

	// 4. Valid MCP session: ListTools, read_file (allowed, .ENV redacted, unknown project)
	authClient := &http.Client{
		Transport: bearerRoundTripper{token: fixtureHTTPToken, base: server.Client().Transport},
	}
	client := connect(t, &mcp.StreamableClientTransport{
		Endpoint:   server.URL + "/mcp",
		HTTPClient: authClient,
	})

	if _, err := client.ListTools(t.Context(), nil); err != nil {
		t.Fatal(err)
	}

	expect(t, logBuf.String(), []string{"mcp", "rpc=tools/list", "outcome=ok"}, nil)
	logBuf.Reset()

	if got, failed := call(t, client, "read_file", map[string]any{"project": "alpha", "path": "src/allocator.go"}); failed {
		t.Fatal(got)
	}

	expect(t, logBuf.String(), []string{
		"tool", "tool=read_file", "project=alpha", "path=src/allocator.go", "outcome=ok",
		"http", "method=POST", "path=/mcp", "status=200", "rpc=tools/call",
	}, []string{fixtureHTTPToken})
	logBuf.Reset()

	if _, failed := call(t, client, "read_file", map[string]any{"project": "alpha", "path": ".ENV"}); !failed {
		t.Fatal("expected error reading .ENV")
	}

	expect(t, logBuf.String(),
		[]string{"WARN", "tool", "tool=read_file", "project=alpha", "path=[redacted]", "outcome=error"},
		[]string{".ENV", "TOPSECRET"},
	)
	logBuf.Reset()

	if _, failed := call(t, client, "read_file", map[string]any{"project": "secret-proj", "path": "README.md"}); !failed {
		t.Fatal("expected error for unknown project")
	}

	expect(t, logBuf.String(),
		[]string{"WARN", "tool", "tool=read_file", "project=[unknown]", "outcome=error"},
		[]string{"secret-proj"},
	)
	logBuf.Reset()

	// 5. Unknown tool via raw JSON-RPC POST /mcp
	unknownToolRPC := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"does_not_exist","arguments":{}}}`
	req := postMCP(t, server.URL, strings.NewReader(unknownToolRPC), "Bearer "+fixtureHTTPToken)
	r, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_, _ = io.Copy(io.Discard, r.Body)
	_ = r.Body.Close()

	expect(t, logBuf.String(), []string{"tool", "tool=does_not_exist", "outcome=invalid"}, nil)

	// 6. Audit disabled still logs HTTP and tool requests
	t.Run("audit disabled", func(t *testing.T) {
		noAuditName, noAuditCfg, _ := fixture(t)
		noAuditCfg.Audit = false
		noAuditSvc := startTestService(t, noAuditCfg, noAuditName)

		var noAuditBuf syncBuffer
		noAuditSvc.logger = newRequestLogger(&noAuditBuf)

		noAuditMux := http.NewServeMux()
		noAuditServer := httptest.NewServer(noAuditMux)
		t.Cleanup(noAuditServer.Close)

		addr, parseErr := url.Parse(noAuditServer.URL)
		if parseErr != nil {
			t.Fatal(parseErr)
		}

		noAuditMux.Handle("/", noAuditSvc.httpHandler(addr.Host))

		noAuditClient := connect(t, &mcp.StreamableClientTransport{
			Endpoint:   noAuditServer.URL + "/mcp",
			HTTPClient: authClient,
		})
		if got, failed := call(t, noAuditClient, "list_projects", nil); failed {
			t.Fatal(got)
		}

		expect(t, noAuditBuf.String(), []string{
			"tool", "tool=list_projects", "outcome=ok",
			"http", "method=POST", "path=/mcp", "status=200", "rpc=tools/call",
		}, nil)
	})
}

func TestCuteLogStylesRender(t *testing.T) {
	var buf bytes.Buffer
	logger := newRequestLogger(&buf)
	logger.SetColorProfile(colorprofile.TrueColor)

	logger.Info("hello", "tool", "read_file")
	logger.Warn("careful", "status", 401)
	logger.Error("oops", "outcome", "audit_error")

	out := buf.String()
	expect(t, out, []string{"\x1b[", "✿ INFO", "✦ WARN", "✕ ERR", "✦ uplink:"}, nil)
}

func TestServeHTTPLogsToStdout(t *testing.T) {
	name, c, _ := fixture(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := ln.Addr().String()
	_ = ln.Close()

	c.Listen = addr
	if err := writeConfig(name, c, true); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr syncBuffer
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"--config", name, "serve"}, &stdout, &stderr)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(stdout.String(), "ready ♡") {
		if time.Now().After(deadline) {
			t.Fatalf("server did not become ready; stdout=%q stderr=%q", stdout.String(), stderr.String())
		}

		time.Sleep(15 * time.Millisecond)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+"/mcp", strings.NewReader(listProjectsRPC))
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d, expected 200", resp.StatusCode)
	}

	cancel()
	select {
	case runErr := <-done:
		if runErr != nil {
			t.Fatalf("serve returned error: %v", runErr)
		}

	case <-time.After(5 * time.Second):
		t.Fatal("serve did not shut down")
	}

	expect(t, stdout.String(), []string{"ready ♡", "list_projects", "status=200", "bye ♡"}, nil)
}
