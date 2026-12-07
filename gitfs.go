package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/go-git/go-billy/v5"
)

// gitFS gives the object reader only the metadata needed for local inspection.
type gitFS struct {
	root *os.File
	ctx  context.Context
}

func gitMetadata(name string) bool {
	if !validPath(name) {
		return false
	}

	switch name {
	case ".", "HEAD", "packed-refs", "index", "refs", "objects", "objects/pack", "shallow":
		return true
	}

	return strings.HasPrefix(name, "refs/") ||
		(strings.HasPrefix(name, "objects/") && !strings.HasPrefix(strings.ToLower(name), "objects/info"))
}

func (g gitFS) Open(name string) (billy.File, error) {
	return g.OpenFile(name, os.O_RDONLY, 0)
}

func (g gitFS) OpenFile(name string, flags int, _ os.FileMode) (billy.File, error) {
	if flags != os.O_RDONLY {
		return nil, billy.ErrReadOnly
	}

	file, _, err := g.open(name, false)
	if err != nil {
		return nil, err
	}

	return gitReadFile{file, g.ctx}, nil
}

func (g gitFS) open(name string, dir bool) (*os.File, fs.FileInfo, error) {
	if err := g.ctx.Err(); err != nil {
		return nil, nil, err
	}

	if !gitMetadata(name) {
		return nil, nil, fs.ErrNotExist
	}

	file, info, err := openBelow(g.root, name, dir)
	if err != nil {
		return nil, nil, err
	}

	// Permit large packs, which the reader seeks through, while bounding
	// index, reference and loose-object inputs.
	if !info.IsDir() && info.Size() > 32<<20 && !strings.HasSuffix(name, ".pack") {
		_ = file.Close()
		return nil, nil, errScan
	}

	return file, info, nil
}

func (g gitFS) Stat(name string) (os.FileInfo, error) {
	file, info, err := g.open(name, false)
	if err == nil {
		_ = file.Close()
	}

	return info, err
}

func (g gitFS) Lstat(name string) (os.FileInfo, error) { return g.Stat(name) }
func (g gitFS) ReadDir(name string) ([]os.FileInfo, error) {
	file, _, err := g.open(name, true)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	children, err := file.ReadDir(maxDirectoryEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}

	if len(children) > maxDirectoryEntries {
		return nil, errScan
	}

	items := make([]os.FileInfo, 0, len(children))
	for _, child := range children {
		if err := g.ctx.Err(); err != nil {
			return nil, err
		}

		info, err := g.Stat(path.Join(name, child.Name()))
		if err == nil {
			items = append(items, info)
		}
	}

	sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })
	return items, nil
}

func (gitFS) Join(parts ...string) string                 { return path.Join(parts...) }
func (gitFS) Root() string                                { return "." }
func (gitFS) Capabilities() billy.Capability              { return billy.ReadCapability | billy.SeekCapability }
func (gitFS) Chroot(string) (billy.Filesystem, error)     { return nil, billy.ErrNotSupported }
func (gitFS) Readlink(string) (string, error)             { return "", billy.ErrNotSupported }
func (gitFS) Create(string) (billy.File, error)           { return nil, billy.ErrReadOnly }
func (gitFS) TempFile(string, string) (billy.File, error) { return nil, billy.ErrReadOnly }
func (gitFS) Remove(string) error                         { return billy.ErrReadOnly }
func (gitFS) Rename(string, string) error                 { return billy.ErrReadOnly }
func (gitFS) MkdirAll(string, os.FileMode) error          { return billy.ErrReadOnly }
func (gitFS) Symlink(string, string) error                { return billy.ErrReadOnly }

type gitReadFile struct {
	*os.File
	ctx context.Context
}

func (f gitReadFile) Read(b []byte) (int, error) {
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}

	return f.File.Read(b)
}

func (f gitReadFile) ReadAt(b []byte, offset int64) (int, error) {
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}

	return f.File.ReadAt(b, offset)
}

func (gitReadFile) Write([]byte) (int, error) { return 0, billy.ErrReadOnly }
func (gitReadFile) Lock() error               { return billy.ErrReadOnly }
func (gitReadFile) Unlock() error             { return billy.ErrReadOnly }
func (gitReadFile) Truncate(int64) error      { return billy.ErrReadOnly }
