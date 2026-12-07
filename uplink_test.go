package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sys/unix"
)

func fixture(t *testing.T) (string, config, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	c := defaults()
	root := filepath.Join(dir, "repo")
	c.Projects["alpha"] = projectConfig{Root: root, Exclude: []string{"hidden/**"}}
	c.Projects["beta"] = projectConfig{Root: filepath.Join(dir, "second")}
	writeFixture(t, root, "src/allocator.go", "first\nneedle two\nthird\n")
	writeFixture(t, c.Projects["beta"].Root, "allocator.go", "needle beta\n")
	writeFixture(t, root, "README.md", "# Alpha\n")
	writeFixture(t, root, ".gitignore", "ignored/\n*.tmp\n!keep.tmp\n")
	writeFixture(t, root, "ignored/allocator.go", "needle ignored\n")
	writeFixture(t, root, "keep.tmp", "needle kept\n")
	writeFixture(t, root, ".ENV", "needle TOPSECRET\n")
	writeFixture(t, root, "hidden/note.txt", "needle TOPSECRET\n")
	writeFixture(t, root, "private.pem", "needle TOPSECRET\n")
	writeFixture(t, dir, "outside.txt", "needle OUTSIDE\n")
	return filepath.Join(dir, "config.toml"), c, root
}

func writeFixture(t *testing.T, root, name, data string) {
	t.Helper()
	file := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func startTestService(t *testing.T, c config, name string) *service {
	t.Helper()
	s, err := newService(c, name)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(s.close)
	return s
}

func connect(t *testing.T, transport mcp.Transport) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = session.Close() })
	return session
}

func call(t *testing.T, client *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	reply, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}

	if reply.IsError {
		return reply.Content[0].(*mcp.TextContent).Text, true
	}

	raw, err := json.Marshal(reply.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}

	return string(raw), false
}

func expect(t *testing.T, value string, present, absent []string) {
	t.Helper()
	for _, want := range present {
		if !strings.Contains(value, want) {
			t.Errorf("missing %q in %s", want, value)
		}
	}

	for _, unwanted := range absent {
		if strings.Contains(value, unwanted) {
			t.Errorf("unexpected %q in %s", unwanted, value)
		}
	}
}

func TestHTTPTools(t *testing.T) {
	name, c, root := fixture(t)
	s := startTestService(t, c, name)
	mux := http.NewServeMux()
	httpServer := httptest.NewServer(mux)
	t.Cleanup(httpServer.Close)
	address, err := url.Parse(httpServer.URL)
	if err != nil {
		t.Fatal(err)
	}

	mux.Handle("/mcp", s.httpHandler(address.Host))
	client := connect(t, &mcp.StreamableClientTransport{Endpoint: httpServer.URL + "/mcp"})
	list, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}

	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("missing read-only hint for %s", tool.Name)
		}
	}

	slices.Sort(names)
	if want := []string{
		"find_files", "get_project_context", "git_diff", "git_log", "git_status",
		"list_directory", "list_projects", "read_file", "search",
	}; !slices.Equal(names, want) {
		t.Fatal(names)
	}

	for _, test := range []struct {
		tool            string
		args            map[string]any
		present, absent []string
	}{
		{"list_projects", nil, []string{"alpha", "beta"}, []string{root}},
		{"list_directory", map[string]any{"project": "alpha", "depth": 2}, []string{"src/allocator.go", "keep.tmp"}, []string{"ignored", "hidden", ".ENV", "private.pem"}},
		{"find_files", map[string]any{"pattern": "allocator.go"}, []string{"alpha", "beta", "src/allocator.go"}, []string{"ignored"}},
		{"find_files", map[string]any{"pattern": "**/*.go", "limit": 1}, []string{"next_offset", "alpha"}, []string{"beta"}},
		{"find_files", map[string]any{"pattern": "**/*.go", "limit": 1, "offset": 1}, []string{"beta"}, []string{"alpha"}},
		{"read_file", map[string]any{"project": "alpha", "path": "src/allocator.go", "start_line": 2, "end_line": 2}, []string{`"number":2`, "needle two", "total_lines"}, []string{"first", "third"}},
		{"search", map[string]any{"query": "needle"}, []string{"needle two", "needle beta", "needle kept"}, []string{"TOPSECRET", "ignored", "OUTSIDE"}},
		{"search", map[string]any{"query": "^needle b", "regex": true, "glob": "*.go"}, []string{"needle beta"}, []string{"needle two"}},
		{"get_project_context", map[string]any{"project": "alpha"}, []string{"# Alpha", "src/allocator.go"}, []string{"TOPSECRET", ".ENV", "private.pem"}},
	} {
		t.Run(test.tool, func(t *testing.T) {
			got, failed := call(t, client, test.tool, test.args)
			if failed {
				t.Fatal(got)
			}

			expect(t, got, test.present, test.absent)
		})
	}

	for _, change := range []string{"host", "origin", "large"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/mcp", strings.NewReader(strings.Repeat("x", 65<<10)))
		if err != nil {
			t.Fatal(err)
		}

		want := http.StatusForbidden
		switch change {
		case "host":
			req.Host = "rebind.example:" + address.Port()
		case "origin":
			req.Header.Set("Origin", "https://evil.example")
		case "large":
			want = http.StatusRequestEntityTooLarge
		}

		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		_ = r.Body.Close()
		if r.StatusCode != want {
			t.Fatalf("%s: HTTP %d", change, r.StatusCode)
		}
	}

	audit, err := os.ReadFile(auditFilename(c, name))
	if err != nil {
		t.Fatal(err)
	}

	expect(t, string(audit), []string{
		`"tool":"read_file"`, `"project":"alpha"`, "src/allocator.go",
		`"outcome":"ok"`, "duration_ms",
	}, []string{"needle two", "TOPSECRET", root})
}

func TestPathBoundaries(t *testing.T) {
	name, c, root := fixture(t)
	dir := filepath.Dir(root)
	for link, target := range map[string]string{
		"escape": filepath.Join(dir, "outside.txt"), "hop": dir, "alias": ".ENV",
		"inside": "src", "link.go": "src/allocator.go",
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Link(filepath.Join(dir, "outside.txt"), filepath.Join(root, "hard.txt")); err != nil {
		t.Fatal(err)
	}

	if err := unix.Mkfifo(filepath.Join(root, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := startTestService(t, c, name)
	client := memoryClient(t, s)
	for _, path := range []string{
		"../outside.txt", filepath.Join(dir, "outside.txt"), "src/../.ENV",
		"hop/outside.txt", "escape", "alias", "link.go", "inside/allocator.go", "hard.txt",
		"pipe", ".ENV", ".env", "hidden/note.txt", "private.pem", ".git/HEAD",
	} {
		if got, failed := call(t, client, "read_file", map[string]any{"project": "alpha", "path": path}); !failed {
			t.Fatalf("read allowed for %q: %s", path, got)
		}
	}

	got, _ := call(t, client, "list_directory", map[string]any{"project": "alpha", "depth": 2})
	expect(t, got, []string{"allocator.go"}, []string{"escape", "hop", "alias", "inside", "link.go", "hard.txt", "pipe"})
	audit, err := os.ReadFile(auditFilename(c, name))
	if err != nil {
		t.Fatal(err)
	}

	expect(t, string(audit), []string{"[redacted]", `"outcome":"error"`}, []string{dir, "TOPSECRET"})
}

func memoryClient(t *testing.T, s *service) *mcp.ClientSession {
	t.Helper()
	left, right := mcp.NewInMemoryTransports()
	conn, err := s.server().Connect(t.Context(), left, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })
	return connect(t, right)
}

func gitCommand(t *testing.T, root string, args ...string) string {
	t.Helper()
	binary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("Git unavailable for fixture setup")
	}

	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Dir = root
	cmd.Env = []string{
		"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid",
		"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid",
	}
	data, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, data)
	}

	return strings.TrimSpace(string(data))
}

func TestGitInspection(t *testing.T) {
	name, c, root := fixture(t)
	gitCommand(t, root, "init", "-b", "main")
	gitCommand(t, root, "add", "-A")
	gitCommand(t, root, "commit", "-m", "visible initial")
	first := gitCommand(t, root, "rev-parse", "HEAD")
	writeFixture(t, root, ".ENV", "TOPSECRET only hidden commit\n")
	gitCommand(t, root, "add", "--", ".ENV")
	gitCommand(t, root, "commit", "-m", "TOPSECRET message")
	hidden := gitCommand(t, root, "rev-parse", "HEAD")
	gitCommand(t, root, "gc")
	writeFixture(t, root, "src/allocator.go", "first\nstaged line\n")
	writeFixture(t, root, "hidden/note.txt", "TOPSECRET staged\n")
	gitCommand(t, root, "add", "--", "src/allocator.go", "hidden/note.txt")
	writeFixture(t, root, "src/allocator.go", "first\nworking line\n")
	writeFixture(t, root, "hidden/note.txt", "TOPSECRET working\n")
	writeFixture(t, root, "notes.txt", "new\n")
	writeFixture(t, root, ".gitattributes", "*.go diff=attack\n")
	marker := filepath.Join(filepath.Dir(root), "ran")
	gitCommand(t, root, "config", "diff.attack.command", "touch "+marker)
	gitCommand(t, root, "config", "diff.attack.textconv", "touch "+marker)
	gitCommand(t, root, "config", "core.fsmonitor", "touch "+marker)
	s := startTestService(t, c, name)
	if _, err := s.current.gitStatus(t.Context(), pathArgs{projectArgs: projectArgs{Project: "alpha"}}); err != nil {
		t.Fatalf("git status before MCP: %+v", err)
	}

	client := memoryClient(t, s)
	project := map[string]any{"project": "alpha"}
	for _, test := range []struct {
		tool            string
		args            map[string]any
		present, absent []string
	}{
		{"git_status", project, []string{"main", "allocator.go", "notes.txt", `"staged":"modified"`, `"unstaged":"modified"`}, []string{"hidden/note.txt", ".ENV", "ignored/", "TOPSECRET"}},
		{"git_diff", project, []string{"working line", "staged line", "allocator.go"}, []string{"TOPSECRET", "hidden/note.txt", ".ENV"}},
		{"git_diff", map[string]any{"project": "alpha", "staged": true, "base": first}, []string{"staged line", "needle two"}, []string{"working line", "TOPSECRET", "hidden/note.txt", ".ENV"}},
		{"git_log", project, []string{first, "committed_at"}, []string{hidden, "TOPSECRET"}},
		{"git_log", map[string]any{"project": "alpha", "path": "src/allocator.go"}, []string{first}, []string{hidden}},
		{"get_project_context", project, []string{"working_tree", "main", "allocator.go"}, []string{"TOPSECRET", ".ENV", "hidden/note.txt"}},
	} {
		got, failed := call(t, client, test.tool, test.args)
		if failed {
			t.Fatalf("%s: %s", test.tool, got)
		}

		expect(t, got, test.present, test.absent)
	}

	for _, args := range []map[string]any{
		{"project": "alpha", "base": "--output=" + marker, "staged": true},
		{"project": "alpha", "base": "HEAD^{tree}", "staged": true},
		{"project": "alpha", "path": ":(glob)**"},
		{"project": "alpha", "path": "../outside.txt"},
	} {
		if got, failed := call(t, client, "git_diff", args); !failed {
			t.Errorf("invalid arguments accepted: %s", got)
		}
	}

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("external Git extension ran or marker could not be checked: %v", err)
	}
}

func TestLimitsCancellationAndConcurrency(t *testing.T) {
	name, c, root := fixture(t)
	c.MaxResponseBytes = 1024
	c.MaxFileBytes = 4096
	c.MaxConcurrent = 2
	writeFixture(t, root, "long.txt", strings.Repeat("😀", 700)+"\nsecond\n")
	writeFixture(t, root, "oversize.txt", strings.Repeat("x", 5000))
	s := startTestService(t, c, name)
	client := memoryClient(t, s)
	got, failed := call(t, client, "read_file", map[string]any{"project": "alpha", "path": "long.txt"})
	if failed || len(got) >= c.MaxResponseBytes {
		t.Fatal(got)
	}

	expect(t, got, []string{`"truncated":true`, `"clipped":true`}, nil)
	if got, failed := call(t, client, "read_file", map[string]any{"project": "alpha", "path": "oversize.txt"}); !failed {
		t.Fatal(got)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.current.search(ctx, searchArgs{Query: "needle"}); err == nil {
		t.Fatal("cancelled search succeeded")
	}

	calls := make([]*activeCall, c.MaxConcurrent)
	for i := range calls {
		calls[i], _ = s.begin(t.Context(), "")
	}

	got, failed = call(t, client, "list_projects", nil)
	if !failed || got != "server busy" {
		t.Fatal(got)
	}

	for _, active := range calls {
		s.finish(active, "test", requestMeta{}, "ok", time.Now())
	}

	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			reply, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "find_files", Arguments: map[string]any{"pattern": "*.go"}})
			if err != nil {
				t.Error(err)
			} else if reply.IsError && reply.Content[0].(*mcp.TextContent).Text != "server busy" {
				t.Errorf("unexpected concurrent tool error: %v", reply.Content)
			}
		})
	}

	wg.Wait()
}

func TestCLIAndStdio(t *testing.T) {
	name, _, root := fixture(t)
	var output bytes.Buffer
	for _, args := range [][]string{{"init"}, {"project", "add", "repo", root, "Fixture project"}, {"project", "list"}, {"doctor"}} {
		if err := run(t.Context(), append([]string{"--config", name}, args...), &output, &output); err != nil {
			t.Fatal(err)
		}
	}

	expect(t, output.String(), []string{"Fixture project", "1 authorised"}, nil)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestStdioProcess$")
	cmd.Env = append(os.Environ(), "UPLINK_TEST_STDIO_CONFIG="+name)
	client := connect(t, &mcp.CommandTransport{Command: cmd})
	got, failed := call(t, client, "find_files", map[string]any{"pattern": "allocator.go"})
	if failed {
		t.Fatal(got)
	}

	expect(t, got, []string{"src/allocator.go"}, nil)
	if err := run(t.Context(), []string{"--config", name, "project", "remove", "repo"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}

	c, err := loadConfig(name)
	if err != nil || len(c.Projects) != 0 {
		t.Fatalf("project removal failed: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		got, failed := call(t, client, "read_file", map[string]any{"project": "repo", "path": "README.md"})
		if failed && got == "unknown project alias" {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("live stdio process did not revoke project: %s", got)
		}

		time.Sleep(25 * time.Millisecond)
	}
}

func TestStdioProcess(t *testing.T) {
	if name := os.Getenv("UPLINK_TEST_STDIO_CONFIG"); name != "" {
		if err := serveCommand(t.Context(), name, []string{"--transport", "stdio"}, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		os.Exit(0)
	}
}

func TestBoundaryDuringSymlinkReplacement(t *testing.T) {
	name, c, root := fixture(t)
	outside := filepath.Join(filepath.Dir(root), "external")
	writeFixture(t, outside, "sample.txt", "OUTSIDE")
	writeFixture(t, root, "switch/sample.txt", "inside")
	s := startTestService(t, c, name)
	var wg sync.WaitGroup
	done := make(chan struct{})
	wg.Go(func() {
		defer close(done)
		dir := filepath.Join(root, "switch")
		held := filepath.Join(root, "held")
		for range 100 {
			for _, step := range []func() error{
				func() error { return os.Rename(dir, held) },
				func() error { return os.Symlink(outside, dir) },
				func() error { return os.Remove(dir) },
				func() error { return os.Rename(held, dir) },
			} {
				if err := step(); err != nil {
					t.Error(err)
					return
				}
			}
		}
	})
	for {
		data, _, err := readText(t.Context(), s.current.projects["alpha"].root, "switch/sample.txt", 64)
		if err == nil && string(data) != "inside" {
			t.Errorf("read outside root: %q", data)
		}

		select {
		case <-done:
			wg.Wait()
			return

		default:
		}
	}
}

func TestRipgrepInputIsData(t *testing.T) {
	rg, err := exec.LookPath("rg")
	if err != nil {
		t.Skip("ripgrep unavailable")
	}

	data := bytes.Repeat([]byte("synthetic line\n"), 4000)
	if rgCandidate(t.Context(), rg, "--version", data) {
		t.Fatal("argument-like query should not match")
	}

	if !rgCandidate(t.Context(), rg, "--version", append(data, []byte("--version\n")...)) {
		t.Fatal("literal query should match")
	}

	if rgCandidate(t.Context(), rg, ".*", data) {
		t.Fatal("literal query interpreted as regular expression")
	}
}

func TestGitMetadataBoundary(t *testing.T) {
	name, c, root := fixture(t)
	external := filepath.Join(filepath.Dir(root), "external")
	writeFixture(t, external, "external.txt", "OUTSIDE")
	gitCommand(t, external, "init", "-b", "main")
	gitCommand(t, external, "add", "-A")
	gitCommand(t, external, "commit", "-m", "external")
	if err := os.Symlink(filepath.Join(external, ".git"), filepath.Join(root, ".git")); err != nil {
		t.Fatal(err)
	}

	s := startTestService(t, c, name)
	client := memoryClient(t, s)
	for _, tool := range []string{"git_status", "git_diff", "git_log"} {
		if got, failed := call(t, client, tool, map[string]any{"project": "alpha"}); !failed {
			t.Errorf("%s used external metadata: %s", tool, got)
		}
	}
}

func TestConfigRejectsExternalBinding(t *testing.T) {
	c := defaults()
	for _, address := range []string{"0.0.0.0:8765", "[::]:8765", "192.0.2.1:8765", "example.test:8765", "127.0.0.1:0"} {
		c.Listen = address
		if err := c.validate(); err == nil {
			t.Errorf("accepted %s", address)
		}
	}
}
