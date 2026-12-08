package main

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/go-git/go-git/v5/plumbing"
)

func TestContinueClippedSearchLine(t *testing.T) {
	name, c, root := fixture(t)
	c.MaxResponseBytes = 1024
	content := strings.Repeat("🌍<>&\t test ", 73)
	writeFixture(t, root, "long.txt", content+"\nignored next line\n")
	s := startTestService(t, c, name)
	client := memoryClient(t, s)
	raw, failed := call(t, client, "search", map[string]any{"project": "alpha", "glob": "long.txt", "query": "test"})
	if failed {
		t.Fatal(raw)
	}

	type linePage struct {
		Items     []line
		Truncated bool
	}
	get := func(raw string) linePage {
		t.Helper()
		var page linePage
		if err := json.Unmarshal([]byte(raw), &page); err != nil || len(page.Items) != 1 {
			t.Fatalf("expected a single line fragment: %v %s", err, raw)
		}

		return page
	}
	page := get(raw)
	item := page.Items[0]
	if item.Project != "alpha" || item.Path != "long.txt" || !item.Clipped || item.Continuation == nil {
		t.Fatalf("missing search continuation: %+v", item)
	}

	var assembled strings.Builder
	args := map[string]any{"project": "alpha", "path": "long.txt", "start_line": 1}
	for i := 0; ; i++ {
		if i > len(content) || item.Number != 1 || item.Text == "" || !utf8.ValidString(item.Text) {
			t.Fatalf("invalid continuation fragment: %+v", item)
		}

		assembled.WriteString(item.Text)
		if item.Continuation == nil {
			break
		}

		if item.Continuation.ByteOffset != assembled.Len() {
			t.Fatal("wrong resume position")
		}

		args["byte_offset"], args["line_version"] = item.Continuation.ByteOffset, item.Continuation.LineVersion
		raw, failed = call(t, client, "read_file", args)
		if failed {
			t.Fatal(raw)
		}

		item = get(raw).Items[0]
	}

	if assembled.String() != content {
		t.Fatal("continued content differs from source")
	}

	writeFixture(t, root, "long.txt", "changed "+content)
	if raw, failed := call(t, client, "read_file", args); !failed || !strings.Contains(raw, "line changed") {
		t.Fatal(raw)
	}

	next := s.current.config
	spec := next.Projects["alpha"]
	spec.Exclude = []string{"long.txt"}
	next.Projects = map[string]projectConfig{"alpha": spec}
	if err := s.apply(next); err != nil {
		t.Fatal(err)
	}

	if raw, failed := call(t, client, "read_file", args); !failed || strings.Contains(raw, "changed "+content) {
		t.Fatal(raw)
	}
}

func TestDirectoryAndFindCursors(t *testing.T) {
	name, c, root := fixture(t)
	writeFixture(t, root, "a-dir/file.txt", "visible")
	writeFixture(t, root, "a-dir.txt", "visible sibling")
	writeFixture(t, root, "a-dir/.env", "secret")
	s := startTestService(t, c, name)
	client := memoryClient(t, s)
	type listing struct {
		Items      []entry
		NextCursor string `json:"next_cursor"`
	}
	get := func(tool string, args map[string]any) listing {
		t.Helper()
		raw, failed := call(t, client, tool, args)
		var page listing
		if failed || json.Unmarshal([]byte(raw), &page) != nil {
			t.Fatal(raw)
		}

		return page
	}
	args := map[string]any{"project": "alpha", "depth": 2, "limit": 1}
	var seen []string
	for range 50 {
		page := get("list_directory", args)
		for _, item := range page.Items {
			seen = append(seen, item.Path)
		}

		if page.NextCursor == "" {
			break
		}

		args["cursor"] = page.NextCursor
	}

	want := []string{".gitignore", "README.md", "a-dir", "a-dir/file.txt", "a-dir.txt", "keep.tmp", "src", "src/allocator.go"}
	if strings.Join(seen, ",") != strings.Join(want, ",") {
		t.Fatalf("wrong cursor traversal: %v", seen)
	}

	first := get("find_files", map[string]any{"pattern": "allocator.go", "limit": 1})
	if first.NextCursor == "" {
		t.Fatal("missing cross-project cursor")
	}

	last := get("find_files", map[string]any{"pattern": "allocator.go", "cursor": first.NextCursor})
	if len(last.Items) != 1 || last.Items[0].Project != "beta" {
		t.Fatal(last)
	}

	args["cursor"] = "alpha/../outside.txt"
	if raw, failed := call(t, client, "list_directory", args); !failed {
		t.Fatal(raw)
	}
}

func TestIncompleteSearchAndGitResults(t *testing.T) {
	name, c, root := fixture(t)
	c.MaxFileBytes = 128
	writeFixture(t, root, "large.txt", strings.Repeat("x", 129))
	writeFixture(t, root, "binary.txt", "binary\x00")
	writeFixture(t, root, "blocked/.gitignore", "bad\x00metadata")
	writeFixture(t, root, "blocked/file.txt", "needle must stay inside this subtree")
	s := startTestService(t, c, name)
	client := memoryClient(t, s)
	raw, failed := call(t, client, "search", map[string]any{"project": "alpha", "query": "needle"})
	if failed {
		t.Fatal(raw)
	}

	expect(t, raw, []string{`"incomplete":true`, "needle two"}, []string{"needle must stay"})
	raw, failed = call(t, client, "get_project_context", map[string]any{"project": "alpha"})
	if failed {
		t.Fatal(raw)
	}

	expect(t, raw, []string{`"incomplete":true`, "Git repository data is unavailable"}, nil)

	head := commitFixture(t, root, "visible text", "excluded", plumbing.ComputeHash(plumbing.CommitObject, []byte("missing parent")))
	writeFixture(t, root, ".git/HEAD", head.String()+"\n")
	raw, failed = call(t, client, "git_log", map[string]any{"project": "alpha"})
	if failed {
		t.Fatal(raw)
	}

	expect(t, raw, []string{`"incomplete":true`, "Git data is unavailable"}, []string{"excluded"})
}
