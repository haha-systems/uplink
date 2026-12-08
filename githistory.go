package main

import (
	"errors"
	"io"
	"io/fs"
	"regexp"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

var fullHash = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

func (g *gitView) base(value string, unrestricted bool) (plumbing.Hash, error) {
	switch {
	case value == "" || value == "HEAD":
		return g.head, nil
	case fullHash.MatchString(value):
		id := plumbing.NewHash(value)
		if id.IsZero() {
			return plumbing.ZeroHash, requestError("invalid Git base")
		}

		if unrestricted {
			return id, nil
		}

		reachable, err := g.reachable(id)
		if err != nil {
			return plumbing.ZeroHash, err
		}

		if !reachable {
			return plumbing.ZeroHash, requestError("Git base is not reachable from an authorised reference")
		}

		return id, nil

	default:
		return g.namedBase(value, unrestricted)
	}
}

func (g *gitView) namedBase(value string, unrestricted bool) (plumbing.Hash, error) {
	if len(value) > 255 || !g.p.allowed(value) || strings.HasPrefix(value, "-") {
		return plumbing.ZeroHash, requestError("invalid Git base")
	}

	names := []string{"refs/heads/" + value, "refs/tags/" + value, "refs/remotes/" + value}
	if strings.HasPrefix(value, "refs/") {
		names = []string{value}
	}

	for _, name := range names {
		if !g.allowedRef(name, unrestricted) {
			continue
		}

		ref, err := g.reference(plumbing.ReferenceName(name))
		if errors.Is(err, plumbing.ErrReferenceNotFound) {
			continue
		}

		if err != nil {
			return plumbing.ZeroHash, err
		}

		ref, err = g.followRef(ref, !unrestricted)
		if err != nil {
			return plumbing.ZeroHash, err
		}

		return g.commitTarget(ref.Hash())
	}

	return plumbing.ZeroHash, requestError("Git base reference unavailable")
}

func (g *gitView) reference(name plumbing.ReferenceName) (*plumbing.Reference, error) {
	file, err := g.objects.fs.inputFile(name.String())
	if errors.Is(err, fs.ErrNotExist) && name != plumbing.HEAD {
		return g.packedRefs.Reference(name)
	}

	if err != nil {
		return nil, err
	}

	defer file.Close()
	data, err := readExactGit(g.ctx, file, int(file.info.Size()))
	if err != nil {
		return nil, err
	}

	value := strings.TrimSpace(string(data))
	if target, ok := strings.CutPrefix(value, "ref: "); ok {
		ref := plumbing.ReferenceName(target)
		if !strings.HasPrefix(target, "refs/") || ref.Validate() != nil {
			return nil, errGitFormat
		}

		return plumbing.NewSymbolicReference(name, ref), nil
	}

	if !fullHash.MatchString(value) || plumbing.NewHash(value).IsZero() {
		return nil, errGitFormat
	}

	return plumbing.NewHashReference(name, plumbing.NewHash(value)), nil
}

func (g *gitView) followRef(ref *plumbing.Reference, requireAllowed bool) (*plumbing.Reference, error) {
	for range 8 {
		if ref.Type() == plumbing.HashReference {
			return ref, nil
		}

		target := ref.Target()
		if target.Validate() != nil || !strings.HasPrefix(target.String(), "refs/") ||
			(requireAllowed && !g.allowedRef(target.String(), false)) {

			return nil, errGitFormat
		}

		next, err := g.reference(target)
		if err != nil {
			return nil, err
		}

		ref = next
	}

	return nil, errGitLimit
}

func (g *gitView) allowedRef(name string, unrestricted bool) bool {
	if len(name) > maxPathBytes || !strings.HasPrefix(name, "refs/") ||
		plumbing.ReferenceName(name).Validate() != nil || !g.p.allowed(name) {

		return false
	}

	for _, prefix := range []string{"refs/heads/", "refs/tags/", "refs/remotes/"} {
		if relative, ok := strings.CutPrefix(name, prefix); ok {
			return g.p.allowed(relative)
		}
	}

	return unrestricted
}

func (g *gitView) commitTarget(hash plumbing.Hash) (plumbing.Hash, error) {
	for range 8 {
		obj, err := g.objects.EncodedObject(plumbing.AnyObject, hash)
		if err != nil {
			return plumbing.ZeroHash, err
		}

		switch obj.Type() {
		case plumbing.CommitObject:
			return hash, nil
		case plumbing.TagObject:
			tag, err := object.DecodeTag(g.objects, obj)
			if err != nil {
				return plumbing.ZeroHash, err
			}

			hash = tag.Target

		default:
			return plumbing.ZeroHash, plumbing.ErrObjectNotFound
		}
	}

	return plumbing.ZeroHash, errGitLimit
}

func (g *gitView) reachable(id plumbing.Hash) (bool, error) {
	seen := make(map[plumbing.Hash]bool)
	match := func(commit *object.Commit) (bool, error) { return commit.Hash == id, nil }
	found, err := g.walkCommits([]plumbing.Hash{g.head}, seen, match)
	if found || err != nil {
		return found, err
	}

	iter, err := g.refs.IterReferences()
	if err != nil {
		return false, err
	}
	defer iter.Close()
	for {
		if err := g.ctx.Err(); err != nil {
			return false, err
		}

		ref, err := iter.Next()
		if errors.Is(err, io.EOF) {
			return false, nil
		}

		if err != nil {
			return false, err
		}

		if !g.allowedRef(ref.Name().String(), false) || ref.Type() != plumbing.HashReference || seen[ref.Hash()] {
			continue
		}

		base, err := g.commitTarget(ref.Hash())
		if errors.Is(err, plumbing.ErrObjectNotFound) {
			// A ref can point to a non-commit object.
			continue
		}

		if err != nil {
			return false, err
		}

		found, err := g.walkCommits([]plumbing.Hash{base}, seen, match)
		if found || err != nil {
			return found, err
		}
	}
}

func (g *gitView) walkCommits(roots []plumbing.Hash, seen map[plumbing.Hash]bool,
	visit func(*object.Commit) (bool, error),
) (bool, error) {
	stack := roots
	for len(stack) != 0 {
		if err := g.ctx.Err(); err != nil {
			return false, err
		}

		last := len(stack) - 1
		id := stack[last]
		stack = stack[:last]
		if id.IsZero() || seen[id] {
			continue
		}

		if len(seen) >= maxHistoryScan {
			return false, errGitLimit
		}

		seen[id] = true
		commit, err := object.GetCommit(g.objects, id)
		if err != nil {
			return false, err
		}

		done, err := visit(commit)
		if done || err != nil {
			return done, err
		}

		if len(stack)+len(commit.ParentHashes) > maxHistoryScan {
			return false, errGitLimit
		}

		for i := len(commit.ParentHashes) - 1; i >= 0; i-- {
			stack = append(stack, commit.ParentHashes[i])
		}
	}

	return false, nil
}
