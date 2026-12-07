package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	fixtureHTTPToken = "synthetic.bearer-value_1928"
	listProjectsRPC  = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_projects","arguments":{}}}`
)

func startAuthHTTP(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	t.Setenv(tokenEnv, fixtureHTTPToken)
	name, c, _ := fixture(t)
	s := startTestService(t, c, name)
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	mux.Handle("/mcp", s.httpHandler(address.Host))
	return server, auditFilename(c, name)
}

func postMCP(t *testing.T, endpoint string, body io.Reader, headers ...string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint+"/mcp", body)
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for _, value := range headers {
		req.Header.Add("Authorization", value)
	}

	return req
}

func TestHTTPBearerAuthentication(t *testing.T) {
	server, audit := startAuthHTTP(t)
	for _, tc := range []struct {
		name    string
		headers []string
		status  int
	}{
		{"missing", nil, http.StatusUnauthorized},
		{"wrong", []string{"Bearer synthetic-invalid"}, http.StatusUnauthorized},
		{"wrong scheme", []string{"Basic " + fixtureHTTPToken}, http.StatusUnauthorized},
		{"duplicate", []string{"Bearer " + fixtureHTTPToken, "Bearer " + fixtureHTTPToken}, http.StatusUnauthorized},
		{"combined", []string{"Bearer " + fixtureHTTPToken + ", Bearer " + fixtureHTTPToken}, http.StatusUnauthorized},
		{"valid", []string{"Bearer " + fixtureHTTPToken}, http.StatusOK},
		{"mixed case scheme", []string{"bEaReR " + fixtureHTTPToken}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := postMCP(t, server.URL, strings.NewReader(listProjectsRPC), tc.headers...)
			response, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			data, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}

			if response.StatusCode != tc.status {
				t.Fatalf("HTTP %d, expected %d", response.StatusCode, tc.status)
			}

			if response.StatusCode == http.StatusUnauthorized {
				if response.Header.Get("WWW-Authenticate") != "Bearer" || string(data) != "unauthorized\n" {
					t.Fatal("wrong authentication challenge or error response")
				}
			} else if !bytes.Contains(data, []byte(`"project":"alpha"`)) {
				t.Fatal("missing authenticated MCP result")
			}

			expect(t, string(data), nil, []string{fixtureHTTPToken, "synthetic-invalid"})
		})
	}

	data, err := os.ReadFile(audit)
	if err != nil {
		t.Fatal(err)
	}

	expect(t, string(data), []string{`"tool":"list_projects"`}, []string{fixtureHTTPToken, "synthetic-invalid", "Authorization"})
	if strings.Count(string(data), "\n") != 2 {
		t.Fatal("unauthorised traffic reached the tool audit")
	}
}

func TestAuthenticatedHTTPBoundaries(t *testing.T) {
	server, _ := startAuthHTTP(t)
	bearer := "Bearer " + fixtureHTTPToken
	for _, tc := range []struct {
		name, host, origin string
		body               io.Reader
		status             int
	}{
		{name: "external host", host: "example.invalid:8765", status: http.StatusForbidden},
		{name: "wrong loopback port", host: "127.0.0.1:0", status: http.StatusForbidden},
		{name: "browser origin", origin: "http://127.0.0.1:8765", status: http.StatusForbidden},
		{name: "oversized known length", body: strings.NewReader(strings.Repeat("x", (64<<10)+1)), status: http.StatusRequestEntityTooLarge},
		{name: "oversized chunked", body: io.NopCloser(strings.NewReader(strings.Repeat("x", (64<<10)+1))), status: http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if body == nil {
				body = strings.NewReader(listProjectsRPC)
			}

			req := postMCP(t, server.URL, body, bearer)
			if tc.host != "" {
				req.Host = tc.host
			}

			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}

			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}

			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("HTTP %d, expected %d", resp.StatusCode, tc.status)
			}
		})
	}

	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+"/mcp", nil)
		if err != nil {
			t.Fatal(err)
		}

		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthorised %s: HTTP %d", method, resp.StatusCode)
		}
	}
}

func TestConcurrentHTTPAuthentication(t *testing.T) {
	server, _ := startAuthHTTP(t)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	start := make(chan struct{})
	var calls sync.WaitGroup
	for i := range 32 {
		calls.Go(func() {
			<-start
			token, want := fixtureHTTPToken, http.StatusOK
			if i%8 != 0 {
				token, want = "synthetic-invalid", http.StatusUnauthorized
			}

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/mcp", strings.NewReader(listProjectsRPC))
			if err != nil {
				t.Error(err)
				return
			}

			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := client.Do(req)
			if err != nil {
				t.Error(err)
				return
			}

			data, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil || resp.StatusCode != want {
				t.Errorf("connection %d: HTTP %d, expected %d, read error %v", i, resp.StatusCode, want, err)
			} else if want == http.StatusOK && !bytes.Contains(data, []byte(`"project":"alpha"`)) {
				t.Errorf("connection %d: authenticated MCP result missing", i)
			}
		})
	}

	close(start)
	calls.Wait()
}

func TestPrivateHTTPTokenFile(t *testing.T) {
	name, c, root := fixture(t)
	path := filepath.Join(filepath.Dir(name), "transport-token")
	writeFixture(t, filepath.Dir(name), filepath.Base(path), fixtureHTTPToken+"\r\n")
	t.Setenv(tokenFileEnv, path)
	s := startTestService(t, c, name)
	if !s.httpAuth.permits(http.Header{"Authorization": {"Bearer " + fixtureHTTPToken}}) {
		t.Fatal("file-based credential did not authenticate")
	}

	inside := filepath.Join(root, filepath.Base(path))
	if err := os.Rename(path, inside); err != nil {
		t.Fatal(err)
	}

	t.Setenv(tokenFileEnv, inside)
	if _, err := newService(c, name); err == nil || !strings.Contains(err.Error(), "outside all authorised project roots") {
		t.Fatalf("registered secret file accepted: %v", err)
	}

	if err := os.Chmod(inside, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := loadHTTPAuth("http"); err == nil || !strings.Contains(err.Error(), "private") {
		t.Fatalf("insecure credential file accepted: %v", err)
	}

	t.Setenv(tokenEnv, fixtureHTTPToken)
	if _, err := loadHTTPAuth("http"); err == nil {
		t.Fatal("conflicting secret sources accepted")
	}

	if a, err := loadHTTPAuth("stdio"); err != nil || a.enabled {
		t.Fatalf("HTTP settings affected stdio: %v", err)
	}
}

func TestHTTPTokenErrorsAreRedacted(t *testing.T) {
	t.Setenv(tokenEnv, "secret with whitespace")
	if _, err := loadHTTPAuth("http"); err == nil || strings.Contains(fmt.Sprint(err), "secret with whitespace") {
		t.Fatal("invalid credential did not yield a redacted startup error")
	}
}
