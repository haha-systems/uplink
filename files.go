package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/go-git/go-git/v5/plumbing/format/gitignore"
	"golang.org/x/sys/unix"
	"golang.org/x/text/unicode/norm"
)

var (
	errPath = requestError("invalid, excluded or unavailable project path")
	errFile = requestError("file must be regular UTF-8 text within the configured size limit")
	errScan = errors.New("directory scan limit reached")
)

const (
	maxPathBytes        = 4096
	maxTreeDepth        = 64
	maxDirectoryEntries = 50000
)

type project struct {
	name        string
	description string
	root        *os.File
	exclude     []string
}

func validPath(name string) bool {
	return len(name) <= maxPathBytes && utf8.ValidString(name) && fs.ValidPath(name) &&
		!strings.Contains(name, "\\") && strings.IndexFunc(name, unicode.IsControl) < 0 &&
		strings.Count(name, "/") < maxTreeDepth
}

// openBelow resolves the whole path from a pinned directory handle. The
// platform open refuses symlinks at every component in the kernel.
func openBelow(root *os.File, name string, directory bool) (*os.File, fs.FileInfo, error) {
	if !validPath(name) {
		return nil, nil, errPath
	}

	handle, err := root.SyscallConn()
	if err != nil {
		return nil, nil, err
	}

	var fd int
	var openErr error
	err = handle.Control(func(dirfd uintptr) {
		fd, openErr = openChecked(int(dirfd), name, directory)
	})
	if err != nil {
		return nil, nil, err
	}

	if openErr != nil {
		return nil, nil, openErr
	}

	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() && (!info.Mode().IsRegular() || !ok || stat.Nlink != 1) {
		_ = file.Close()
		return nil, nil, errPath
	}

	return file, info, nil
}

func openChecked(dirfd int, name string, directory bool) (int, error) {
	var before unix.Stat_t
	if err := inspectAt(dirfd, name, &before); err != nil {
		return -1, err
	}

	mode := before.Mode & unix.S_IFMT
	if mode != unix.S_IFDIR && mode != unix.S_IFREG {
		return -1, errPath
	}

	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK | unix.O_NOCTTY
	if directory {
		flags |= unix.O_DIRECTORY
	}

	fd, err := containedOpen(dirfd, name, flags)
	if err != nil {
		return -1, err
	}

	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil ||
		opened.Dev != before.Dev || opened.Ino != before.Ino || opened.Mode&unix.S_IFMT != mode {

		_ = unix.Close(fd)
		return -1, errPath
	}

	return fd, nil
}

func openProjectRoot(name string) (*os.File, error) {
	anchor, err := os.OpenRoot("/")
	if err != nil {
		return nil, err
	}
	defer anchor.Close()
	base, err := anchor.Open(".")
	if err != nil {
		return nil, err
	}
	defer base.Close()
	file, _, err := openBelow(base, strings.TrimPrefix(filepath.ToSlash(name), "/"), true)
	return file, err
}

func normalized(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}

		return unicode.ToLower(r)
	}, norm.NFKC.String(name))
}

var defaultExcludes = strings.Fields(`
	.git .hg .svn .jj .env .env.* *.env *.env.* .envrc .netrc _netrc .npmrc .pypirc
	.ssh .gnupg .aws .azure .kube .docker **/.config/gcloud .git-credentials .gitconfig
	.npm-token .authinfo .authinfo.gpg .bundle .gem/credentials **/.gem/credentials
	*.kubeconfig .terraformrc .terraform.d .pgpass .my.cnf .s3cfg .boto
	.gitmodules .git-crypt .vault-token .secrets secrets credentials
	*credential* *secret* *private*key* id_rsa* id_dsa* id_ecdsa* id_ed25519*
	*.pem *.key *.p12 *.pfx *.jks *.kdbx *.keystore *.tfstate* *.tfvars*
	kubeconfig service-account*.json .htpasswd audit.jsonl
`)

func globMatch(pattern, name string) bool {
	if !strings.Contains(pattern, "/") {
		name = path.Base(name)
	}

	return doublestar.MatchUnvalidated(pattern, name)
}

func (p *project) allowed(name string) bool {
	if !validPath(name) {
		return false
	}

	for prefix := normalized(name); prefix != "."; prefix = path.Dir(prefix) {
		for _, patterns := range [][]string{defaultExcludes, p.exclude} {
			for _, pattern := range patterns {
				if globMatch(pattern, prefix) {
					return false
				}
			}
		}
	}

	return true
}

func readText(ctx context.Context, root *os.File, name string, limit int64) ([]byte, fs.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	file, info, err := openBelow(root, name, false)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, info, errFile
	}

	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, info, err
	}

	if int64(len(data)) > limit || !utf8.Valid(data) || bytes.Contains(data, []byte{0}) {
		return nil, info, errFile
	}

	return data, info, ctx.Err()
}

func textLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}

	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

type entry struct {
	Project  string    `json:"project"`
	Path     string    `json:"path"`
	Kind     string    `json:"kind"`
	Size     int64     `json:"size_bytes,omitempty"`
	Modified time.Time `json:"modified_at,omitzero"`
}

func (p *project) ignoreRules(ctx context.Context, dir string, inherited []gitignore.Pattern) ([]gitignore.Pattern, error) {
	name := path.Join(dir, ".gitignore")
	if !p.allowed(name) {
		return inherited, nil
	}

	data, _, err := readText(ctx, p.root, name, 256<<10)
	if errors.Is(err, fs.ErrNotExist) {
		return inherited, nil
	}

	if err != nil {
		return nil, err
	}

	var domain []string
	if dir != "." {
		domain = strings.Split(dir, "/")
	}

	rules := append([]gitignore.Pattern(nil), inherited...)
	for _, line := range textLines(data) {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "#") {
			rules = append(rules, gitignore.ParsePattern(line, domain))
		}
	}

	return rules, nil
}

func (p *project) walk(ctx context.Context, start string, depth int, ignore bool, visit func(entry) bool) error {
	if !p.allowed(start) {
		return errPath
	}

	var inherited []gitignore.Pattern
	if ignore && start != "." {
		dir := "."
		parts := strings.Split(start, "/")
		for _, part := range parts {
			var err error
			inherited, err = p.ignoreRules(ctx, dir, inherited)
			if err != nil {
				return err
			}

			dir = path.Join(dir, part)
			if gitignore.NewMatcher(inherited).Match(strings.Split(dir, "/"), true) {
				return nil
			}
		}
	}

	return p.walkDir(ctx, start, depth, ignore, inherited, visit)
}

func (p *project) walkDir(ctx context.Context, dir string, depth int, ignore bool, rules []gitignore.Pattern, visit func(entry) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	file, _, err := openBelow(p.root, dir, true)
	if err != nil {
		return err
	}

	children, err := file.ReadDir(maxDirectoryEntries + 1)
	_ = file.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}

	if len(children) > maxDirectoryEntries {
		return errScan
	}

	if ignore {
		rules, err = p.ignoreRules(ctx, dir, rules)
		if err != nil {
			return err
		}
	}

	sort.Slice(children, func(i, j int) bool { return children[i].Name() < children[j].Name() })
	matcher := gitignore.NewMatcher(rules)
	for _, child := range children {
		if err := ctx.Err(); err != nil {
			return err
		}

		name := path.Join(dir, child.Name())
		if !p.allowed(name) || matcher.Match(strings.Split(name, "/"), child.IsDir()) {
			continue
		}

		childFile, info, err := openBelow(p.root, name, child.IsDir())
		if err != nil {
			continue
		}

		_ = childFile.Close()
		item := entry{Project: p.name, Path: name, Kind: "file", Size: info.Size(), Modified: info.ModTime()}
		if info.IsDir() {
			item = entry{Project: p.name, Path: name, Kind: "directory"}
		}

		if !visit(item) {
			return errPageFull
		}

		if info.IsDir() && depth > 1 && strings.Count(name, "/")+1 < maxTreeDepth {
			if err := p.walkDir(ctx, name, depth-1, ignore, rules, visit); err != nil {
				return err
			}
		}
	}

	return nil
}
