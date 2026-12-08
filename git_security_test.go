package main

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/idxfile"
	"github.com/go-git/go-git/v5/plumbing/format/index"
	"github.com/go-git/go-git/v5/plumbing/hash"

	gitbinary "github.com/go-git/go-git/v5/utils/binary"
)

func gitFixture(t *testing.T) (*service, string) {
	t.Helper()
	name, c, root := fixture(t)
	writeFixture(t, root, ".git/HEAD", "ref: refs/heads/main\n")
	return startTestService(t, c, name), root
}

func writeLoose(t *testing.T, root string, typ plumbing.ObjectType, data []byte) plumbing.Hash {
	t.Helper()
	id := plumbing.ComputeHash(typ, data)
	writeDeclaredLoose(t, root, id, typ, int64(len(data)), data)
	return id
}

func writeDeclaredLoose(t *testing.T, root string, id plumbing.Hash, typ plumbing.ObjectType, size int64, data []byte) {
	t.Helper()
	var buf bytes.Buffer
	z := zlib.NewWriter(&buf)
	_, _ = fmt.Fprintf(z, "%s %d%c", typ, size, 0)
	_, _ = z.Write(data)
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}

	key := id.String()
	writeFixture(t, root, ".git/objects/"+key[:2]+"/"+key[2:], buf.String())
}

func openGitFixture(t *testing.T, s *service) *gitView {
	t.Helper()
	g, err := openGit(t.Context(), s.current.projects["alpha"])
	if err == nil {
		t.Cleanup(g.close)
		return g
	}

	t.Fatalf("open synthetic repository: %v", err)
	return nil
}

func TestLooseGitObjectLimits(t *testing.T) {
	s, root := gitFixture(t)
	g := openGitFixture(t, s)
	for _, tc := range []struct {
		name string
		typ  plumbing.ObjectType
		size int64
		body []byte
		want error
	}{
		{"oversized commit", plumbing.CommitObject, maxCommitBytes + 1, nil, errGitLimit},
		{"oversized tree", plumbing.TreeObject, maxTreeBytes + 1, nil, errGitLimit},
		{"oversized blob", plumbing.BlobObject, maxDiffText + 1, nil, errGitLimit},
		{"inflation exceeds declared size", plumbing.BlobObject, 5, bytes.Repeat([]byte{'a'}, 512<<10), errGitFormat},
		{"object substituted", plumbing.BlobObject, 4, []byte("else"), errGitFormat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := plumbing.ComputeHash(tc.typ, []byte(tc.name))
			writeDeclaredLoose(t, root, id, tc.typ, tc.size, tc.body)
			if _, err := g.objects.EncodedObject(tc.typ, id); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}

	id := writeLoose(t, root, plumbing.BlobObject, []byte("normal text"))
	g.objects.inflated = 2
	if _, err := g.objects.EncodedObject(plumbing.BlobObject, id); !errors.Is(err, errGitLimit) {
		t.Fatalf("inflation budget ignored: %v", err)
	}
}

type packedFixture struct {
	kind      plumbing.ObjectType
	data      []byte
	declared  int64 // Zero uses len(data).
	id        plumbing.Hash
	base      int // Entry position for offset deltas.
	reference plumbing.Hash
}

func writePackFixture(t *testing.T, root string, entries []packedFixture) string {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("PACK")
	_ = binary.Write(&buf, binary.BigEndian, uint32(2))
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(entries)))
	writer := &idxfile.Writer{}
	offsets := make([]int64, 0, len(entries))
	for _, ent := range entries {
		offset := int64(buf.Len())
		offsets = append(offsets, offset)
		size := ent.declared
		if size == 0 {
			size = int64(len(ent.data))
		}

		first := byte(ent.kind<<4) | byte(size&0xf)
		for size >>= 4; size != 0; size >>= 7 {
			buf.WriteByte(first | 0x80)
			first = byte(size & 0x7f)
		}

		buf.WriteByte(first)
		switch ent.kind {
		case plumbing.REFDeltaObject:
			buf.Write(ent.reference[:])
		case plumbing.OFSDeltaObject:
			if err := gitbinary.WriteVariableWidthInt(&buf, offset-offsets[ent.base]); err != nil {
				t.Fatal(err)
			}
		}

		z := zlib.NewWriter(&buf)
		_, _ = z.Write(ent.data)
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}

		writer.Add(ent.id, uint64(offset), crc32.ChecksumIEEE(buf.Bytes()[offset:]))
	}

	h := hash.New(hash.CryptoType)
	_, _ = h.Write(buf.Bytes())
	sum := plumbing.Hash(h.Sum(nil))
	buf.Write(sum[:])
	if err := writer.OnFooter(sum); err != nil {
		t.Fatal(err)
	}

	index, err := writer.Index()
	if err != nil {
		t.Fatal(err)
	}

	name := ".git/objects/pack/pack-" + sum.String()
	writeFixture(t, root, name+".pack", buf.String())
	buf.Reset()
	if _, err := idxfile.NewEncoder(&buf).Encode(index); err != nil {
		t.Fatal(err)
	}

	writeFixture(t, root, name+".idx", buf.String())
	return name
}

func TestPackedGitLimitsAndDeltas(t *testing.T) {
	s, root := gitFixture(t)
	base := []byte("base")
	baseID := plumbing.ComputeHash(plumbing.BlobObject, base)
	target := []byte("edit")
	targetID := plumbing.ComputeHash(plumbing.BlobObject, target)
	other := []byte("ref!")
	otherID := plumbing.ComputeHash(plumbing.BlobObject, other)
	badFill := plumbing.ComputeHash(plumbing.BlobObject, []byte("fill"))
	badTarget := plumbing.ComputeHash(plumbing.BlobObject, []byte("target"))
	bigTree := plumbing.ComputeHash(plumbing.TreeObject, []byte("tree"))
	delta := binary.AppendUvarint([]byte{4}, 1<<36)
	writePackFixture(t, root, []packedFixture{
		{kind: plumbing.BlobObject, data: base, id: baseID},
		{kind: plumbing.OFSDeltaObject, data: append([]byte{4, 4, 4}, target...), id: targetID},
		{kind: plumbing.REFDeltaObject, data: append([]byte{4, 4, 4}, other...), id: otherID, reference: targetID},
		{kind: plumbing.REFDeltaObject, data: delta, id: badTarget, reference: baseID},
		{kind: plumbing.BlobObject, data: bytes.Repeat([]byte{'b'}, 512<<10), declared: 4, id: badFill},
		{kind: plumbing.TreeObject, data: []byte("tree"), declared: maxTreeBytes + 1, id: bigTree},
	})
	g := openGitFixture(t, s)
	for id, want := range map[plumbing.Hash][]byte{targetID: target, otherID: other} {
		got, err := g.blob(gitItem{hash: id}, maxDiffText)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("delta reconstruction=%q, %v", got, err)
		}
	}

	for _, id := range []plumbing.Hash{badFill, badTarget, bigTree} {
		if _, err := g.objects.EncodedObject(plumbing.AnyObject, id); err == nil {
			t.Fatal("malformed packed object accepted")
		}
	}
}

func TestPackedGitRejectsDeepAndCyclicDeltas(t *testing.T) {
	s, root := gitFixture(t)
	base := []byte{1}
	entries := []packedFixture{{kind: plumbing.BlobObject, data: base, id: plumbing.ComputeHash(plumbing.BlobObject, base)}}
	for i := 2; i <= maxDeltaDepth+2; i++ {
		value := byte(i)
		entries = append(entries, packedFixture{
			kind: plumbing.OFSDeltaObject, data: []byte{1, 1, 1, value},
			id: plumbing.ComputeHash(plumbing.BlobObject, []byte{value}), base: len(entries) - 1,
		})
	}

	cycle := plumbing.ComputeHash(plumbing.BlobObject, []byte("cycle"))
	entries = append(entries, packedFixture{kind: plumbing.REFDeltaObject, data: []byte{1, 1, 1, 1}, id: cycle, reference: cycle})
	writePackFixture(t, root, entries)
	g := openGitFixture(t, s)
	for _, id := range []plumbing.Hash{cycle, entries[len(entries)-2].id} {
		if _, err := g.objects.EncodedObject(plumbing.BlobObject, id); !errors.Is(err, errGitLimit) {
			t.Fatalf("chain limit ignored: %v", err)
		}
	}
}

func TestGitPackIndexLimits(t *testing.T) {
	for _, variant := range []string{"forged count", "oversized pack", "mismatched pack"} {
		t.Run(variant, func(t *testing.T) {
			s, root := gitFixture(t)
			base := []byte("pack")
			id := plumbing.ComputeHash(plumbing.BlobObject, base)
			path := writePackFixture(t, root, []packedFixture{{kind: plumbing.BlobObject, data: base, id: id}})
			switch variant {
			case "forged count":
				index := make([]byte, 1072)
				copy(index, []byte{0xff, 0x74, 0x4f, 0x63, 0, 0, 0, 2})
				binary.BigEndian.PutUint32(index[1028:1032], 0xffffffff)
				writeFixture(t, root, path+".idx", string(index))

			case "oversized pack":
				if err := os.Truncate(filepath.Join(root, path+".pack"), maxPackBytes+1); err != nil {
					t.Fatal(err)
				}

			case "mismatched pack":
				file, err := os.OpenFile(filepath.Join(root, path+".pack"), os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}

				_, err = file.WriteAt([]byte{0, 0, 0, 2}, 8)
				_ = file.Close()
				if err != nil {
					t.Fatal(err)
				}
			}

			g := openGitFixture(t, s)
			if _, err := g.objects.EncodedObject(plumbing.BlobObject, id); err == nil {
				t.Fatal("invalid pack or index accepted")
			}
		})
	}
}

func TestGitIndexMalformedInputs(t *testing.T) {
	for _, variant := range []string{"count", "truncated extension", "mandatory extension", "v4 strip", "bad checksum"} {
		t.Run(variant, func(t *testing.T) {
			data := []byte("DIRC\x00\x00\x00\x02\x00\x00\x00\x00")
			switch variant {
			case "count":
				binary.BigEndian.PutUint32(data[8:12], 0xffffffff)
			case "truncated extension":
				data = append(data, []byte("TREE\xff\xff\xff\xff")...)
			case "mandatory extension":
				data = append(data, []byte("link\x00\x00\x00\x00")...)
			case "v4 strip":
				data[7], data[11] = 4, 1
				data = append(data, make([]byte, indexEntryHeader)...)
				data = append(data, 127, 0)
			}

			h := hash.New(hash.CryptoType)
			_, _ = h.Write(data)
			data = append(data, h.Sum(nil)...)
			if variant == "bad checksum" {
				data[len(data)-1] ^= 1
			}

			if _, err := decodeGitIndex(t.Context(), data, func(string) bool { return true }); err == nil {
				t.Fatal("malformed Git index accepted")
			}
		})
	}
}

func commitFixture(t *testing.T, root, visible, secret string, parents ...plumbing.Hash) plumbing.Hash {
	t.Helper()
	var tree bytes.Buffer
	for _, item := range []struct{ path, text string }{{".ENV", secret}, {"visible.txt", visible}} {
		blob := writeLoose(t, root, plumbing.BlobObject, []byte(item.text+"\n"))
		fmt.Fprintf(&tree, "100644 %s%c", item.path, 0)
		tree.Write(blob[:])
	}

	id := writeLoose(t, root, plumbing.TreeObject, tree.Bytes())
	var commit strings.Builder
	fmt.Fprintf(&commit, "tree %s\n", id)
	for _, parent := range parents {
		fmt.Fprintf(&commit, "parent %s\n", parent)
	}

	commit.WriteString("author Fixture <fixture@example.invalid> 0 +0000\ncommitter Fixture <fixture@example.invalid> 0 +0000\n\nFixture\n")
	return writeLoose(t, root, plumbing.CommitObject, []byte(commit.String()))
}

func TestGitReachabilityAndHistoricalExclusions(t *testing.T) {
	s, root := gitFixture(t)
	initial := commitFixture(t, root, "first line", "secret one")
	head := commitFixture(t, root, "head line", "secret two", initial)
	dangling := commitFixture(t, root, "dangling line", "secret dangling")
	branch := commitFixture(t, root, "branch line", "secret branch")
	writeFixture(t, root, ".git/refs/heads/main", head.String()+"\n")
	writeFixture(t, root, ".git/refs/heads/other", branch.String()+"\n")
	writeFixture(t, root, ".git/refs/stash", dangling.String()+"\n")
	client := memoryClient(t, s)
	args := map[string]any{"project": "alpha", "base": dangling.String(), "staged": true}
	if got, failed := call(t, client, "git_diff", args); !failed || !strings.Contains(got, "not reachable") {
		t.Fatalf("unreachable history was not rejected: %s", got)
	}

	for _, base := range []string{initial.String(), branch.String(), "other"} {
		args["base"] = base
		got, failed := call(t, client, "git_diff", args)
		if failed {
			t.Fatal(got)
		}

		expect(t, got, []string{"visible.txt"}, []string{".ENV", "secret"})
	}

	next := s.current.config
	next.Projects = map[string]projectConfig{"alpha": {Root: root, AllowUnreachableGitHistory: true}}
	if err := s.apply(next); err != nil {
		t.Fatal(err)
	}

	args["base"] = dangling.String()
	got, failed := call(t, client, "git_diff", args)
	if failed {
		t.Fatal(got)
	}

	expect(t, got, []string{"dangling line"}, []string{".ENV", "secret"})
	active, ok := s.begin(t.Context(), "alpha")
	if !ok {
		t.Fatal("unable to start fixture request")
	}

	spec := next.Projects["alpha"]
	spec.AllowUnreachableGitHistory = false
	next.Projects["alpha"] = spec
	if err := s.apply(next); err != nil {
		t.Fatal(err)
	}

	defer s.finish(active, "git_diff", requestMeta{alias: "alpha"}, "ok", time.Now())
	if !errors.Is(active.ctx.Err(), context.Canceled) {
		t.Fatal("history revocation did not cancel active request")
	}

	if got, failed := call(t, client, "git_diff", args); !failed {
		t.Fatal(got)
	}
}

func TestGitAdapterPinsFileAndRejectsReplacement(t *testing.T) {
	s, root := gitFixture(t)
	g := openGitFixture(t, s)
	id := writeLoose(t, root, plumbing.BlobObject, []byte("inside"))
	oid := id.String()
	rel := "objects/" + oid[:2] + "/" + oid[2:]
	file, err := g.objects.fs.Open(rel)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	name := filepath.Join(root, ".git", rel)
	outside := filepath.Join(filepath.Dir(root), "outside.txt")
	done := make(chan error, 1)
	go func() {
		if err := os.Rename(name, name+".held"); err != nil {
			done <- err
			return
		}

		done <- os.Symlink(outside, name)
	}()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	z, err := zlib.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	data, err := io.ReadAll(z)
	if err != nil || !bytes.HasSuffix(data, []byte("inside")) {
		t.Fatalf("pinned file changed: %v", err)
	}

	if obj, err := g.objects.EncodedObject(plumbing.BlobObject, id); err == nil {
		t.Fatalf("replacement symlink was followed: %v", obj)
	}
}

func TestGitCancellationDuringBoundedRead(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	reader := cancellingGitReader{Reader: bytes.NewReader(make([]byte, 256<<10)), cancel: cancel}
	if _, err := readExactGit(ctx, reader, 256<<10); !errors.Is(err, context.Canceled) {
		t.Fatalf("Git reader did not honour cancellation: %v", err)
	}
}

type cancellingGitReader struct {
	io.Reader
	cancel context.CancelFunc
}

func (r cancellingGitReader) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	r.cancel()
	return n, err
}

func TestGitIndexVersionsPreserveExclusions(t *testing.T) {
	for _, version := range []uint32{2, 3, 4} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			s, root := gitFixture(t)
			sample := []struct{ path, data string }{
				{".ENV", "secret staged"},
				{"src/example-a.go", "visible one"},
				{"src/example-b.go", "visible two"},
				{"hidden/unsafe.txt", "secret nested"},
			}
			idx := &index.Index{Version: version}
			for _, entry := range sample {
				idx.Entries = append(idx.Entries, &index.Entry{
					Name: entry.path, Mode: filemode.Regular,
					Hash: writeLoose(t, root, plumbing.BlobObject, []byte(entry.data+"\n")),
				})
			}

			var data bytes.Buffer
			if err := index.NewEncoder(&data).Encode(idx); err != nil {
				t.Fatal(err)
			}

			writeFixture(t, root, ".git/index", data.String())
			client := memoryClient(t, s)
			got, failed := call(t, client, "git_diff", map[string]any{"project": "alpha", "staged": true})
			if failed {
				t.Fatal(got)
			}

			expect(t, got, []string{"visible one", "visible two"}, []string{"secret", ".ENV", "unsafe.txt"})
		})
	}
}

func TestGitDiffDiscardsReplacedWorkingFile(t *testing.T) {
	s, root := gitFixture(t)
	g := openGitFixture(t, s)
	const name = "change.txt"
	old := writeLoose(t, root, plumbing.BlobObject, []byte("old\n"))
	writeFixture(t, root, name, "reviewed working bytes\n")
	next := g.workItem(name, maxDiffText)
	if next.unknown || next.hash.IsZero() {
		t.Fatal("fixture status hashing failed")
	}

	writeFixture(t, root, "replacement.txt", "replacement bytes\n")
	if err := os.Rename(filepath.Join(root, "replacement.txt"), filepath.Join(root, name)); err != nil {
		t.Fatal(err)
	}

	page := s.current.page(0, 0, nil)
	if !s.current.diffFile(g, page, name, "modified", gitItem{hash: old}, next, false) {
		t.Fatal("fixture result did not fit")
	}

	if len(page.Items) != 1 {
		t.Fatal("changed working bytes appeared in diff")
	}

	expect(t, string(page.Items[0]), []string{"text edits unavailable"}, []string{"replacement bytes"})
}

func TestGitUnsafeLooseRefDoesNotUseOlderPackedRef(t *testing.T) {
	s, root := gitFixture(t)
	head := commitFixture(t, root, "head line", "excluded")
	old := commitFixture(t, root, "previous branch", "excluded former value")
	writeFixture(t, root, ".git/refs/heads/main", head.String()+"\n")
	writeFixture(t, root, ".git/packed-refs", old.String()+" refs/heads/other\n")
	g := openGitFixture(t, s)
	if got, err := g.base("other", false); err != nil || got != old {
		t.Fatalf("packed ref fixture failed: %v", err)
	}

	target := filepath.Join(filepath.Dir(root), "outside.txt")
	if err := os.Symlink(target, filepath.Join(root, ".git/refs/heads/other")); err != nil {
		t.Fatal(err)
	}

	if _, err := g.base("other", false); err == nil {
		t.Fatal("unsafe loose ref exposed the older packed ref")
	}
}
