package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/index"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func benchmarkProject(b *testing.B, populate func(string), audit bool) *service {
	b.Helper()
	dir, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}

	root := filepath.Join(dir, "project")
	if err := os.Mkdir(root, 0o700); err != nil {
		b.Fatal(err)
	}

	populate(root)
	c := defaults()
	c.Audit = audit
	c.Projects["bench"] = projectConfig{Root: root}
	s, err := newService(c, filepath.Join(dir, "config.toml"))
	if err != nil {
		b.Fatal(err)
	}

	b.Cleanup(s.close)
	return s
}

func BenchmarkUplinkSearch(b *testing.B) {
	b.Run("Default", func(b *testing.B) {
		content := strings.Repeat("ordinary line of source content for grep\n", 1600)
		s := benchmarkProject(b, func(root string) {
			for i := range 40 {
				writeFixture(b, root, fmt.Sprintf("src/file-%03d.txt", i), content)
			}
		}, false)
		b.ReportAllocs()
		b.SetBytes(int64(len(content) * 40))
		for b.Loop() {
			out, err := s.current.search(b.Context(), searchArgs{Query: "no such needle"})
			if err != nil || len(out.Items) != 0 {
				b.Fatal(err, out)
			}
		}
	})
}

func BenchmarkUplinkRead(b *testing.B) {
	for _, workload := range []struct{ name, content string }{
		{"ManyLines", strings.Repeat("ordinary line of source content for file reads\n", 21500)},
		{"LongLine", strings.Repeat("😀\tlong line ", 68000)},
	} {
		b.Run(workload.name, func(b *testing.B) {
			s := benchmarkProject(b, func(root string) {
				writeFixture(b, root, "lines.txt", workload.content)
			}, false)
			b.ReportAllocs()
			b.SetBytes(int64(len(workload.content)))
			for b.Loop() {
				out, err := s.current.readFile(b.Context(), readArgs{Project: "bench", Path: "lines.txt"})
				if err != nil || len(out.Items) == 0 {
					b.Fatal(err, out)
				}
			}
		})
	}
}

func benchmarkTree(b *testing.B, root string, total int) {
	b.Helper()
	for i := range total {
		writeFixture(b, root, fmt.Sprintf("dir-%02d/file-%04d.go", i/100, i), "package example\n")
	}
}

func BenchmarkUplinkTreePage(b *testing.B) {
	for _, offset := range []int{0, 3500, -1} {
		label := fmt.Sprint(offset)
		if offset < 0 {
			label = "Cursor3500"
		}

		b.Run(label, func(b *testing.B) {
			s := benchmarkProject(b, func(root string) { benchmarkTree(b, root, 4000) }, false)
			b.ReportAllocs()
			args := findArgs{Pattern: "*.go", pagination: pagination{Offset: max(0, offset), Limit: 50}}
			if offset < 0 {
				args.Cursor = "bench/dir-34/file-3499.go"
			}

			for b.Loop() {
				out, err := s.current.findFiles(b.Context(), args)
				if err != nil || len(out.Items) != 50 {
					b.Fatal(err, len(out.Items))
				}
			}
		})
	}
}

func benchmarkGitRepository(b *testing.B, root string) {
	b.Helper()
	idx := &index.Index{Version: 2}
	normal := plumbing.ComputeHash(plumbing.BlobObject, []byte("same\n"))
	writeLoose(b, root, plumbing.BlobObject, []byte("same\n"))
	previous := plumbing.ZeroHash
	for revision := range 55 {
		var tree bytes.Buffer
		for i := range 400 {
			name := fmt.Sprintf("file-%03d", i)
			id := normal
			if i == 0 {
				id = writeLoose(b, root, plumbing.BlobObject, []byte(fmt.Sprintf("revision %d\n", revision)))
			}

			fmt.Fprintf(&tree, "100644 %s%c", name, 0)
			tree.Write(id[:])
			if revision == 54 {
				idx.Entries = append(idx.Entries, &index.Entry{Name: name, Hash: id, Mode: filemode.Regular})
				text := "same\n"
				if i%100 == 0 {
					text = "edited\n"
				}

				writeFixture(b, root, name, text)
			}
		}

		treeID := writeLoose(b, root, plumbing.TreeObject, tree.Bytes())
		var commit strings.Builder
		fmt.Fprintf(&commit, "tree %s\n", treeID)
		if !previous.IsZero() {
			fmt.Fprintf(&commit, "parent %s\n", previous)
		}

		fmt.Fprintf(&commit, "author Test <test@example.invalid> %d +0000\ncommitter Test <test@example.invalid> %d +0000\n\nFixture\n", revision, revision)
		previous = writeLoose(b, root, plumbing.CommitObject, []byte(commit.String()))
	}

	writeFixture(b, root, ".git/HEAD", "ref: refs/heads/main\n")
	writeFixture(b, root, ".git/refs/heads/main", previous.String()+"\n")
	var data bytes.Buffer
	if err := index.NewEncoder(&data).Encode(idx); err != nil {
		b.Fatal(err)
	}

	writeFixture(b, root, ".git/index", data.String())
}

func BenchmarkUplinkGit(b *testing.B) {
	for _, name := range []string{"Status", "Diff", "History"} {
		b.Run(name, func(b *testing.B) {
			s := benchmarkProject(b, func(root string) { benchmarkGitRepository(b, root) }, false)
			args := pathArgs{projectArgs: projectArgs{Project: "bench"}, pagination: pagination{Limit: 25}}
			b.ReportAllocs()
			for b.Loop() {
				var out result
				var err error
				switch name {
				case "Status":
					out, err = s.current.gitStatus(b.Context(), args)
				case "Diff":
					out, err = s.current.gitDiff(b.Context(), diffArgs{pathArgs: args})
				case "History":
					out, err = s.current.gitLog(b.Context(), args)
				}

				if err != nil || len(out.Items) == 0 {
					b.Fatal(err, out)
				}
			}
		})
	}
}

func BenchmarkUplinkConcurrent(b *testing.B) {
	procs := runtime.GOMAXPROCS(4)
	b.Cleanup(func() { runtime.GOMAXPROCS(procs) })
	for _, audit := range []bool{false, true} {
		b.Run(fmt.Sprintf("Audit-%t", audit), func(b *testing.B) {
			s := benchmarkProject(b, func(root string) {
				writeFixture(b, root, "data.txt", strings.Repeat("a moderately sized benchmark line\n", 4000))
			}, audit)
			left, right := mcp.NewInMemoryTransports()
			session, err := s.server().Connect(b.Context(), left, nil)
			if err != nil {
				b.Fatal(err)
			}

			b.Cleanup(func() { _ = session.Close() })
			client := mcp.NewClient(&mcp.Implementation{Name: "bench"}, nil)
			connection, err := client.Connect(b.Context(), right, nil)
			if err != nil {
				b.Fatal(err)
			}

			b.Cleanup(func() { _ = connection.Close() })
			params := &mcp.CallToolParams{Name: "read_file", Arguments: map[string]any{"project": "bench", "path": "data.txt", "limit": 20}}
			var elapsed atomic.Int64
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					start := time.Now()
					r, err := connection.CallTool(b.Context(), params)
					elapsed.Add(time.Since(start).Nanoseconds())
					if err != nil || r.IsError {
						b.Error("failed benchmark request", err)
					}
				}
			})
			b.ReportMetric(float64(elapsed.Load())/float64(b.N), "request-ns")
		})
	}
}

func BenchmarkUplinkCancellation(b *testing.B) {
	s := benchmarkProject(b, func(root string) { benchmarkTree(b, root, 4000) }, false)
	var latency time.Duration
	b.ReportAllocs()
	for b.Loop() {
		ctx, cancel := context.WithCancel(b.Context())
		var sent time.Time
		var wg sync.WaitGroup
		wg.Go(func() {
			time.Sleep(250 * time.Microsecond)
			sent = time.Now()
			cancel()
		})
		_, err := s.current.search(ctx, searchArgs{Query: "absent"})
		done := time.Now()
		wg.Wait()
		if done.Before(sent) || (err != nil && !errors.Is(err, context.Canceled)) {
			b.Fatal("expected cancellation", err)
		}

		latency += done.Sub(sent)
	}

	b.ReportMetric(float64(latency.Nanoseconds())/float64(b.N), "cancel-ns")
}
