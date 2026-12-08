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
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/filesystem"
	"github.com/sergi/go-diff/diffmatchpatch"
)

const (
	maxGitPaths           = 100000
	maxDiffText           = 128 << 10
	maxHistoryScan        = 10000
	maxGitReadBytes       = 128 << 20
	maxGitVisitedPaths    = 500000
	maxGitMetadataEntries = 16384
)

var errGit = requestError("local Git repository unavailable or unsupported")

type gitView struct {
	p           *project
	ctx         context.Context
	refs        *filesystem.Storage
	packedRefs  *filesystem.Storage
	objects     *gitObjects
	pathsLeft   int
	workBuffer  []byte
	historyTree *object.Tree
	root        *os.File
	head        plumbing.Hash
	branch      string
}

func openGit(ctx context.Context, p *project) (*gitView, error) {
	root, _, err := openBelow(p.root, ".git", true)
	if err != nil {
		return nil, errGit
	}

	budget, entries := int64(maxGitReadBytes), maxGitMetadataEntries
	adapter := gitFS{root: root, ctx: ctx, remaining: &budget, directoryEntries: &entries}
	refs := filesystem.NewStorage(adapter, cache.NewObjectLRUDefault())
	packedAdapter := adapter
	packedAdapter.packedRefsOnly = true
	packedRefs := filesystem.NewStorage(packedAdapter, cache.NewObjectLRUDefault())
	objects := &gitObjects{
		fs: adapter, cache: cache.NewObjectLRU(4 << 20),
		inflated: maxInflatedGitBytes, blobLimit: maxDiffText,
	}
	g := &gitView{p: p, ctx: ctx, root: root, refs: refs, packedRefs: packedRefs, objects: objects, pathsLeft: maxGitVisitedPaths}
	head, err := g.reference(plumbing.HEAD)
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

	ref, err := g.followRef(head, false)
	if err == nil {
		g.head = ref.Hash()
	} else if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		g.close()
		return nil, errGit
	}

	return g, nil
}

func (g *gitView) close() {
	g.objects.close()
	_ = g.refs.Close()
	_ = g.packedRefs.Close()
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

	commit, err := object.GetCommit(g.objects, hash)
	if err != nil {
		return nil, err
	}

	tree, err := commit.Tree()
	if err != nil {
		return nil, err
	}

	budget, pathBytes := maxGitPaths, maxGitPathBytes
	err = g.collectTree(tree, ".", items, &budget, &pathBytes)
	return items, err
}

func (g *gitView) collectTree(tree *object.Tree, dir string, items map[string]gitItem, budget, pathBytes *int) error {
	for _, entry := range tree.Entries {
		if err := g.ctx.Err(); err != nil {
			return err
		}

		*budget--
		g.pathsLeft--
		if *budget < 0 || g.pathsLeft < 0 {
			return errScan
		}

		if !validPath(entry.Name) || entry.Name == "." || strings.Contains(entry.Name, "/") {
			continue
		}

		name := path.Join(dir, entry.Name)
		*pathBytes -= len(name)
		if *pathBytes < 0 {
			return errGitLimit
		}

		if !g.p.allowed(name) {
			continue
		}

		if entry.Mode == filemode.Dir {
			subtree, err := object.GetTree(g.objects, entry.Hash)
			if err != nil {
				return err
			}

			if err := g.collectTree(subtree, name, items, budget, pathBytes); err != nil {
				return err
			}
		} else if regularGitMode(entry.Mode) {
			items[name] = gitItem{hash: entry.Hash, mode: entry.Mode}
		}
	}

	return nil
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
	if g.workBuffer == nil {
		g.workBuffer = make([]byte, 32<<10)
	}

	n, err := io.CopyBuffer(hasher, g.objects.fs.input(f, info), g.workBuffer)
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

func (s *snapshot) status(g *gitView, scope string, visit func(statusRow) bool, unavailable func()) error {
	head, err := g.tree(g.head)
	if err != nil {
		return err
	}

	index, err := g.index()
	if err != nil {
		return err
	}

	if err := s.statusTracked(g, scope, head, index, visit); err != nil {
		return err
	}

	return s.statusUntracked(g, scope, index, visit, unavailable)
}

func (s *snapshot) statusTracked(g *gitView, scope string, head, index map[string]gitItem, visit func(statusRow) bool) error {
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

	return nil
}

func (s *snapshot) statusUntracked(g *gitView, scope string, index map[string]gitItem, visit func(statusRow) bool,
	unavailable func(),
) error {
	start := "."
	if scope != "" && scope != "." {
		f, info, err := openBelow(g.p.root, scope, false)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) && unavailable != nil {
				unavailable()
			}

			return g.ctx.Err()
		}

		_ = f.Close()
		if info.IsDir() {
			start = scope
		}
	}

	opts := walkOptions{
		ignore: s.config.RespectGitignore, unavailable: unavailable,
		skipFile: func(name string) bool {
			_, tracked := index[name]
			return tracked || !under(name, scope)
		},
	}
	return g.p.walkWith(g.ctx, start, maxTreeDepth, opts, func(item entry) bool {
		return item.Kind != "file" || visit(statusRow{Path: item.Path, Unstaged: "untracked"})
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
	err = s.status(g, in.Path, func(row statusRow) bool {
		added := page.add(row)
		if added && (row.Unstaged == "unavailable" || row.Staged == "unavailable") {
			page.markIncomplete("Some Git working tree data is unavailable.")
		}

		return added
	}, page.unavailableEntry)
	return page.finishGit(err)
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

	blob, err := object.GetBlob(g.objects, item.hash)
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

	page := s.page(in.Offset, in.Limit, nil)
	g, err := openGit(ctx, p)
	if err != nil {
		return result{}, err
	}
	defer g.close()
	g.objects.blobLimit = min(s.config.MaxFileBytes, maxDiffText)
	index, err := g.index()
	if err != nil {
		return page.finishGit(err)
	}

	before := index
	if in.Staged || in.Base != "" {
		base, err := g.base(in.Base, s.config.Projects[in.Project].AllowUnreachableGitHistory)
		if err != nil {
			return result{}, err
		}

		before, err = g.tree(base)
		if err != nil {
			return page.finishGit(err)
		}
	}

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
		page.markIncomplete("Some Git text edits are unavailable.")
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
		if afterErr == nil && plumbing.ComputeHash(plumbing.BlobObject, after) != next.hash {
			afterErr = errGitFormat
		}
	}

	if beforeErr != nil || afterErr != nil {
		page.markIncomplete("Some Git text edits are unavailable.")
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

	page := s.page(in.Offset, in.Limit, nil)
	g, err := openGit(ctx, p)
	if err != nil {
		return result{}, err
	}
	defer g.close()
	if g.head.IsZero() {
		return page.result, nil
	}

	done, err := g.walkCommits([]plumbing.Hash{g.head}, make(map[plumbing.Hash]bool),
		func(commit *object.Commit) (bool, error) {
			visible, err := g.visibleCommit(commit, in.Path)
			if err != nil {
				return false, err
			}

			return visible && !page.add(map[string]any{
				"commit": commit.Hash.String(), "committed_at": commit.Committer.When.UTC(),
			}), nil
		})
	if done {
		return page.result, nil
	}

	return page.finishGit(err)
}

func (p *page) finishGit(err error) (result, error) {
	switch {
	case err == nil, errors.Is(err, errPageFull), errors.Is(err, errScan):
		return p.finish(err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return result{}, err
	case errors.Is(err, errGitLimit):
		p.markIncomplete("Git inspection exceeded a resource limit.")
	default:
		p.markIncomplete("Git data is unavailable, malformed or unsupported.")
	}

	p.Truncated = true
	return p.finish(nil)
}

func (s *snapshot) projectContext(ctx context.Context, in projectArgs) (result, error) {
	p, err := s.project(in.Project)
	if err != nil {
		return result{}, err
	}

	meta := map[string]any{"project": p.name, "description": p.description}
	gitIncomplete := false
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
			case "unavailable":
				gitIncomplete = true
			case "untracked":
				counts["untracked"]++
			case "":
			default:
				counts["unstaged"]++
			}

			return true
		}, func() { gitIncomplete = true })
		if err == nil && !gitIncomplete {
			meta["working_tree"] = counts
		} else {
			gitIncomplete = true
			meta["working_tree_note"] = "Unable to complete working tree scan."
		}
	} else {
		gitIncomplete = true
		meta["working_tree_note"] = "Git repository data is unavailable or unsupported."
	}

	page := s.page(0, s.config.MaxSearchResults, meta)
	if gitIncomplete {
		page.markIncomplete("Git working tree summary is incomplete or unavailable.")
	}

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

	opts := walkOptions{ignore: s.config.RespectGitignore, unavailable: page.unavailableEntry}
	out, err := page.finish(p.walkWith(ctx, ".", 2, opts, func(item entry) bool { return page.add(item) }))
	out.NextOffset = nil
	return out, err
}
