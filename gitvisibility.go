package main

import (
	"path"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func (g *gitView) visibleCommit(commit *object.Commit, scope string) (bool, error) {
	if commit.TreeHash.IsZero() {
		return false, errGitFormat
	}

	before := plumbing.ZeroHash
	if len(commit.ParentHashes) != 0 {
		parent, err := object.GetCommit(g.objects, commit.ParentHashes[0])
		if err != nil {
			return false, err
		}

		before = parent.TreeHash
	}

	budget := treeVisibility{paths: maxGitPaths, bytes: maxGitPathBytes, scope: scope}
	return g.changedTree(before, commit.TreeHash, ".", &budget)
}

type treeVisibility struct {
	paths int
	bytes int
	scope string
}

func (g *gitView) changedTree(before, after plumbing.Hash, dir string, budget *treeVisibility) (bool, error) {
	if err := g.ctx.Err(); err != nil {
		return false, err
	}

	if before == after {
		return false, nil
	}

	current, err := g.treeEntries(after)
	if err != nil {
		return false, err
	}

	old, err := g.treeEntries(before)
	if err != nil {
		return false, err
	}

	// Git usually preserves sibling positions for in-place edits. Compare
	// that common prefix directly, then match the rest by name.
	for len(old) != 0 && len(current) != 0 && old[0].Name == current[0].Name {
		changed, err := g.changedEntry(old[0], current[0], dir, budget)
		if changed || err != nil {
			return changed, err
		}

		old, current = old[1:], current[1:]
	}

	return g.changedSiblings(old, current, dir, budget)
}

func (g *gitView) changedSiblings(old, current []object.TreeEntry, dir string, budget *treeVisibility) (bool, error) {
	if len(old) > budget.paths || len(current) > budget.paths {
		return false, errGitLimit
	}

	prior := make(map[string]object.TreeEntry, len(old))
	for _, entry := range old {
		if err := g.ctx.Err(); err != nil {
			return false, err
		}

		prior[entry.Name] = entry
	}

	for _, entry := range current {
		previous := prior[entry.Name]
		delete(prior, entry.Name)
		changed, err := g.changedEntry(previous, entry, dir, budget)
		if changed || err != nil {
			return changed, err
		}
	}

	for _, entry := range prior {
		changed, err := g.changedEntry(entry, object.TreeEntry{}, dir, budget)
		if changed || err != nil {
			return changed, err
		}
	}

	return false, nil
}

func (g *gitView) treeEntries(id plumbing.Hash) ([]object.TreeEntry, error) {
	if id.IsZero() {
		return nil, nil
	}

	// In a linear history, this comparison's first-parent tree is the
	// next commit's current tree. Keep one validated decode per request.
	if g.historyTree != nil && g.historyTree.Hash == id {
		return g.historyTree.Entries, nil
	}

	tree, err := object.GetTree(g.objects, id)
	if err != nil {
		return nil, err
	}

	g.historyTree = tree
	return tree.Entries, nil
}

func (g *gitView) changedEntry(old, current object.TreeEntry, dir string, budget *treeVisibility) (bool, error) {
	if err := g.ctx.Err(); err != nil {
		return false, err
	}

	base := current.Name
	if base == "" {
		base = old.Name
	}

	g.pathsLeft--
	budget.paths--
	budget.bytes -= len(dir) + len(base) + 1
	if g.pathsLeft < 0 || budget.paths < 0 || budget.bytes < 0 {
		return false, errGitLimit
	}

	if old == current || base == "." || strings.Contains(base, "/") || !validPath(base) {
		return false, nil
	}

	name := path.Join(dir, base)
	if !g.p.allowed(name) {
		return false, nil
	}

	if under(name, budget.scope) && (regularGitMode(old.Mode) || regularGitMode(current.Mode)) {
		return true, nil
	}

	if !under(name, budget.scope) && !under(budget.scope, name) {
		return false, nil
	}

	return g.changedTree(directoryID(old), directoryID(current), name, budget)
}

func directoryID(entry object.TreeEntry) plumbing.Hash {
	if entry.Mode == filemode.Dir {
		return entry.Hash
	}

	return plumbing.ZeroHash
}
