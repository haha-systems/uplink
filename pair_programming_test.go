package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func readContentHash(t *testing.T, client *mcp.ClientSession, project, path string) string {
	t.Helper()
	raw, failed := call(t, client, "read_file", map[string]any{"project": project, "path": path})
	if failed {
		t.Fatalf("read_file(%s/%s) failed: %s", project, path, raw)
	}

	var parsed struct {
		Metadata struct {
			ContentHash string `json:"content_hash"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatal(err)
	}

	if len(parsed.Metadata.ContentHash) != 43 {
		t.Fatalf("expected 43-char base64url sha256 content_hash, got %q", parsed.Metadata.ContentHash)
	}

	return parsed.Metadata.ContentHash
}

func waitForTask(t *testing.T, client *mcp.ClientSession, project, taskID string, timeout time.Duration) taskResultItem {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		args := map[string]any{"task_id": taskID}
		if project != "" {
			args["project"] = project
		}

		raw, failed := call(t, client, "get_task_result", args)
		if failed {
			t.Fatalf("get_task_result failed: %s", raw)
		}

		var page struct {
			Items []taskResultItem `json:"items"`
		}
		if err := json.Unmarshal([]byte(raw), &page); err != nil || len(page.Items) != 1 {
			t.Fatalf("invalid task result page: %v %s", err, raw)
		}

		if page.Items[0].Status != taskStatusRunning {
			return page.Items[0]
		}

		time.Sleep(20 * time.Millisecond)
	}

	t.Fatalf("task %s did not finish within %v", taskID, timeout)
	return taskResultItem{}
}

func TestApplyPatchCreateModifyDelete(t *testing.T) {
	name, c, root := fixture(t)
	spec := c.Projects["alpha"]
	spec.AllowWrite = true
	c.Projects["alpha"] = spec

	writeFixture(t, root, "note.txt", "line1\nline2\nline3\nline4\nline5\n")
	writeFixture(t, root, "remove.txt", "bye\n")
	writeFixture(t, root, "nonl.txt", "no-newline")

	s := startTestService(t, c, name)
	client := memoryClient(t, s)

	noteHash := readContentHash(t, client, "alpha", "note.txt")
	removeHash := readContentHash(t, client, "alpha", "remove.txt")
	nonlHash := readContentHash(t, client, "alpha", "nonl.txt")

	patch := strings.Join([]string{
		"diff --git a/newdir/created.txt b/newdir/created.txt",
		"new file mode 100644",
		"--- /dev/null",
		"+++ b/newdir/created.txt",
		"@@ -0,0 +1,2 @@",
		"+hello",
		"+world",
		"diff --git a/note.txt b/note.txt",
		"--- a/note.txt",
		"+++ b/note.txt",
		"@@ -1,2 +1,2 @@",
		"-line1",
		"+LINE1",
		" line2",
		"@@ -4,2 +4,2 @@",
		" line4",
		"-line5",
		"+LINE5",
		"diff --git a/nonl.txt b/nonl.txt",
		"--- a/nonl.txt",
		"+++ b/nonl.txt",
		"@@ -1 +1 @@",
		"-no-newline",
		`\ No newline at end of file`,
		"+updated-no-newline",
		`\ No newline at end of file`,
		"diff --git a/remove.txt b/remove.txt",
		"deleted file mode 100644",
		"--- a/remove.txt",
		"+++ /dev/null",
		"@@ -1 +0,0 @@",
		"-bye",
		"",
	}, "\n")

	raw, failed := call(t, client, "apply_patch", map[string]any{
		"project": "alpha",
		"patch":   patch,
		"expected_hashes": map[string]string{
			"note.txt":   noteHash,
			"nonl.txt":   nonlHash,
			"remove.txt": removeHash,
		},
	})
	if failed {
		t.Fatalf("apply_patch failed: %s", raw)
	}

	var out struct {
		Items []patchResultItem `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}

	if len(out.Items) != 4 {
		t.Fatalf("expected 4 items, got %+v", out.Items)
	}

	gotCreated := readContentHash(t, client, "alpha", "newdir/created.txt")
	gotNote := readContentHash(t, client, "alpha", "note.txt")
	gotNonl := readContentHash(t, client, "alpha", "nonl.txt")

	for _, item := range out.Items {
		switch item.Path {
		case "newdir/created.txt":
			if item.Action != "created" || item.ContentHash != gotCreated {
				t.Fatalf("bad created item: %+v", item)
			}

		case "note.txt":
			if item.Action != "modified" || item.ContentHash != gotNote {
				t.Fatalf("bad modified item: %+v", item)
			}

		case "nonl.txt":
			if item.Action != "modified" || item.ContentHash != gotNonl {
				t.Fatalf("bad nonl item: %+v", item)
			}

		case "remove.txt":
			if item.Action != "deleted" || item.ContentHash != "" {
				t.Fatalf("bad deleted item: %+v", item)
			}
		}
	}

	if _, err := os.Stat(filepath.Join(root, "remove.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remove.txt still exists: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(root, "nonl.txt"))
	if err != nil || string(data) != "updated-no-newline" {
		t.Fatalf("unexpected nonl.txt: %q %v", string(data), err)
	}

	audit, err := os.ReadFile(auditFilename(c, name))
	if err != nil {
		t.Fatal(err)
	}

	expect(t, string(audit), []string{`"tool":"apply_patch"`, `"project":"alpha"`, `"outcome":"ok"`}, nil)
}

func TestApplyPatchConcurrencyAndConflicts(t *testing.T) {
	name, c, root := fixture(t)
	spec := c.Projects["alpha"]
	spec.AllowWrite = true
	c.Projects["alpha"] = spec

	writeFixture(t, root, "a.txt", "alpha\n")
	writeFixture(t, root, "b.txt", "beta\n")

	s := startTestService(t, c, name)
	client := memoryClient(t, s)

	hashA := readContentHash(t, client, "alpha", "a.txt")
	hashB := readContentHash(t, client, "alpha", "b.txt")

	// External edit causes hash mismatch.
	writeFixture(t, root, "b.txt", "beta-external\n")

	multiPatch := strings.Join([]string{
		"--- a/a.txt",
		"+++ b/a.txt",
		"@@ -1 +1 @@",
		"-alpha",
		"+alpha-new",
		"--- a/b.txt",
		"+++ b/b.txt",
		"@@ -1 +1 @@",
		"-beta",
		"+beta-new",
		"",
	}, "\n")

	raw, failed := call(t, client, "apply_patch", map[string]any{
		"project":         "alpha",
		"patch":           multiPatch,
		"expected_hashes": map[string]string{"a.txt": hashA, "b.txt": hashB},
	})
	if !failed || !strings.Contains(raw, "hash mismatch") {
		t.Fatalf("expected hash mismatch, got failed=%v raw=%s", failed, raw)
	}

	// Neither file should have changed.
	if got, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(got) != "alpha\n" {
		t.Fatalf("a.txt was modified despite hash mismatch: %q", string(got))
	}

	// Concurrent edits with the same initial hash: exactly one succeeds.
	var wg sync.WaitGroup
	results := make(chan bool, 2)
	for _, repl := range []string{"winner-1", "winner-2"} {
		wg.Go(func() {
			p := "--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-alpha\n+" + repl + "\n"
			_, errFlag := call(t, client, "apply_patch", map[string]any{
				"project":         "alpha",
				"patch":           p,
				"expected_hashes": map[string]string{"a.txt": hashA},
			})
			results <- !errFlag
		})
	}

	wg.Wait()
	close(results)

	okCount := 0
	for ok := range results {
		if ok {
			okCount++
		}
	}

	if okCount != 1 {
		t.Fatalf("expected exactly 1 concurrent patch to succeed, got %d", okCount)
	}

	finalA, _ := os.ReadFile(filepath.Join(root, "a.txt"))
	if string(finalA) != "winner-1\n" && string(finalA) != "winner-2\n" {
		t.Fatalf("unexpected final a.txt: %q", string(finalA))
	}
}

func TestApplyPatchValidationAndRollback(t *testing.T) {
	name, c, root := fixture(t)
	spec := c.Projects["alpha"]
	spec.AllowWrite = true
	c.Projects["alpha"] = spec
	c.MaxFileBytes = 1024

	writeFixture(t, root, "a.txt", "one\n")
	writeFixture(t, root, "del.txt", "gone\n")
	writeFixture(t, root, "rodir/b.txt", "two\n")

	s := startTestService(t, c, name)
	client := memoryClient(t, s)

	hashA := readContentHash(t, client, "alpha", "a.txt")
	hashDel := readContentHash(t, client, "alpha", "del.txt")
	hashB := readContentHash(t, client, "alpha", "rodir/b.txt")

	for _, tc := range []struct {
		name   string
		patch  string
		hashes map[string]string
	}{
		{"empty", "", nil},
		{"bad header", "hello world\n", nil},
		{"missing hash", "--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-one\n+two\n", nil},
		{"extra hash", "--- /dev/null\n+++ b/x.txt\n@@ -0,0 +1 @@\n+hi\n", map[string]string{"a.txt": hashA}},
		{"hash for create", "--- /dev/null\n+++ b/x.txt\n@@ -0,0 +1 @@\n+hi\n", map[string]string{"x.txt": hashA}},
		{"already exists", "--- /dev/null\n+++ b/a.txt\n@@ -0,0 +1 @@\n+hi\n", nil},
		{"bad context", "--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-wrong\n+two\n", map[string]string{"a.txt": hashA}},
		{"wrong count", "--- a/a.txt\n+++ b/a.txt\n@@ -1,2 +1,1 @@\n-one\n+two\n", map[string]string{"a.txt": hashA}},
		{"rename", "rename from a.txt\nrename to b.txt\n--- a/a.txt\n+++ b/b.txt\n@@ -1 +1 @@\n-one\n+one\n", nil},
		{"binary", "Binary files a/a.txt and b/a.txt differ\n", nil},
		{"duplicate", "--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-one\n+two\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-two\n+three\n", map[string]string{"a.txt": hashA}},
		{"nul byte", "--- /dev/null\n+++ b/x.txt\n@@ -0,0 +1 @@\n+hi\x00there\n", nil},
		{"oversize", "--- /dev/null\n+++ b/x.txt\n@@ -0,0 +1 @@\n+" + strings.Repeat("x", 1025) + "\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, failed := call(t, client, "apply_patch", map[string]any{
				"project":         "alpha",
				"patch":           tc.patch,
				"expected_hashes": tc.hashes,
			}); !failed {
				t.Fatalf("expected failure for %s, got: %s", tc.name, got)
			}
		})
	}

	// End-to-end rollback when Phase 3 fails on a read-only directory.
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}

	rodir := filepath.Join(root, "rodir")
	if err := os.Chmod(rodir, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(rodir, 0o700) })

	rollbackPatch := strings.Join([]string{
		"--- /dev/null",
		"+++ b/newsub/created.txt",
		"@@ -0,0 +1 @@",
		"+temp",
		"--- a/a.txt",
		"+++ b/a.txt",
		"@@ -1 +1 @@",
		"-one",
		"+ONE",
		"--- a/del.txt",
		"+++ /dev/null",
		"@@ -1 +0,0 @@",
		"-gone",
		"--- a/rodir/b.txt",
		"+++ b/rodir/b.txt",
		"@@ -1 +1 @@",
		"-two",
		"+TWO",
		"",
	}, "\n")

	if got, failed := call(t, client, "apply_patch", map[string]any{
		"project": "alpha",
		"patch":   rollbackPatch,
		"expected_hashes": map[string]string{
			"a.txt":       hashA,
			"del.txt":     hashDel,
			"rodir/b.txt": hashB,
		},
	}); !failed {
		t.Fatalf("expected rollback patch to fail, got: %s", got)
	}

	if _, err := os.Stat(filepath.Join(root, "newsub")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("newsub should have been rolled back, got: %v", err)
	}

	if got, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(got) != "one\n" {
		t.Fatalf("a.txt not rolled back: %q %v", string(got), err)
	}

	if got, err := os.ReadFile(filepath.Join(root, "del.txt")); err != nil || string(got) != "gone\n" {
		t.Fatalf("del.txt not rolled back: %q %v", string(got), err)
	}
}

func TestApplyPatchBoundariesAndSymlinks(t *testing.T) {
	name, c, root := fixture(t)
	spec := c.Projects["alpha"]
	spec.AllowWrite = true
	c.Projects["alpha"] = spec

	dir := filepath.Dir(root)
	for link, target := range map[string]string{
		"escape": filepath.Join(dir, "outside.txt"),
		"hop":    dir,
		"inside": "src",
		"link":   "src/allocator.go",
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Link(filepath.Join(dir, "outside.txt"), filepath.Join(root, "hard.txt")); err != nil {
		t.Fatal(err)
	}

	s := startTestService(t, c, name)
	client := memoryClient(t, s)

	fakeHash := contentHash([]byte("fake"))
	for _, path := range []string{
		"../outside.txt",
		filepath.Join(dir, "outside.txt"),
		"src/../outside.txt",
		"hop/new.txt",
		"inside/new.txt",
		".env",
		".git/config",
		"hidden/new.txt",
	} {
		p := "--- /dev/null\n+++ b/" + path + "\n@@ -0,0 +1 @@\n+bad\n"
		if got, failed := call(t, client, "apply_patch", map[string]any{"project": "alpha", "patch": p}); !failed {
			t.Fatalf("create allowed for %q: %s", path, got)
		}
	}

	for _, path := range []string{"escape", "link", "hard.txt", ".ENV", "hidden/note.txt"} {
		mod := "--- a/" + path + "\n+++ b/" + path + "\n@@ -1 +1 @@\n-x\n+y\n"
		if got, failed := call(t, client, "apply_patch", map[string]any{
			"project": "alpha", "patch": mod, "expected_hashes": map[string]string{path: fakeHash},
		}); !failed {
			t.Fatalf("modify allowed for %q: %s", path, got)
		}

		del := "--- a/" + path + "\n+++ /dev/null\n@@ -1 +0,0 @@\n-x\n"
		if got, failed := call(t, client, "apply_patch", map[string]any{
			"project": "alpha", "patch": del, "expected_hashes": map[string]string{path: fakeHash},
		}); !failed {
			t.Fatalf("delete allowed for %q: %s", path, got)
		}
	}

	outside, _ := os.ReadFile(filepath.Join(dir, "outside.txt"))
	if string(outside) != "needle OUTSIDE\n" {
		t.Fatalf("outside.txt was altered: %q", string(outside))
	}
}

func TestAuthorizationPermissionsAndReload(t *testing.T) {
	name, c, root := fixture(t)
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}

	alpha := c.Projects["alpha"]
	alpha.Tasks = map[string]taskConfig{
		"sleep": {Command: []string{sh, "-c", "sleep 30"}, TimeoutSeconds: 30},
	}
	c.Projects["alpha"] = alpha

	beta := c.Projects["beta"]
	beta.AllowWrite = true
	beta.AllowTasks = false
	beta.Tasks = map[string]taskConfig{
		"noop": {Command: []string{sh, "-c", "echo noop"}},
	}
	c.Projects["beta"] = beta

	s := startTestService(t, c, name)
	client := memoryClient(t, s)

	// alpha defaults to read-only.
	if got, failed := call(t, client, "apply_patch", map[string]any{
		"project": "alpha",
		"patch":   "--- /dev/null\n+++ b/denied.txt\n@@ -0,0 +1 @@\n+x\n",
	}); !failed {
		t.Fatalf("write unexpectedly allowed on read-only project: %s", got)
	}

	if got, failed := call(t, client, "run_task", map[string]any{"project": "alpha", "task": "sleep"}); !failed {
		t.Fatalf("task unexpectedly allowed on read-only project: %s", got)
	}

	// beta allows writes only, not tasks.
	if got, failed := call(t, client, "apply_patch", map[string]any{
		"project": "beta",
		"patch":   "--- /dev/null\n+++ b/ok.txt\n@@ -0,0 +1 @@\n+ok\n",
	}); failed {
		t.Fatalf("write denied on writable project: %s", got)
	}

	if got, failed := call(t, client, "run_task", map[string]any{"project": "beta", "task": "noop"}); !failed {
		t.Fatalf("task allowed when allow_tasks is false: %s", got)
	}

	// list_projects must not leak commands or root paths.
	projectsRaw, failed := call(t, client, "list_projects", nil)
	if failed {
		t.Fatal(projectsRaw)
	}

	expect(t, projectsRaw, []string{`"allow_write":true`}, []string{root, sh, "sleep 30", `"noop"`})

	// Enable tasks on alpha and run a sleeping task, then revoke allow_tasks via reload.
	next := c
	alpha.AllowTasks = true
	next.Projects = map[string]projectConfig{"alpha": alpha, "beta": beta}
	if err := s.apply(next); err != nil {
		t.Fatal(err)
	}

	projectsRaw, failed = call(t, client, "list_projects", nil)
	if failed {
		t.Fatal(projectsRaw)
	}

	expect(t, projectsRaw, []string{`"allow_tasks":true`, `"tasks":["sleep"]`}, []string{root, sh, "sleep 30"})

	startRaw, failed := call(t, client, "run_task", map[string]any{"project": "alpha", "task": "sleep"})
	if failed {
		t.Fatalf("run_task failed: %s", startRaw)
	}

	var startPage struct {
		Items []runTaskItem `json:"items"`
	}
	if err := json.Unmarshal([]byte(startRaw), &startPage); err != nil || len(startPage.Items) != 1 {
		t.Fatal(err, startRaw)
	}

	taskID := startPage.Items[0].TaskID

	revoked := next
	alpha.AllowTasks = false
	revoked.Projects = map[string]projectConfig{"alpha": alpha, "beta": beta}
	if err := s.apply(revoked); err != nil {
		t.Fatal(err)
	}

	// Revoked project cannot read task result.
	if got, failed := call(t, client, "get_task_result", map[string]any{"task_id": taskID}); !failed {
		t.Fatalf("get_task_result allowed after allow_tasks revoked: %s", got)
	}

	audit, err := os.ReadFile(auditFilename(c, name))
	if err != nil {
		t.Fatal(err)
	}

	expect(t, string(audit), []string{
		`"tool":"apply_patch"`, `"tool":"run_task"`, `"outcome":"error"`,
	}, []string{"sleep 30"})
}

func TestRunTaskLifecycleTimeoutAndOutputLimit(t *testing.T) {
	name, c, _ := fixture(t)
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}

	echo, err := exec.LookPath("echo")
	if err != nil {
		t.Skip("echo unavailable")
	}

	t.Setenv(tokenEnv, "secret-token-for-test")

	alpha := c.Projects["alpha"]
	alpha.AllowTasks = true
	alpha.Tasks = map[string]taskConfig{
		"ok":      {Command: []string{sh, "-c", "echo out; echo err >&2"}},
		"fail":    {Command: []string{sh, "-c", "echo bad >&2; exit 7"}},
		"slow":    {Command: []string{sh, "-c", "sleep 30"}, TimeoutSeconds: 1},
		"loud":    {Command: []string{sh, "-c", "i=0; while [ $i -lt 50 ]; do echo 0123456789abcdef; i=$((i+1)); done"}, MaxOutputBytes: 256},
		"literal": {Command: []string{echo, "hello; echo injected"}},
		"env":     {Command: []string{sh, "-c", "env"}},
	}
	c.Projects["alpha"] = alpha

	s := startTestService(t, c, name)
	client := memoryClient(t, s)

	startTask := func(taskName string) string {
		t.Helper()
		raw, failed := call(t, client, "run_task", map[string]any{"project": "alpha", "task": taskName})
		if failed {
			t.Fatalf("run_task(%s) failed: %s", taskName, raw)
		}

		var page struct {
			Items []runTaskItem `json:"items"`
		}
		if err := json.Unmarshal([]byte(raw), &page); err != nil || len(page.Items) != 1 || page.Items[0].TaskID == "" {
			t.Fatalf("invalid run_task response: %v %s", err, raw)
		}

		return page.Items[0].TaskID
	}

	okRes := waitForTask(t, client, "alpha", startTask("ok"), 5*time.Second)
	if okRes.Status != taskStatusSucceeded || okRes.ExitCode == nil || *okRes.ExitCode != 0 ||
		strings.TrimSpace(okRes.Stdout) != "out" || strings.TrimSpace(okRes.Stderr) != "err" || okRes.Truncated {

		t.Fatalf("unexpected ok result: %+v", okRes)
	}

	failRes := waitForTask(t, client, "alpha", startTask("fail"), 5*time.Second)
	if failRes.Status != taskStatusFailed || failRes.ExitCode == nil || *failRes.ExitCode != 7 ||
		!strings.Contains(failRes.Stderr, "bad") {

		t.Fatalf("unexpected fail result: %+v", failRes)
	}

	slowRes := waitForTask(t, client, "alpha", startTask("slow"), 5*time.Second)
	if slowRes.Status != taskStatusTimedOut {
		t.Fatalf("expected timed_out, got: %+v", slowRes)
	}

	loudRes := waitForTask(t, client, "alpha", startTask("loud"), 5*time.Second)
	if !loudRes.Truncated || len(loudRes.Stdout)+len(loudRes.Stderr) > 256 {
		t.Fatalf("expected truncated output <= 256 bytes, got: %+v", loudRes)
	}

	litRes := waitForTask(t, client, "alpha", startTask("literal"), 5*time.Second)
	if litRes.Stdout != "hello; echo injected\n" {
		t.Fatalf("unexpected literal output: %q", litRes.Stdout)
	}

	envRes := waitForTask(t, client, "alpha", startTask("env"), 5*time.Second)
	if strings.Contains(envRes.Stdout, "secret-token-for-test") {
		t.Fatalf("HTTP token leaked into task environment")
	}

	audit, err := os.ReadFile(auditFilename(c, name))
	if err != nil {
		t.Fatal(err)
	}

	expect(t, string(audit), []string{`"tool":"run_task"`, `"tool":"get_task_result"`, `"task":"ok"`}, nil)
}

func TestTaskResultAuthorization(t *testing.T) {
	name, c, _ := fixture(t)
	echo, err := exec.LookPath("echo")
	if err != nil {
		t.Skip("echo unavailable")
	}

	alpha := c.Projects["alpha"]
	alpha.AllowTasks = true
	alpha.Tasks = map[string]taskConfig{
		"hi": {Command: []string{echo, "hi"}},
	}
	c.Projects["alpha"] = alpha

	beta := c.Projects["beta"]
	beta.AllowTasks = true
	beta.Tasks = map[string]taskConfig{
		"hi": {Command: []string{echo, "beta"}},
	}
	c.Projects["beta"] = beta

	s := startTestService(t, c, name)
	client := memoryClient(t, s)

	raw, failed := call(t, client, "run_task", map[string]any{"project": "alpha", "task": "hi"})
	if failed {
		t.Fatal(raw)
	}

	var page struct {
		Items []runTaskItem `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		t.Fatal(err)
	}

	taskID := page.Items[0].TaskID
	_ = waitForTask(t, client, "alpha", taskID, 5*time.Second)

	for _, args := range []map[string]any{
		{"project": "beta", "task_id": taskID},
		{"project": "unknown", "task_id": taskID},
		{"task_id": "missing-id"},
	} {
		if got, failed := call(t, client, "get_task_result", args); !failed {
			t.Fatalf("unexpected access for %v: %s", args, got)
		}
	}

	// Remove alpha and verify task access is denied with and without project arg.
	next := c
	next.Projects = map[string]projectConfig{"beta": beta}
	if err := s.apply(next); err != nil {
		t.Fatal(err)
	}

	for _, args := range []map[string]any{
		{"project": "alpha", "task_id": taskID},
		{"task_id": taskID},
	} {
		if got, failed := call(t, client, "get_task_result", args); !failed {
			t.Fatalf("task remained accessible after project removal %v: %s", args, got)
		}
	}
}
