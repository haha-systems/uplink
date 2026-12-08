package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/hash"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func FuzzPathValidation(f *testing.F) {
	for _, seed := range []string{
		".", "src/allocator.go", "../outside", "/absolute", "a//b",
		"a/./b", "a/../b", "a\\b", "a\x00b", ".git/HEAD", "docs/.ENV", "docs/.ｅｎｖ", "😃.txt", "／example", "a/．．/b", "\u200d",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, value string) {
		if len(value) > 8192 {
			t.Skip()
		}

		p := &project{exclude: []string{"private/**"}}
		if !validPath(value) {
			if p.allowed(value) || gitMetadata(value) {
				t.Fatal("invalid path passed an access check")
			}

			return
		}

		if !fs.ValidPath(value) || !utf8.ValidString(value) || path.Clean(value) != value ||
			strings.ContainsRune(value, '\\') || strings.IndexFunc(value, unicode.IsControl) >= 0 ||
			len(value) > maxPathBytes || strings.Count(value, "/") >= maxTreeDepth {

			t.Fatal("accepted path violates the relative path contract")
		}

		canonical := normalized(value)
		if !validPath(canonical) {
			if p.allowed(value) {
				t.Fatal("noncanonical normalisation passed the project filter")
			}

			return
		}

		for prefix := canonical; prefix != "."; prefix = path.Dir(prefix) {
			if (path.Base(prefix) == ".git" || path.Base(prefix) == ".env" || prefix == "private") && p.allowed(value) {
				t.Fatal("sensitive path passed the project filter")
			}
		}
	})
}

func FuzzGlobHandling(f *testing.F) {
	f.Add("**/*.go", "src/allocator.go")
	f.Add("allocator.go", "other/allocator.go")
	f.Add("*.{go,md}", "docs/notes.md")
	f.Add("private/**", "private/settings")
	f.Add("[", "not-a-match")
	f.Add("", "notes")
	f.Fuzz(func(t *testing.T, pattern, name string) {
		if len(pattern) > 1024 || len(name) > 4096 {
			t.Skip()
		}

		candidate := name
		if !strings.ContainsRune(pattern, '/') {
			candidate = path.Base(name)
		}

		want, err := doublestar.Match(pattern, candidate)
		valid := validateGlobs([]string{pattern}) == nil
		if !valid {
			if len(pattern) > 0 && len(pattern) <= 512 && doublestar.ValidatePattern(pattern) {
				t.Fatal("rejected a supported glob")
			}

			return
		}

		if err != nil || globMatch(pattern, name) != want {
			t.Fatal("glob validation and matching disagree")
		}
	})
}

func FuzzPagination(f *testing.F) {
	f.Add([]byte("short line"), uint16(1024), uint8(3), uint8(0))
	f.Add([]byte(strings.Repeat("😀<\t\n", 140)), uint16(1024), uint8(4), uint8(2))
	f.Add([]byte{0x80, 0xff, 0x00}, uint16(2048), uint8(99), uint8(0))
	f.Fuzz(func(t *testing.T, data []byte, size uint16, limit, offset uint8) {
		if len(data) > 8192 {
			t.Skip()
		}

		c := defaults()
		c.MaxResponseBytes = 1024 + int(size)%8192
		s := snapshot{config: c}
		items, skip := 1+int(limit)%10, int(offset)%10
		page := s.page(skip, items, nil)
		text := []byte(strings.ToValidUTF8(string(data), "�"))
		total := 15
		for i := range total {
			if !addLine(page, line{Number: i + 1}, text, 0, "") {
				break
			}
		}

		out, err := page.finish(nil)
		if err != nil || len(out.Items) > items {
			t.Fatal("page exceeded its item budget")
		}

		if out.NextOffset != nil && (*out.NextOffset <= skip || *out.NextOffset > total) {
			t.Fatal("pagination did not advance")
		}

		for i, raw := range out.Items {
			var item line
			if err := json.Unmarshal(raw, &item); err != nil {
				t.Fatal(err)
			}

			if item.Number != 0 && item.Number != skip+i+1 {
				t.Fatal("pagination skipped or repeated a line")
			}

			if part := item.Continuation; part != nil && (!item.Clipped || out.Truncated == false ||
				part.ByteOffset <= 0 || part.ByteOffset >= len(text) || part.ByteOffset != len(item.Text) ||
				!bytes.Equal([]byte(item.Text), text[:part.ByteOffset]) || part.LineVersion != lineVersion(text)) {

				t.Fatal("invalid line continuation")
			}
		}

		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}

		wire, err := json.Marshal(&mcp.CallToolResult{
			StructuredContent: json.RawMessage(raw),
			Content:           []mcp.Content{&mcp.TextContent{Text: string(raw)}},
		})
		if err != nil || len(wire)+128 > c.MaxResponseBytes {
			t.Fatal("page exceeded its wire budget")
		}
	})
}

func FuzzGitIndex(f *testing.F) {
	f.Add([]byte("DIRC\x00\x00\x00\x02\x00\x00\x00\x00"))
	f.Add([]byte("DIRC\x00\x00\x00\x04\x00\x00\x00\x01"))
	f.Add([]byte("DIRC\x00\x00\x00\x02\x00\x00\x00\x00TREE\xff\xff\xff\xff"))
	f.Fuzz(func(t *testing.T, payload []byte) {
		if len(payload) > 1<<16 {
			t.Skip()
		}

		h := hash.New(hash.CryptoType)
		_, _ = h.Write(payload)
		data := append(bytes.Clone(payload), h.Sum(nil)...)
		p := &project{}
		items, err := decodeGitIndex(t.Context(), data, p.allowed)
		if err == nil {
			for name, item := range items {
				if !p.allowed(name) || name == "." || !regularGitMode(item.mode) {
					t.Fatal("index decoder returned an excluded path or unsupported mode")
				}
			}
		}
	})
}

func FuzzGitPackEntry(f *testing.F) {
	f.Add([]byte{0x30, 0x78, 0x01, 0, 0xff})
	f.Add([]byte{0x60, 1, 0x78})
	f.Add([]byte{0x3f, 0xff, 0xff, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 8192 {
			t.Skip()
		}

		name := filepath.Join(t.TempDir(), "pack")
		content := binary.BigEndian.AppendUint32([]byte("PACK"), 2)
		content = binary.BigEndian.AppendUint32(content, 1)
		content = append(content, data...)
		if err := os.WriteFile(name, content, 0o600); err != nil {
			t.Fatal(err)
		}

		file, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		dir, err := os.Open(filepath.Dir(name))
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()
		budget, entries := int64(1<<16), 10
		g := &gitObjects{
			fs:    gitFS{root: dir, ctx: t.Context(), remaining: &budget, directoryEntries: &entries},
			cache: cache.NewObjectLRU(1 << 16), loadedPacks: true,
			inflated: 1 << 16, blobLimit: 1 << 15,
		}
		pack := gitPack{file: gitReadFile{file, t.Context()}, extent: int64(len(content))}
		_, body, err := g.packObject(&pack, plumbing.AnyObject, packHeaderBytes, 0)
		if err == nil && len(body) > 1<<16 {
			t.Fatal("pack decoder exceeded its fixture budget")
		}
	})
}
