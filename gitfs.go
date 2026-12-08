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
	root             *os.File
	ctx              context.Context
	remaining        *int64
	directoryEntries *int
	packedRefsOnly   bool
}

func gitMetadata(name string) bool {
	if !validPath(name) {
		return false
	}

	switch name {
	case ".", "HEAD", "packed-refs", "index", "refs", "objects", "objects/pack", "shallow":
		return true
	}

	if strings.HasPrefix(name, "refs/") {
		return true
	}

	if strings.HasPrefix(name, "objects/pack/") {
		base := strings.TrimPrefix(name, "objects/pack/pack-")
		id, ext, ok := strings.Cut(base, ".")
		return ok && lowerOID(id, 40) && (ext == "pack" || ext == "idx")
	}

	dir, id, ok := strings.Cut(strings.TrimPrefix(name, "objects/"), "/")
	return strings.HasPrefix(name, "objects/") && lowerOID(dir, 2) && (!ok || lowerOID(id, 38))
}

func lowerOID(value string, length int) bool {
	return len(value) == length && strings.IndexFunc(value, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f')
	}) == -1
}

func (g gitFS) Open(name string) (billy.File, error) {
	return g.OpenFile(name, os.O_RDONLY, 0)
}

func (g gitFS) OpenFile(name string, flags int, _ os.FileMode) (billy.File, error) {
	if flags != os.O_RDONLY {
		return nil, billy.ErrReadOnly
	}

	input, err := g.inputFile(name)
	if err != nil {
		return nil, err
	}

	return input, nil
}

func (g gitFS) inputFile(name string) (gitInput, error) {
	file, info, err := g.open(name, false)
	if err != nil {
		return gitInput{}, err
	}

	if !info.Mode().IsRegular() {
		_ = file.Close()
		return gitInput{}, errGitFormat
	}

	return g.input(file, info), nil
}

func (g gitFS) input(file *os.File, info fs.FileInfo) gitInput {
	reader := gitReadFile{file, g.ctx}
	return gitInput{
		File: reader, info: info, remaining: g.remaining,
		section: io.NewSectionReader(reader, 0, info.Size()),
	}
}

func (g gitFS) open(name string, dir bool) (*os.File, fs.FileInfo, error) {
	if err := g.ctx.Err(); err != nil {
		return nil, nil, err
	}

	if (g.packedRefsOnly && name != "packed-refs") || !gitMetadata(name) {
		return nil, nil, fs.ErrNotExist
	}

	file, info, err := openBelow(g.root, name, dir)
	if err != nil {
		return nil, nil, err
	}

	if !info.IsDir() && info.Size() > gitFileLimit(name) {
		_ = file.Close()
		return nil, nil, errGitLimit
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
	children, err := file.ReadDir(4097)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}

	if len(children) > 4096 || len(children) > *g.directoryEntries {
		return nil, errGitLimit
	}

	*g.directoryEntries -= len(children)

	items := make([]os.FileInfo, 0, len(children))
	for _, child := range children {
		if err := g.ctx.Err(); err != nil {
			return nil, err
		}

		info, err := g.Stat(path.Join(name, child.Name()))
		if err == nil {
			items = append(items, info)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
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

func gitFileLimit(name string) int64 {
	switch {
	case name == "index":
		return maxGitIndexBytes
	case name == "packed-refs":
		return 1 << 20
	case strings.HasPrefix(name, "objects/pack/") && strings.HasSuffix(name, ".pack"):
		return maxPackBytes
	case strings.HasPrefix(name, "objects/pack/") && strings.HasSuffix(name, ".idx"):
		return maxPackIndexBytes
	case strings.HasPrefix(name, "objects/"):
		return maxLooseBytes
	default:
		return maxPathBytes
	}
}

// gitInput limits readers to the size observed on the pinned descriptor and
// shares a compressed and metadata I/O budget across one Git operation.
type gitInput struct {
	billy.File
	info      fs.FileInfo
	section   *io.SectionReader
	remaining *int64
}

func (f gitInput) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f gitInput) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}

	if *f.remaining <= 0 {
		return 0, errGitLimit
	}

	n, err := f.section.Read(b[:min(len(b), int(*f.remaining))])
	*f.remaining -= int64(n)
	return n, err
}

func (f gitInput) ReadAt(b []byte, offset int64) (int, error) {
	if int64(len(b)) > *f.remaining {
		return 0, errGitLimit
	}

	n, err := f.section.ReadAt(b, offset)
	*f.remaining -= int64(n)
	return n, err
}

func (f gitInput) Seek(offset int64, whence int) (int64, error) {
	return f.section.Seek(offset, whence)
}
