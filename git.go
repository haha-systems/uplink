package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/storage/filesystem"
	"github.com/sergi/go-diff/diffmatchpatch"
)

const (
	maxGitPaths    = 100000
	maxDiffText    = 128 << 10
	maxHistoryScan = 10000
)

var errGit = requestError("local Git repository unavailable or unsupported")

type gitView struct {
	p      *project
	ctx    context.Context
	store  *filesystem.Storage
	root   *os.File
	head   plumbing.Hash
	branch string
}

func openGit(ctx context.Context, p *project) (*gitView, error) {
	root, _, err := openBelow(p.root, ".git", true)
	if err != nil {
		return nil, errGit
	}

	store := filesystem.NewStorageWithOptions(gitFS{root, ctx}, cache.NewObjectLRU(4<<20),
		filesystem.Options{LargeObjectThreshold: 4 << 20})
	g := &gitView{p: p, ctx: ctx, root: root, store: store}
	head, err := store.Reference(plumbing.HEAD)
	if err != nil {
		g.close()
		return nil, errGit
	}

	if head.Type() == plumbing.SymbolicReference {
		g.branch = strings.TrimPrefix(head.Target().String(), "refs/heads/")
		if !validPath(g.branch) || !p.allowed(g.branch) || len(g.branch) > 255 {
			g.branch = "[redacted]"
		}
	}

	ref, err := storer.ResolveReference(store, plumbing.HEAD)
	if err == nil {
		g.head = ref.Hash()
	} else if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		g.close()
		return nil, errGit
	}

	return g, nil
}

func (g *gitView) close() {
	_ = g.store.Close()
	_ = g.root.Close()
}

type gitItem struct {
	hash     plumbing.Hash
	mode     filemode.FileMode
	unknown  bool
	conflict bool
}

func regularGitMode(mode filemode.FileMode) bool {
	return mode == filemode.Regular || mode == filemode.Deprecated || mode == filemode.Executable
}

func (g *gitView) tree(hash plumbing.Hash) (map[string]gitItem, error) {
	items := make(map[string]gitItem)
	if hash.IsZero() {
		return items, nil
	}

	commit, err := object.GetCommit(g.store, hash)
	if err != nil {
		return nil, err
	}

	tree, err := commit.Tree()
	if err != nil {
		return nil, err
	}

	budget := maxGitPaths
	err = g.collectTree(tree, ".", items, &budget)
	return items, err
}

func (g *gitView) collectTree(tree *object.Tree, dir string, items map[string]gitItem, budget *int) error {
	for _, entry := range tree.Entries {
		if err := g.ctx.Err(); err != nil {
			return err
		}

		*budget--
		if *budget < 0 {
			return errScan
		}

		if !validPath(entry.Name) || entry.Name == "." || strings.Contains(entry.Name, "/") {
			continue
		}

		name := path.Join(dir, entry.Name)
		if !g.p.allowed(name) {
			continue
		}

		if entry.Mode == filemode.Dir {
			subtree, err := object.GetTree(g.store, entry.Hash)
			if err != nil {
				return err
			}

			if err := g.collectTree(subtree, name, items, budget); err != nil {
				return err
			}
		} else if regularGitMode(entry.Mode) {
			items[name] = gitItem{hash: entry.Hash, mode: entry.Mode}
		}
	}

	return nil
}

func (g *gitView) index() (map[string]gitItem, error) {
	idx, err := g.store.Index()
	if err != nil {
		return nil, err
	}

	if len(idx.Entries) > maxGitPaths {
		return nil, errScan
	}

	items := make(map[string]gitItem)
	for _, entry := range idx.Entries {
		if err := g.ctx.Err(); err != nil {
			return nil, err
		}

		if g.p.allowed(entry.Name) && regularGitMode(entry.Mode) {
			items[entry.Name] = gitItem{hash: entry.Hash, mode: entry.Mode, conflict: entry.Stage != 0}
		}
	}

	return items, nil
}

func (g *gitView) workItem(name string, maxSize int64) gitItem {
	f, info, err := openBelow(g.p.root, name, false)
	if err != nil {
		return gitItem{unknown: !errors.Is(err, fs.ErrNotExist)}
	}
	defer f.Close()
	mode := filemode.Regular
	if info.Mode().Perm()&0o100 != 0 {
		mode = filemode.Executable
	}

	if !info.Mode().IsRegular() || info.Size() > maxSize {
		return gitItem{unknown: true}
	}

	hasher := plumbing.NewHasher(plumbing.BlobObject, info.Size())
	n, err := io.Copy(hasher, io.LimitReader(gitReadFile{f, g.ctx}, maxSize+1))
	if err != nil || n != info.Size() {
		return gitItem{unknown: true}
	}

	return gitItem{hash: hasher.Sum(), mode: mode}
}

func unionPaths(left, right map[string]gitItem) []string {
	keys := make(map[string]struct{}, len(left)+len(right))
	for k := range left {
		keys[k] = struct{}{}
	}

	for k := range right {
		keys[k] = struct{}{}
	}

	return slices.Sorted(maps.Keys(keys))
}

func under(name, scope string) bool {
	return scope == "" || scope == "." || name == scope || strings.HasPrefix(name, scope+"/")
}

func change(before, after gitItem) string {
	switch {
	case after.conflict || before.conflict:
		return "conflict"
	case before.unknown || after.unknown:
		return "unavailable"
	case before == after:
		return ""
	case before.hash.IsZero():
		return "added"
	case after.hash.IsZero():
		return "deleted"
	default:
		return "modified"
	}
}

type statusRow struct {
	Path     string `json:"path"`
	Staged   string `json:"staged,omitempty"`
	Unstaged string `json:"unstaged,omitempty"`
}

func (s *snapshot) status(g *gitView, scope string, visit func(statusRow) bool) error {
	head, err := g.tree(g.head)
	if err != nil {
		return err
	}

	index, err := g.index()
	if err != nil {
		return err
	}

	for _, name := range unionPaths(head, index) {
		if err := g.ctx.Err(); err != nil {
			return err
		}

		if !under(name, scope) {
			continue
		}

		staged := change(head[name], index[name])
		var unstaged string
		if _, ok := index[name]; ok {
			unstaged = change(index[name], g.workItem(name, s.config.MaxFileBytes))
		}

		if (staged != "" || unstaged != "") && !visit(statusRow{name, staged, unstaged}) {
			return errPageFull
		}
	}

	start := "."
	if scope != "" && scope != "." {
		f, info, err := openBelow(g.p.root, scope, false)
		if err != nil {
			return nil
		}

		_ = f.Close()
		if info.IsDir() {
			start = scope
		}
	}

	return g.p.walk(g.ctx, start, maxTreeDepth, s.config.RespectGitignore, func(item entry) bool {
		_, tracked := index[item.Path]
		return item.Kind != "file" || tracked || !under(item.Path, scope) ||
			visit(statusRow{Path: item.Path, Unstaged: "untracked"})
	})
}

func (s *snapshot) gitProject(in pathArgs) (*project, error) {
	p, err := s.project(in.Project)
	if err != nil {
		return nil, err
	}

	if in.Path != "" && (!p.allowed(in.Path) || strings.HasPrefix(in.Path, ":")) {
		return nil, errPath
	}

	return p, nil
}

func (s *snapshot) gitStatus(ctx context.Context, in pathArgs) (result, error) {
	p, err := s.gitProject(in)
	if err != nil {
		return result{}, err
	}

	g, err := openGit(ctx, p)
	if err != nil {
		return result{}, err
	}
	defer g.close()
	page := s.page(in.Offset, in.Limit, map[string]string{"branch": g.branch, "head": g.head.String()})
	return page.finish(s.status(g, in.Path, func(row statusRow) bool { return page.add(row) }))
}

var fullHash = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

func (g *gitView) base(value string) (plumbing.Hash, error) {
	if value == "" || value == "HEAD" {
		return g.head, nil
	}

	if fullHash.MatchString(value) {
		return plumbing.NewHash(value), nil
	}

	if len(value) > 255 || !g.p.allowed(value) || strings.HasPrefix(value, "-") {
		return plumbing.ZeroHash, requestError("invalid Git base")
	}

	names := []string{"refs/heads/" + value, "refs/tags/" + value, "refs/remotes/" + value}
	if strings.HasPrefix(value, "refs/") {
		names = []string{value}
	}

	for _, name := range names {
		refName := plumbing.ReferenceName(name)
		if refName.Validate() != nil {
			continue
		}

		ref, err := storer.ResolveReference(g.store, refName)
		if err != nil {
			continue
		}

		hash := ref.Hash()
		for range 8 {
			tag, err := object.GetTag(g.store, hash)
			if err != nil {
				return hash, nil
			}

			hash = tag.Target
		}
	}

	return plumbing.ZeroHash, requestError("Git base reference unavailable")
}

type diffRow struct {
	Path      string `json:"path"`
	Change    string `json:"change"`
	Operation string `json:"operation,omitempty"`
	OldLine   int    `json:"old_line,omitempty"`
	NewLine   int    `json:"new_line,omitempty"`
	Text      string `json:"text,omitempty"`
	Note      string `json:"note,omitempty"`
}

func (g *gitView) blob(item gitItem, limit int64) ([]byte, error) {
	if item.hash.IsZero() {
		return nil, nil
	}

	blob, err := object.GetBlob(g.store, item.hash)
	if err != nil {
		return nil, err
	}

	if blob.Size > limit {
		return nil, errFile
	}

	reader, err := blob.Reader()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil || int64(len(data)) > limit || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, errFile
	}

	return data, nil
}

func (s *snapshot) gitDiff(ctx context.Context, in diffArgs) (result, error) {
	p, err := s.gitProject(in.pathArgs)
	if err != nil {
		return result{}, err
	}

	g, err := openGit(ctx, p)
	if err != nil {
		return result{}, err
	}
	defer g.close()
	index, err := g.index()
	if err != nil {
		return result{}, err
	}

	before := index
	if in.Staged || in.Base != "" {
		base, err := g.base(in.Base)
		if err != nil {
			return result{}, err
		}

		before, err = g.tree(base)
		if err != nil {
			return result{}, err
		}
	}

	page := s.page(in.Offset, in.Limit, nil)
	for _, name := range unionPaths(before, index) {
		if ctx.Err() != nil {
			return result{}, ctx.Err()
		}

		if !under(name, in.Path) {
			continue
		}

		old, next := before[name], index[name]
		if !in.Staged {
			working := g.workItem(name, s.config.MaxFileBytes)
			working.conflict = next.conflict
			next = working
		}

		kind := change(old, next)
		if kind != "" && !s.diffFile(g, page, name, kind, old, next, in.Staged) {
			break
		}
	}

	return page.finish(ctx.Err())
}

func (s *snapshot) diffFile(g *gitView, page *page, name, kind string, old, next gitItem, staged bool) bool {
	row := diffRow{Path: name, Change: kind}
	if kind == "unavailable" || kind == "conflict" {
		return page.add(row)
	}

	if old.hash == next.hash {
		row.Note = "mode changed"
		return page.add(row)
	}

	limit := min(s.config.MaxFileBytes, maxDiffText)
	before, beforeErr := g.blob(old, limit)
	var after []byte
	var afterErr error
	switch {
	case staged:
		after, afterErr = g.blob(next, limit)
	case !next.hash.IsZero():
		after, _, afterErr = readText(g.ctx, g.p.root, name, limit)
	}

	if beforeErr != nil || afterErr != nil {
		row.Note = "text edits unavailable for binary, oversized or unreadable data"
		return page.add(row)
	}

	if len(before) == 0 && len(after) == 0 {
		return page.add(row)
	}

	return diffLines(g.ctx, page, row, string(before), string(after))
}

func diffLines(ctx context.Context, page *page, row diffRow, before, after string) bool {
	dmp := diffmatchpatch.New()
	dmp.DiffTimeout = 100 * time.Millisecond
	left, right, dictionary := dmp.DiffLinesToRunes(before, after)
	edits := dmp.DiffCharsToLines(dmp.DiffMainRunes(left, right, false), dictionary)
	oldLine, newLine := 1, 1
	added := false
	for _, edit := range edits {
		for _, text := range strings.SplitAfter(edit.Text, "\n") {
			if ctx.Err() != nil {
				return false
			}

			if text == "" {
				continue
			}

			item := row
			switch edit.Type {
			case diffmatchpatch.DiffEqual:
				oldLine++
				newLine++
				continue

			case diffmatchpatch.DiffDelete:
				item.Operation, item.OldLine = "delete", oldLine
				oldLine++

			case diffmatchpatch.DiffInsert:
				item.Operation, item.NewLine = "insert", newLine
				newLine++
			}

			item.Text = text
			if !page.add(item) {
				return false
			}

			added = true
		}
	}

	return added || page.add(row)
}

func (s *snapshot) gitLog(ctx context.Context, in pathArgs) (result, error) {
	p, err := s.gitProject(in)
	if err != nil {
		return result{}, err
	}

	g, err := openGit(ctx, p)
	if err != nil {
		return result{}, err
	}
	defer g.close()
	page := s.page(in.Offset, in.Limit, nil)
	if g.head.IsZero() {
		return page.result, nil
	}

	head, err := object.GetCommit(g.store, g.head)
	if err != nil {
		return result{}, err
	}

	iter := object.NewCommitPreorderIter(head, nil, nil)
	defer iter.Close()
	for range maxHistoryScan {
		if err := ctx.Err(); err != nil {
			return result{}, err
		}

		commit, err := iter.Next()
		if errors.Is(err, io.EOF) {
			return page.result, nil
		}

		if err != nil {
			return result{}, err
		}

		visible, err := g.visibleCommit(commit, in.Path)
		if err != nil {
			return page.finish(err)
		}

		if visible && !page.add(map[string]any{"commit": commit.Hash.String(), "committed_at": commit.Committer.When.UTC()}) {
			return page.result, nil
		}
	}

	page.Truncated = true
	page.Notice = "Commit traversal limit reached."
	return page.result, nil
}

func (g *gitView) visibleCommit(commit *object.Commit, scope string) (bool, error) {
	current, err := g.tree(commit.Hash)
	if err != nil {
		return false, err
	}

	var parent plumbing.Hash
	if len(commit.ParentHashes) > 0 {
		parent = commit.ParentHashes[0]
	}

	before, err := g.tree(parent)
	if err != nil {
		return false, err
	}

	for name, item := range current {
		if under(name, scope) && before[name] != item {
			return true, nil
		}
	}

	for name := range before {
		if _, exists := current[name]; !exists && under(name, scope) {
			return true, nil
		}
	}

	return false, nil
}

func (s *snapshot) projectContext(ctx context.Context, in projectArgs) (result, error) {
	p, err := s.project(in.Project)
	if err != nil {
		return result{}, err
	}

	meta := map[string]any{"project": p.name, "description": p.description}
	g, err := openGit(ctx, p)
	if err == nil {
		defer g.close()
		meta["branch"] = g.branch
		meta["head"] = g.head.String()
		counts := map[string]int{"staged": 0, "unstaged": 0, "untracked": 0}
		err := s.status(g, "", func(row statusRow) bool {
			if row.Staged != "" {
				counts["staged"]++
			}

			switch row.Unstaged {
			case "untracked":
				counts["untracked"]++
			case "":
			default:
				counts["unstaged"]++
			}

			return true
		})
		if err == nil {
			meta["working_tree"] = counts
		} else {
			meta["working_tree_note"] = "Unable to complete working tree scan."
		}
	}

	page := s.page(0, s.config.MaxSearchResults, meta)
	for _, name := range []string{"README.md", "README.rst", "README.txt", "README", "readme.md"} {
		if !p.allowed(name) {
			continue
		}

		data, _, err := readText(ctx, p.root, name, s.config.MaxFileBytes)
		if err == nil {
			capacity := max(0, min(8192, page.remaining/10))
			preview := clipUTF8(string(data), capacity)
			page.Truncated = len(preview) < len(data)
			page.add(map[string]string{"kind": "readme", "path": name, "text": preview})
			break
		}
	}

	out, err := page.finish(p.walk(ctx, ".", 2, s.config.RespectGitignore, func(item entry) bool {
		return page.add(item)
	}))
	out.NextOffset = nil
	return out, err
}
