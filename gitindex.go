package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/hash"
)

const (
	maxGitIndexBytes = 16 << 20
	maxGitPathBytes  = 8 << 20
	indexEntryHeader = 62
	indexExtended    = 0x4000
	indexNameMask    = 0x0fff
)

func (g *gitView) index() (map[string]gitItem, error) {
	file, err := g.objects.fs.inputFile("index")
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]gitItem{}, nil
	}

	if err != nil {
		return nil, err
	}

	defer file.Close()
	size := file.info.Size()
	var header [12]byte
	if _, err := file.ReadAt(header[:], 0); err != nil {
		return nil, err
	}

	if _, _, err := indexHeader(header[:], size); err != nil {
		return nil, err
	}

	data, err := readExactGit(g.ctx, file, int(size))
	if err != nil {
		return nil, err
	}

	return decodeGitIndex(g.ctx, data, g.p.allowed)
}

func indexHeader(header []byte, size int64) (uint32, uint32, error) {
	if len(header) < 12 || size < 12+gitHashBytes || string(header[:4]) != "DIRC" {
		return 0, 0, errGitFormat
	}

	version := binary.BigEndian.Uint32(header[4:8])
	count := binary.BigEndian.Uint32(header[8:12])
	if version < 2 || version > 4 || int64(count)*indexEntryHeader > size-12-gitHashBytes {
		return 0, 0, errGitFormat
	}

	if count > maxGitPaths || size > maxGitIndexBytes {
		return 0, 0, errGitLimit
	}

	return version, count, nil
}

func decodeGitIndex(ctx context.Context, data []byte, allowed func(string) bool) (map[string]gitItem, error) {
	version, count, err := indexHeader(data, int64(len(data)))
	if err != nil {
		return nil, err
	}

	payload, checksum := data[:len(data)-gitHashBytes], data[len(data)-gitHashBytes:]
	h := hash.New(hash.CryptoType)
	_, _ = h.Write(payload)
	if !bytes.Equal(h.Sum(nil), checksum) {
		return nil, errGitFormat
	}

	body := payload[12:]
	items := make(map[string]gitItem)
	previous := ""
	remaining := maxGitPathBytes
	for range count {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		name, item, length, err := readIndexEntry(body, version, previous)
		if err != nil {
			return nil, err
		}

		remaining -= len(name)
		if remaining < 0 {
			return nil, errGitLimit
		}

		body, previous = body[length:], name
		if allowed(name) && name != "." && regularGitMode(item.mode) {
			items[name] = item
		}
	}

	return items, skipIndexExtensions(ctx, body)
}

func readIndexEntry(body []byte, version uint32, previous string) (string, gitItem, int, error) {
	if len(body) < indexEntryHeader {
		return "", gitItem{}, 0, errGitFormat
	}

	flags := binary.BigEndian.Uint16(body[60:62])
	start := indexEntryHeader
	if flags&indexExtended != 0 {
		if version == 2 || len(body) < start+2 {
			return "", gitItem{}, 0, errGitFormat
		}

		start += 2
	}

	name, consumed, err := indexPath(body[start:], version, flags, previous)
	if err != nil {
		return "", gitItem{}, 0, err
	}

	length := start + consumed
	if version != 4 {
		length = (length + 7) &^ 7
		if length > len(body) || len(bytes.Trim(body[start+consumed:length], "\x00")) != 0 {
			return "", gitItem{}, 0, errGitFormat
		}
	}

	return name, gitItem{
		hash: plumbing.Hash(body[40:60]), mode: filemode.FileMode(binary.BigEndian.Uint32(body[24:28])),
		conflict: flags&0x3000 != 0,
	}, length, nil
}

func indexPath(body []byte, version uint32, flags uint16, previous string) (string, int, error) {
	prefix, offset := "", 0
	if version == 4 {
		// Same biased big-endian varint as the pack OFS delta offset.
		strip := 0
		for {
			if offset >= len(body) || strip > maxPathBytes {
				return "", 0, errGitFormat
			}

			b := body[offset]
			offset++
			strip += int(b & 0x7f)
			if b < 0x80 {
				break
			}

			strip = (strip + 1) << 7
		}

		if strip > len(previous) {
			return "", 0, errGitFormat
		}

		prefix = previous[:len(previous)-strip]
	}

	suffix := body[offset:min(len(body), offset+maxPathBytes-len(prefix)+1)]
	end := bytes.IndexByte(suffix, 0)
	if end < 0 || len(prefix)+end == 0 {
		return "", 0, errGitFormat
	}

	name := prefix + string(suffix[:end])
	if length := int(flags & indexNameMask); length != min(len(name), indexNameMask) {
		return "", 0, errGitFormat
	}

	return name, offset + end + 1, nil
}

func skipIndexExtensions(ctx context.Context, data []byte) error {
	for len(data) != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}

		if len(data) < 8 || !strings.ContainsRune("ABCDEFGHIJKLMNOPQRSTUVWXYZ", rune(data[0])) {
			return errGitFormat
		}

		length := uint64(binary.BigEndian.Uint32(data[4:8]))
		if length > uint64(len(data)-8) {
			return errGitFormat
		}

		data = data[8+int(length):]
	}

	return nil
}
