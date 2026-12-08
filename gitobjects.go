package main

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"path"
	"strconv"
	"strings"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/idxfile"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

const (
	maxGitPacks         = 32
	maxPackBytes        = 512 << 20
	maxPackIndexBytes   = 8 << 20
	maxLooseBytes       = 3 << 20
	maxCommitBytes      = 256 << 10
	maxTreeBytes        = 2 << 20
	maxInflatedGitBytes = 64 << 20
	maxDeltaBytes       = 512 << 10
	maxDeltaDepth       = 32
	maxCommitParents    = 128
	packHeaderBytes     = 12
	gitHashBytes        = 20
)

var (
	errGitLimit  = requestError("Git inspection exceeded a resource limit")
	errGitFormat = requestError("Git metadata or object is invalid or unsupported")
)

type gitObjects struct {
	fs          gitFS
	cache       cache.Object
	packs       []gitPack
	loadedPacks bool
	packErr     error
	inflated    int64
	blobLimit   int64
}

type gitPack struct {
	file   billy.File
	extent int64
	index  *idxfile.MemoryIndex
}

func (g *gitObjects) close() {
	for _, pack := range g.packs {
		_ = pack.file.Close()
	}
}

func (g *gitObjects) EncodedObject(kind plumbing.ObjectType, id plumbing.Hash) (plumbing.EncodedObject, error) {
	return g.object(kind, id, 0)
}

func (g *gitObjects) object(kind plumbing.ObjectType, id plumbing.Hash, depth int) (plumbing.EncodedObject, error) {
	if err := g.fs.ctx.Err(); err != nil {
		return nil, err
	}

	if depth > maxDeltaDepth {
		return nil, errGitLimit
	}

	if obj, ok := g.cache.Get(id); ok {
		if kind != plumbing.AnyObject && kind != obj.Type() {
			return nil, plumbing.ErrObjectNotFound
		}

		return obj, g.reserve(kind, obj.Type(), obj.Size())
	}

	typ, data, err := g.looseObject(kind, id)
	if errors.Is(err, fs.ErrNotExist) {
		typ, data, err = g.packedObject(kind, id, depth)
	}

	if err != nil {
		return nil, err
	}

	if typ == plumbing.CommitObject {
		header, _, _ := bytes.Cut(data, []byte("\n\n"))
		if bytes.Count(header, []byte("\nparent ")) > maxCommitParents {
			return nil, errGitLimit
		}
	}

	obj := &plumbing.MemoryObject{}
	obj.SetType(typ)
	_, _ = obj.Write(data)
	if obj.Hash() != id {
		return nil, errGitFormat
	}

	g.cache.Put(obj)
	return obj, g.fs.ctx.Err()
}

func (g *gitObjects) looseObject(kind plumbing.ObjectType, id plumbing.Hash) (plumbing.ObjectType, []byte, error) {
	name := id.String()
	file, err := g.fs.Open("objects/" + name[:2] + "/" + name[2:])
	if err != nil {
		return 0, nil, err
	}
	defer file.Close()
	z, err := zlib.NewReader(file)
	if err != nil {
		return 0, nil, err
	}
	defer z.Close()
	in := bufio.NewReaderSize(z, 64)
	header, err := in.ReadSlice(0)
	if err != nil {
		return 0, nil, errGitFormat
	}

	name, sizeText, ok := strings.Cut(string(header[:len(header)-1]), " ")
	typ, typeErr := plumbing.ParseObjectType(name)
	size, sizeErr := strconv.ParseInt(sizeText, 10, 64)
	if !ok || typeErr != nil || sizeErr != nil || strconv.FormatInt(size, 10) != sizeText ||
		typ == plumbing.OFSDeltaObject || typ == plumbing.REFDeltaObject {

		return 0, nil, errGitFormat
	}

	data, err := g.inflate(in, kind, typ, size)
	return typ, data, err
}

func (g *gitObjects) reserve(kind, typ plumbing.ObjectType, size int64) error {
	limit := int64(maxTreeBytes)
	switch typ {
	case plumbing.CommitObject, plumbing.TagObject:
		limit = maxCommitBytes
	case plumbing.BlobObject:
		limit = g.blobLimit
	case plumbing.TreeObject:
	case plumbing.OFSDeltaObject, plumbing.REFDeltaObject:
		limit = maxDeltaBytes
	default:
		return errGitFormat
	}

	if kind != plumbing.AnyObject && typ != kind && typ != plumbing.OFSDeltaObject && typ != plumbing.REFDeltaObject {
		return plumbing.ErrObjectNotFound
	}

	if size < 0 || size > limit || size > g.inflated {
		return errGitLimit
	}

	g.inflated -= size
	return g.fs.ctx.Err()
}

func (g *gitObjects) inflate(r io.Reader, kind, typ plumbing.ObjectType, size int64) ([]byte, error) {
	if err := g.reserve(kind, typ, size); err != nil {
		return nil, err
	}

	return readExactGit(g.fs.ctx, r, int(size))
}

func readExactGit(ctx context.Context, r io.Reader, size int) ([]byte, error) {
	data := make([]byte, size)
	for pos := 0; pos < len(data); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		n, err := io.ReadFull(r, data[pos:min(len(data), pos+(32<<10))])
		if err != nil {
			return nil, err
		}

		pos += n
	}

	var tail [1]byte
	if n, err := io.ReadFull(r, tail[:]); n != 0 || !errors.Is(err, io.EOF) {
		return nil, errGitFormat
	}

	return data, ctx.Err()
}

func (g *gitObjects) packedObject(kind plumbing.ObjectType, id plumbing.Hash, depth int) (plumbing.ObjectType, []byte, error) {
	if !g.loadedPacks {
		g.loadedPacks = true
		g.packErr = g.loadPacks()
	}

	if g.packErr != nil {
		return 0, nil, g.packErr
	}

	for i := range g.packs {
		pack := &g.packs[i]
		offset, err := pack.index.FindOffset(id)
		if errors.Is(err, plumbing.ErrObjectNotFound) {
			continue
		}

		if err != nil {
			return 0, nil, err
		}

		return g.packObject(pack, kind, offset, depth)
	}

	return 0, nil, plumbing.ErrObjectNotFound
}

func (g *gitObjects) packObject(pack *gitPack, kind plumbing.ObjectType, offset int64, depth int) (plumbing.ObjectType, []byte, error) {
	if depth > maxDeltaDepth {
		return 0, nil, errGitLimit
	}

	if offset < packHeaderBytes || offset >= pack.extent {
		return 0, nil, errGitFormat
	}

	// The scanner only sees the pinned descriptor, excluding its trailer.
	section := io.NewSectionReader(pack.file, 0, min(pack.extent, offset+maxLooseBytes))
	scan := packfile.NewScanner(section)
	header, err := scan.SeekObjectHeader(offset)
	if err != nil {
		return 0, nil, err
	}

	if err := g.reserve(kind, header.Type, header.Length); err != nil {
		return 0, nil, err
	}

	r, err := scan.ReadObject()
	if err != nil {
		return 0, nil, err
	}

	data, err := readExactGit(g.fs.ctx, r, int(header.Length))
	_ = r.Close()
	if err != nil {
		return 0, nil, err
	}

	switch header.Type {
	case plumbing.OFSDeltaObject, plumbing.REFDeltaObject:
		return g.applyDelta(pack, kind, header, data, depth)
	default:
		return header.Type, data, nil
	}
}

func (g *gitObjects) applyDelta(pack *gitPack, kind plumbing.ObjectType, header *packfile.ObjectHeader, data []byte, depth int) (plumbing.ObjectType, []byte, error) {
	baseSize, n := binary.Uvarint(data)
	if n <= 0 {
		return 0, nil, errGitFormat
	}

	targetSize, n := binary.Uvarint(data[n:])
	if n <= 0 {
		return 0, nil, errGitFormat
	}

	limitType := kind
	if limitType == plumbing.AnyObject {
		limitType = plumbing.TreeObject
	}

	// Apply the target bound before resolving the base or invoking go-git.
	if err := g.reserve(kind, limitType, int64(targetSize)); err != nil {
		return 0, nil, err
	}

	if baseSize > maxTreeBytes || depth == maxDeltaDepth {
		return 0, nil, errGitLimit
	}

	typ, base, err := g.deltaBase(pack, kind, header, depth+1)
	if err != nil {
		return 0, nil, err
	}

	if uint64(len(base)) != baseSize {
		return 0, nil, errGitFormat
	}

	// AnyObject is used for tag peeling. Enforce the actual type's limit too.
	if kind == plumbing.AnyObject {
		g.inflated += int64(targetSize)
		if err := g.reserve(kind, typ, int64(targetSize)); err != nil {
			return 0, nil, err
		}
	}

	if err := g.fs.ctx.Err(); err != nil {
		return 0, nil, err
	}

	if len(base) == 0 {
		// go-git's PatchDelta rejects an empty base. Use its object API for
		// this valid case without a streaming delta goroutine.
		src, dst := &plumbing.MemoryObject{}, &plumbing.MemoryObject{}
		if err := packfile.ApplyDelta(dst, src, data); err != nil {
			return 0, nil, err
		}

		r, _ := dst.Reader()
		defer r.Close()
		out, err := readExactGit(g.fs.ctx, r, int(targetSize))
		return typ, out, err
	}

	out, err := packfile.PatchDelta(base, data)
	if err != nil {
		return 0, nil, err
	}

	return typ, out, g.fs.ctx.Err()
}

func (g *gitObjects) deltaBase(pack *gitPack, kind plumbing.ObjectType, header *packfile.ObjectHeader, depth int) (plumbing.ObjectType, []byte, error) {
	if header.Type == plumbing.OFSDeltaObject {
		return g.packObject(pack, kind, header.OffsetReference, depth)
	}

	base, err := g.object(kind, header.Reference, depth)
	if err != nil {
		return 0, nil, err
	}

	r, err := base.Reader()
	if err != nil {
		return 0, nil, err
	}
	defer r.Close()
	data, err := readExactGit(g.fs.ctx, r, int(base.Size()))
	return base.Type(), data, err
}

func (g *gitObjects) loadPacks() error {
	dir, _, err := g.fs.open("objects/pack", true)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	defer dir.Close()
	files, err := dir.ReadDir(maxGitPacks*8 + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}

	if len(files) > maxGitPacks*8 {
		return errGitLimit
	}

	budget := int64(maxPackIndexBytes)
	for _, file := range files {
		base, ok := strings.CutSuffix(file.Name(), ".idx")
		if !ok || !strings.HasPrefix(base, "pack-") || !lowerOID(base[5:], 40) {
			continue
		}

		if len(g.packs) == maxGitPacks {
			return errGitLimit
		}

		pack, err := g.openPack(path.Join("objects/pack", base), &budget)
		if err != nil {
			return err
		}

		g.packs = append(g.packs, pack)
	}

	return nil
}

func (g *gitObjects) openPack(name string, budget *int64) (gitPack, error) {
	idxFile, err := g.fs.inputFile(name + ".idx")
	if err != nil {
		return gitPack{}, err
	}
	defer idxFile.Close()
	if idxFile.info.Size() > *budget {
		return gitPack{}, errGitLimit
	}

	*budget -= idxFile.info.Size()
	idx := idxfile.NewMemoryIndex()
	if err := idxfile.NewDecoder(idxFile).Decode(idx); err != nil {
		return gitPack{}, err
	}

	file, err := g.fs.inputFile(name + ".pack")
	if err != nil {
		return gitPack{}, err
	}

	pack, err := validatePack(file, idx)
	if err != nil {
		_ = file.Close()
	}

	return pack, err
}

func validatePack(file gitInput, idx *idxfile.MemoryIndex) (gitPack, error) {
	extent := file.info.Size() - gitHashBytes
	if extent < packHeaderBytes {
		return gitPack{}, errGitFormat
	}

	count, _ := idx.Count()
	_, entries, err := packfile.NewScanner(file).Header()
	if err != nil || int64(entries) != count {
		return gitPack{}, errGitFormat
	}

	var checksum plumbing.Hash
	if _, err := file.ReadAt(checksum[:], extent); err != nil || checksum != idx.PackfileChecksum {
		return gitPack{}, errGitFormat
	}

	return gitPack{file: file, extent: extent, index: idx}, nil
}

func (*gitObjects) NewEncodedObject() plumbing.EncodedObject { return &plumbing.MemoryObject{} }
func (*gitObjects) SetEncodedObject(plumbing.EncodedObject) (plumbing.Hash, error) {
	return plumbing.ZeroHash, billy.ErrReadOnly
}

func (*gitObjects) IterEncodedObjects(plumbing.ObjectType) (storer.EncodedObjectIter, error) {
	return nil, billy.ErrNotSupported
}
func (*gitObjects) HasEncodedObject(plumbing.Hash) error           { return billy.ErrNotSupported }
func (*gitObjects) EncodedObjectSize(plumbing.Hash) (int64, error) { return 0, billy.ErrNotSupported }
func (*gitObjects) AddAlternate(string) error                      { return billy.ErrReadOnly }
