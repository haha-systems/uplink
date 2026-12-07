package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sys/unix"
)

func TestReloadRevokesMCPRequests(t *testing.T) {
	name, c, root := fixture(t)
	s := startTestService(t, c, name)
	oldRoot := s.current.projects["alpha"].root
	server := s.server()
	started := make(chan string, 2)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	register(s, server, "wait_for_reload", "Wait for a fixture signal",
		func(in projectArgs) requestMeta { return requestMeta{alias: in.Project} },
		func(v *snapshot, ctx context.Context, in projectArgs) (result, error) {
			started <- in.Project
			if in.Project == "alpha" {
				<-ctx.Done()
			} else {
				select {
				case <-ctx.Done():
					return result{}, ctx.Err()
				case <-release:
				}
			}

			// Simulate a handler that returns data even after cancellation.
			p := v.page(0, 1, nil)
			p.add(map[string]string{"message": "fixture data"})
			return p.result, nil
		})
	left, right := mcp.NewInMemoryTransports()
	link, err := server.Connect(t.Context(), left, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = link.Close() })
	client := connect(t, right)
	type reply struct {
		value *mcp.CallToolResult
		err   error
	}
	request := func(alias string) <-chan reply {
		out := make(chan reply, 1)
		go func() {
			r, err := client.CallTool(t.Context(), &mcp.CallToolParams{
				Name: "wait_for_reload", Arguments: map[string]any{"project": alias},
			})
			out <- reply{r, err}
		}()
		return out
	}
	revoked := request("alpha")
	unaffected := request("beta")
	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("request did not start")
		}
	}

	delete(c.Projects, "alpha")
	c.Projects["gamma"] = projectConfig{Root: root, Exclude: []string{"src/**"}}
	if err := writeConfig(name, c, true); err != nil {
		t.Fatal(err)
	}

	if err := s.reload(""); err != nil {
		t.Fatal(err)
	}

	select {
	case r := <-revoked:
		if r.err != nil || !r.value.IsError || r.value.StructuredContent != nil {
			t.Fatalf("revoked request returned data: %+v", r)
		}

	case <-time.After(5 * time.Second):
		t.Fatal("affected request was not cancelled")
	}

	if _, err := oldRoot.Stat(); err != nil {
		t.Fatal("snapshot descriptor closed while unaffected request remained active:", err)
	}

	if got, failed := call(t, client, "read_file", map[string]any{"project": "alpha", "path": "README.md"}); !failed {
		t.Fatal(got)
	}

	if got, failed := call(t, client, "list_projects", nil); failed {
		t.Fatal(got)
	} else {
		expect(t, got, []string{"gamma", "beta"}, []string{"alpha"})
	}

	if got, failed := call(t, client, "read_file", map[string]any{"project": "gamma", "path": "src/allocator.go"}); !failed {
		t.Fatal(got)
	}

	release <- struct{}{}
	select {
	case r := <-unaffected:
		if r.err != nil || r.value.IsError {
			t.Fatalf("unaffected request failed: %+v", r)
		}

	case <-time.After(5 * time.Second):
		t.Fatal("unaffected request did not finish")
	}

	if _, err := oldRoot.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("retired descriptor still open: %v", err)
	}
}

func TestConcurrentReloadAndDescriptorRetirement(t *testing.T) {
	name, c, root := fixture(t)
	c.Audit = false
	s := startTestService(t, c, name)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 80 {
				active, ok := s.begin(t.Context(), "alpha")
				if !ok {
					continue
				}

				p := active.snapshot.projects["alpha"]
				if p.allowed("README.md") {
					_, _, err := readText(active.ctx, p.root, "README.md", 4096)
					if err != nil && !errors.Is(err, context.Canceled) {
						t.Error(err)
					}
				}

				s.finish(active, "read_file", requestMeta{alias: "alpha", path: "README.md"}, "ok", time.Now())
			}
		})
	}

	var retired []*os.File
	for i := range 30 {
		retired = append(retired, s.current.projects["alpha"].root)
		spec := projectConfig{Root: root}
		if i%2 == 0 {
			spec.Exclude = []string{"README.md"}
		}

		updated := c
		updated.Projects = map[string]projectConfig{"alpha": spec}
		if err := s.apply(updated); err != nil {
			t.Fatal(err)
		}
	}

	wg.Wait()
	for _, f := range retired {
		if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("descriptor was not closed: %v", err)
		}
	}
}

func TestInvalidReloadKeepsAccessSnapshot(t *testing.T) {
	name, c, root := fixture(t)
	if err := writeConfig(name, c, true); err != nil {
		t.Fatal(err)
	}

	s := startTestService(t, c, name)
	before := s.current
	bad := c
	bad.Exclude = []string{"["}
	if err := s.apply(bad); err == nil || s.current != before {
		t.Fatal("invalid glob changed snapshot")
	}

	bad = c
	bad.Projects = map[string]projectConfig{"alpha": {Root: root}, "z_invalid": {Root: filepath.Join(root, "missing")}}
	beforeFDs, fdErr := os.ReadDir("/dev/fd")
	for range 20 {
		if err := s.apply(bad); err == nil || s.current != before {
			t.Fatal("missing project changed snapshot")
		}
	}

	if afterFDs, err := os.ReadDir("/dev/fd"); fdErr == nil && err == nil && len(afterFDs) > len(beforeFDs) {
		t.Fatalf("failed reload leaked descriptors: %d before, %d after", len(beforeFDs), len(afterFDs))
	}

	if err := os.Chmod(name, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := doctor(name, io.Discard); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("doctor ignored insecure permissions: %v", err)
	}

	hard := name + ".hard"
	if err := os.Link(name, hard); err != nil {
		t.Fatal(err)
	}

	if _, err := loadConfig(hard); err == nil {
		t.Fatal("hard-linked config accepted")
	}

	symlink := name + ".symlink"
	if err := os.Symlink(name, symlink); err != nil {
		t.Fatal(err)
	}

	if _, err := loadConfig(symlink); err == nil {
		t.Fatal("symlink config accepted")
	}

	fifo := name + ".fifo"
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := loadConfig(fifo); err == nil {
		t.Fatal("FIFO config accepted")
	}

	dir := filepath.Join(filepath.Dir(name), "unsafe")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	insecure := filepath.Join(dir, "config.toml")
	if err := writeConfig(insecure, c, true); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}

	if err := doctor(insecure, io.Discard); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("doctor ignored unsafe parent: %v", err)
	}

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}

	bad.Projects = map[string]projectConfig{"home": {Root: home}}
	if err := s.apply(bad); err == nil || s.current != before {
		t.Fatal("home directory accepted")
	}
}

func TestAuditFailureAndRotation(t *testing.T) {
	name, c, _ := fixture(t)
	c.AuditMaxBytes = 4096
	s := startTestService(t, c, name)
	var diagnostics bytes.Buffer
	s.diagnostics = &diagnostics
	client := memoryClient(t, s)
	for range 45 {
		if got, failed := call(t, client, "list_projects", nil); failed {
			t.Fatal(got)
		}
	}

	path := auditFilename(c, name)
	for _, file := range []string{path, path + ".1"} {
		data, err := os.ReadFile(file)
		if err != nil || len(data) == 0 || int64(len(data)) > c.AuditMaxBytes {
			t.Fatalf("unbounded or missing audit file: %d %v", len(data), err)
		}

		for row := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if !json.Valid([]byte(row)) {
				t.Fatal("invalid audit record", row)
			}
		}
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}

	got, failed := call(t, client, "read_file", map[string]any{"project": "alpha", "path": "README.md"})
	if !failed || got != "audit logging failed" {
		t.Fatalf("audit failure released result: %s", got)
	}

	if !strings.Contains(diagnostics.String(), "audit logging failed") {
		t.Fatal("audit failure absent from local diagnostics")
	}

	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(path + ".1"); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(name, path+".1"); err != nil {
		t.Fatal(err)
	}

	if got, failed := call(t, client, "list_projects", nil); !failed || got != "audit logging failed" {
		t.Fatalf("unsafe audit archive was accepted: %s", got)
	}

	if err := os.Remove(path + ".1"); err != nil {
		t.Fatal(err)
	}

	if got, failed := call(t, client, "list_projects", nil); failed {
		t.Fatal(got)
	}

	expect(t, diagnostics.String(), []string{"audit logging recovered"}, nil)
}

func TestReloadExclusionsAndInvalidTOML(t *testing.T) {
	name, c, root := fixture(t)
	if err := writeConfig(name, c, true); err != nil {
		t.Fatal(err)
	}

	s := startTestService(t, c, name)
	active, ok := s.begin(t.Context(), "alpha")
	if !ok {
		t.Fatal("failed to start request")
	}

	if err := os.WriteFile(name, []byte("[projects\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := s.reload(""); err == nil || active.ctx.Err() != nil || s.current != active.snapshot {
		t.Fatal("invalid TOML changed access")
	}

	spec := c.Projects["alpha"]
	spec.Exclude = append(spec.Exclude, "README.md")
	c.Projects["alpha"] = spec
	// An unchanged registration must keep the original directory pinned.
	if err := os.Rename(root, root+"-pinned"); err != nil {
		t.Fatal(err)
	}

	writeFixture(t, root, "replacement.txt", "replacement")
	if err := writeConfig(name, c, false); err != nil {
		t.Fatal(err)
	}

	if err := s.reload(""); err != nil {
		t.Fatal(err)
	}

	if !errors.Is(active.ctx.Err(), context.Canceled) {
		t.Fatal("exclusion change did not cancel the active request")
	}

	s.finish(active, "read_file", requestMeta{alias: "alpha", path: "README.md"}, "ok", time.Now())
	client := memoryClient(t, s)
	for _, path := range []string{"README.md", "replacement.txt"} {
		if got, failed := call(t, client, "read_file", map[string]any{"project": "alpha", "path": path}); !failed {
			t.Fatalf("read allowed for %s: %s", path, got)
		}
	}

	if got, failed := call(t, client, "read_file", map[string]any{"project": "alpha", "path": "src/allocator.go"}); failed {
		t.Fatal(got)
	}
}
