package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	maxPatchFiles = 64
	maxPatchHunks = 1024
)

type patchArgs struct {
	Project        string            `json:"project" jsonschema:"Configured project alias"`
	Patch          string            `json:"patch" jsonschema:"Unified diff to apply"`
	ExpectedHashes map[string]string `json:"expected_hashes,omitempty" jsonschema:"Map of relative path to expected content_hash for every modified or deleted file"`
}

type patchResultItem struct {
	Path        string `json:"path"`
	Action      string `json:"action"`
	ContentHash string `json:"content_hash,omitempty"`
}

type patchKind uint8

const (
	patchCreate patchKind = iota
	patchModify
	patchDelete
)

func (k patchKind) String() string {
	switch k {
	case patchCreate:
		return "created"
	case patchModify:
		return "modified"
	case patchDelete:
		return "deleted"
	default:
		return "unknown"
	}
}

type hunkLine struct {
	op   byte
	text string
}

type patchHunk struct {
	oldStart int
	oldCount int
	newStart int
	newCount int
	lines    []hunkLine
	oldNoNL  bool
	newNoNL  bool
}

type filePatch struct {
	path  string
	kind  patchKind
	hunks []patchHunk
}

type preparedPatch struct {
	spec       filePatch
	oldData    []byte
	newData    []byte
	oldPerm    fs.FileMode
	oldDev     uint64
	oldIno     uint64
	newHash    string
	expectHash string
}

func parseUnifiedDiff(text string, maxBytes int64) ([]filePatch, error) {
	if text == "" || int64(len(text)) > maxBytes || !utf8.ValidString(text) || strings.ContainsRune(text, '\x00') {
		return nil, requestError("patch must be non-empty UTF-8 text within the configured size limit")
	}

	rawLines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i := range rawLines {
		rawLines[i] = strings.TrimSuffix(rawLines[i], "\r")
	}

	var files []filePatch
	seen := make(map[string]struct{})
	i := 0
	for i < len(rawLines) {
		line := rawLines[i]
		if line == "" {
			i++
			continue
		}

		isGitDiff := false
		for i < len(rawLines) {
			cur := rawLines[i]
			switch {
			case strings.HasPrefix(cur, "diff --git "):
				isGitDiff = true
				i++

			case strings.HasPrefix(cur, "index "),
				strings.HasPrefix(cur, "new file mode "),
				strings.HasPrefix(cur, "deleted file mode "):
				i++
			case strings.HasPrefix(cur, "Binary files "),
				strings.HasPrefix(cur, "GIT binary patch"),
				strings.HasPrefix(cur, "rename from "),
				strings.HasPrefix(cur, "rename to "),
				strings.HasPrefix(cur, "copy from "),
				strings.HasPrefix(cur, "copy to "),
				strings.HasPrefix(cur, "old mode "),
				strings.HasPrefix(cur, "new mode "):
				return nil, requestError("patch contains an unsupported diff directive")
			default:
				goto header
			}
		}

	header:
		if i+1 >= len(rawLines) || !strings.HasPrefix(rawLines[i], "--- ") || !strings.HasPrefix(rawLines[i+1], "+++ ") {
			return nil, requestError("patch has an invalid file header")
		}

		oldRaw := stripDiffTimestamp(strings.TrimPrefix(rawLines[i], "--- "))
		newRaw := stripDiffTimestamp(strings.TrimPrefix(rawLines[i+1], "+++ "))
		i += 2

		fp, err := resolvePatchHeader(oldRaw, newRaw, isGitDiff)
		if err != nil {
			return nil, err
		}

		if _, dup := seen[fp.path]; dup {
			return nil, requestError("patch modifies the same file more than once")
		}

		if len(files) >= maxPatchFiles {
			return nil, requestError("patch contains too many files")
		}

		seen[fp.path] = struct{}{}

		hunks, next, err := parseHunks(rawLines, i)
		if err != nil {
			return nil, err
		}

		if fp.kind == patchModify && len(hunks) == 0 {
			return nil, requestError("file modification patch must contain at least one hunk")
		}

		fp.hunks = hunks
		files = append(files, fp)
		i = next
	}

	if len(files) == 0 {
		return nil, requestError("patch contains no file changes")
	}

	return files, nil
}

func stripDiffTimestamp(value string) string {
	name, _, _ := strings.Cut(value, "\t")
	return name
}

func resolvePatchHeader(oldRaw, newRaw string, isGitDiff bool) (filePatch, error) {
	oldNull := oldRaw == "/dev/null"
	newNull := newRaw == "/dev/null"
	if oldNull && newNull {
		return filePatch{}, requestError("patch header cannot use /dev/null for both paths")
	}

	oldPath := oldRaw
	newPath := newRaw
	stripPrefix := isGitDiff ||
		(!oldNull && !newNull && strings.HasPrefix(oldRaw, "a/") && strings.HasPrefix(newRaw, "b/")) ||
		(oldNull && strings.HasPrefix(newRaw, "b/")) ||
		(newNull && strings.HasPrefix(oldRaw, "a/"))

	if stripPrefix {
		if !oldNull {
			oldPath = strings.TrimPrefix(oldRaw, "a/")
		}

		if !newNull {
			newPath = strings.TrimPrefix(newRaw, "b/")
		}
	}

	switch {
	case oldNull:
		return filePatch{path: newPath, kind: patchCreate}, nil
	case newNull:
		return filePatch{path: oldPath, kind: patchDelete}, nil
	case oldPath != newPath:
		return filePatch{}, requestError("patch renames are not supported")
	default:
		return filePatch{path: newPath, kind: patchModify}, nil
	}
}

func parseHunks(lines []string, i int) ([]patchHunk, int, error) {
	var hunks []patchHunk
	prevOldEnd := 0

	for i < len(lines) && strings.HasPrefix(lines[i], "@@ ") {
		if len(hunks) >= maxPatchHunks {
			return nil, i, requestError("patch contains too many hunks")
		}

		h, err := parseHunkHeader(lines[i])
		if err != nil {
			return nil, i, err
		}

		if len(hunks) > 0 && h.oldStart <= prevOldEnd {
			return nil, i, requestError("patch hunks must be ordered and must not overlap")
		}

		i++
		oldSeen, newSeen := 0, 0
		var lastOp byte
		for i < len(lines) {
			line := lines[i]
			if strings.HasPrefix(line, "@@ ") || strings.HasPrefix(line, "diff --git ") ||
				strings.HasPrefix(line, "--- ") {

				break
			}

			if line == `\ No newline at end of file` {
				switch lastOp {
				case '-':
					h.oldNoNL = true
				case '+':
					h.newNoNL = true
				case ' ':
					h.oldNoNL = true
					h.newNoNL = true

				default:
					return nil, i, requestError("patch has an invalid no-newline marker")
				}

				i++
				continue
			}

			if line == "" {
				// Empty trailing line between file sections is allowed after a complete hunk.
				if oldSeen == h.oldCount && newSeen == h.newCount {
					break
				}

				return nil, i, requestError("patch hunk has an invalid empty line")
			}

			op := line[0]
			if op != ' ' && op != '-' && op != '+' {
				if oldSeen == h.oldCount && newSeen == h.newCount {
					break
				}

				return nil, i, requestError("patch hunk contains an invalid line prefix")
			}

			h.lines = append(h.lines, hunkLine{op: op, text: line[1:]})
			lastOp = op
			if op == ' ' || op == '-' {
				oldSeen++
			}

			if op == ' ' || op == '+' {
				newSeen++
			}

			i++
		}

		if oldSeen != h.oldCount || newSeen != h.newCount {
			return nil, i, requestError("patch hunk line count does not match header")
		}

		prevOldEnd = h.oldStart + max(h.oldCount, 1) - 1
		if h.oldCount == 0 {
			prevOldEnd = h.oldStart
		}

		hunks = append(hunks, h)
	}

	return hunks, i, nil
}

func parseHunkHeader(line string) (patchHunk, error) {
	rest, ok := strings.CutPrefix(line, "@@ ")
	if !ok {
		return patchHunk{}, requestError("invalid hunk header")
	}

	rangePart, _, found := strings.Cut(rest, " @@")
	if !found {
		return patchHunk{}, requestError("invalid hunk header")
	}

	oldPart, newPart, ok := strings.Cut(rangePart, " ")
	if !ok || !strings.HasPrefix(oldPart, "-") || !strings.HasPrefix(newPart, "+") {
		return patchHunk{}, requestError("invalid hunk range")
	}

	oldStart, oldCount, err := parseRange(oldPart[1:])
	if err != nil {
		return patchHunk{}, err
	}

	newStart, newCount, err := parseRange(newPart[1:])
	if err != nil {
		return patchHunk{}, err
	}

	return patchHunk{oldStart: oldStart, oldCount: oldCount, newStart: newStart, newCount: newCount}, nil
}

func parseRange(spec string) (int, int, error) {
	startText, countText, hasCount := strings.Cut(spec, ",")
	start, err := strconv.Atoi(startText)
	if err != nil || start < 0 {
		return 0, 0, requestError("invalid hunk range start")
	}

	count := 1
	if hasCount {
		count, err = strconv.Atoi(countText)
		if err != nil || count < 0 {
			return 0, 0, requestError("invalid hunk range count")
		}
	}

	return start, count, nil
}

func splitFileLines(data []byte) ([]string, bool) {
	if len(data) == 0 {
		return nil, false
	}

	trailingNL := data[len(data)-1] == '\n'
	trimmed := bytes.TrimSuffix(data, []byte{'\n'})
	return strings.Split(string(trimmed), "\n"), trailingNL
}

func joinFileLines(lines []string, trailingNL bool) []byte {
	if len(lines) == 0 {
		return nil
	}

	var buf bytes.Buffer
	for i, line := range lines {
		if i > 0 {
			buf.WriteByte('\n')
		}

		buf.WriteString(line)
	}

	if trailingNL {
		buf.WriteByte('\n')
	}

	return buf.Bytes()
}

func applyHunks(oldData []byte, fp filePatch) ([]byte, error) {
	oldLines, oldTrailingNL := splitFileLines(oldData)
	if fp.kind == patchCreate {
		if oldData != nil {
			return nil, requestError("cannot create a file that already exists")
		}

		var out []string
		newTrailingNL := len(fp.hunks) > 0
		for _, h := range fp.hunks {
			if h.oldCount != 0 {
				return nil, requestError("create patch cannot remove existing lines")
			}

			for _, hl := range h.lines {
				if hl.op != '+' {
					return nil, requestError("create patch may only add lines")
				}

				out = append(out, hl.text)
			}

			if h.newNoNL {
				newTrailingNL = false
			}
		}

		if len(out) == 0 {
			return []byte{}, nil
		}

		return joinFileLines(out, newTrailingNL), nil
	}

	var out []string
	oldIdx := 0
	newTrailingNL := oldTrailingNL

	for _, h := range fp.hunks {
		target := h.oldStart - 1
		if h.oldCount == 0 {
			target = h.oldStart
		}

		if target < oldIdx || target > len(oldLines) {
			return nil, requestError("patch hunk range is outside the file")
		}

		out = append(out, oldLines[oldIdx:target]...)
		oldIdx = target

		for _, hl := range h.lines {
			switch hl.op {
			case ' ':
				if oldIdx >= len(oldLines) || oldLines[oldIdx] != hl.text {
					return nil, requestError("patch context does not match the file")
				}

				out = append(out, hl.text)
				oldIdx++

			case '-':
				if oldIdx >= len(oldLines) || oldLines[oldIdx] != hl.text {
					return nil, requestError("patch removal does not match the file")
				}

				oldIdx++

			case '+':
				out = append(out, hl.text)
			}
		}

		if h.oldNoNL && oldIdx == len(oldLines) && oldTrailingNL {
			return nil, requestError("patch trailing newline does not match the file")
		}

		if h.newNoNL {
			newTrailingNL = false
		} else if h.newCount > 0 && h.oldNoNL {
			newTrailingNL = true
		}
	}

	out = append(out, oldLines[oldIdx:]...)

	if fp.kind == patchDelete {
		if len(out) != 0 {
			return nil, requestError("delete patch does not remove all file lines")
		}

		return nil, nil
	}

	if len(out) == 0 {
		return []byte{}, nil
	}

	return joinFileLines(out, newTrailingNL), nil
}

func (s *service) applyPatch(snap *snapshot, ctx context.Context, in patchArgs) (result, error) {
	p, err := snap.project(in.Project)
	if err != nil {
		return result{}, err
	}

	if !p.allowWrite {
		return result{}, requestError("project does not allow file changes")
	}

	maxPatchBytes := min(snap.config.MaxFileBytes, int64(1<<20))
	files, err := parseUnifiedDiff(in.Patch, maxPatchBytes)
	if err != nil {
		return result{}, err
	}

	// Phase 1: validate all patch paths and expected hashes before any read or write.
	patchMap := make(map[string]filePatch, len(files))
	for _, fp := range files {
		if fp.path == "." || !p.allowed(fp.path) {
			return result{}, errPath
		}

		patchMap[fp.path] = fp
	}

	for hashPath := range in.ExpectedHashes {
		if hashPath == "." || !p.allowed(hashPath) {
			return result{}, errPath
		}

		fp, ok := patchMap[hashPath]
		if !ok {
			return result{}, requestError("expected_hashes contains a path that is not in the patch")
		}

		if fp.kind == patchCreate {
			return result{}, requestError("expected_hashes must not include a newly created file")
		}
	}

	for _, fp := range files {
		if fp.kind != patchCreate {
			if in.ExpectedHashes[fp.path] == "" {
				return result{}, requestError("missing expected content hash for " + fp.path)
			}
		}
	}

	s.patchMu.Lock()
	defer s.patchMu.Unlock()

	// Phase 2: read existing files, verify hashes, and prepare all results in memory.
	prepared, err := preparePatchFiles(ctx, snap, p, files, in.ExpectedHashes)
	if err != nil {
		return result{}, err
	}

	if err := ctx.Err(); err != nil {
		return result{}, err
	}

	// Phase 3: commit changes through pinned directory descriptors with rollback.
	items, err := commitPreparedPatches(p.root, prepared)
	if err != nil {
		return result{}, err
	}

	page := snap.page(0, len(items), map[string]any{"project": p.name, "applied": len(items)})
	for _, item := range items {
		if !page.add(item) {
			page.NextOffset = nil
			break
		}
	}

	return page.result, nil
}

func preparePatchFiles(ctx context.Context, snap *snapshot, p *project, files []filePatch, expected map[string]string) ([]preparedPatch, error) {
	prepared := make([]preparedPatch, 0, len(files))
	for _, fp := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if fp.kind == patchCreate {
			if err := verifyCreateTarget(p.root, fp.path); err != nil {
				return nil, err
			}

			newData, err := applyHunks(nil, fp)
			if err != nil {
				return nil, err
			}

			if err := validateTextPayload(newData, snap.config.MaxFileBytes); err != nil {
				return nil, err
			}

			prepared = append(prepared, preparedPatch{
				spec:    fp,
				newData: newData,
				oldPerm: 0o644,
				newHash: contentHash(newData),
			})
			continue
		}

		oldData, info, err := readText(ctx, p.root, fp.path, snap.config.MaxFileBytes)
		if err != nil {
			return nil, err
		}

		wantHash := expected[fp.path]
		if contentHash(oldData) != wantHash {
			return nil, requestError("content hash mismatch for " + fp.path)
		}

		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return nil, errPath
		}

		newData, err := applyHunks(oldData, fp)
		if err != nil {
			return nil, err
		}

		if fp.kind == patchModify {
			if err := validateTextPayload(newData, snap.config.MaxFileBytes); err != nil {
				return nil, err
			}
		}

		item := preparedPatch{
			spec:       fp,
			oldData:    oldData,
			newData:    newData,
			oldPerm:    info.Mode().Perm(),
			oldDev:     uint64(stat.Dev),
			oldIno:     stat.Ino,
			expectHash: wantHash,
		}
		if fp.kind == patchModify {
			item.newHash = contentHash(newData)
		}

		prepared = append(prepared, item)
	}

	return prepared, nil
}

func validateTextPayload(data []byte, limit int64) error {
	if int64(len(data)) > limit || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return errFile
	}

	return nil
}

func verifyCreateTarget(root *os.File, relPath string) error {
	dir := path.Dir(relPath)
	if dir == "." {
		return checkAbsentAt(int(root.Fd()), path.Base(relPath), relPath)
	}

	current := root
	closeCurrent := false
	defer func() {
		if closeCurrent {
			_ = current.Close()
		}
	}()

	for _, part := range strings.Split(dir, "/") {
		next, _, err := openBelow(current, part, true)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}

			return errPath
		}

		if closeCurrent {
			_ = current.Close()
		}

		current = next
		closeCurrent = true
	}

	return checkAbsentAt(int(current.Fd()), path.Base(relPath), relPath)
}

func checkAbsentAt(dirfd int, base, relPath string) error {
	var stat unix.Stat_t
	err := unix.Fstatat(dirfd, base, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		return requestError("file already exists: " + relPath)
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return errPath
	}

	return nil
}

func openParentDir(root *os.File, relPath string, create bool) (*os.File, []string, error) {
	dir := path.Dir(relPath)
	if dir == "." {
		return root, nil, nil
	}

	current := root
	closeCurrent := false
	var createdDirs []string
	prefix := ""

	for _, part := range strings.Split(dir, "/") {
		if prefix == "" {
			prefix = part
		} else {
			prefix = prefix + "/" + part
		}

		next, _, err := openBelow(current, part, true)
		if err != nil && create && errors.Is(err, fs.ErrNotExist) {
			if mkErr := unix.Mkdirat(int(current.Fd()), part, 0o755); mkErr != nil {
				if closeCurrent {
					_ = current.Close()
				}

				return nil, createdDirs, mkErr
			}

			createdDirs = append(createdDirs, prefix)
			next, _, err = openBelow(current, part, true)
		}

		if err != nil {
			if closeCurrent {
				_ = current.Close()
			}

			return nil, createdDirs, err
		}

		if closeCurrent {
			_ = current.Close()
		}

		current = next
		closeCurrent = true
	}

	return current, createdDirs, nil
}

func writeTempAt(dirfd int, data []byte, perm fs.FileMode) (string, error) {
	temp := ".uplink-patch-" + rand.Text()
	fd, err := unix.Openat(dirfd, temp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, uint32(perm))
	if err != nil {
		return "", err
	}

	file := os.NewFile(uintptr(fd), temp)
	_, writeErr := file.Write(data)
	if writeErr == nil {
		writeErr = file.Chmod(perm)
	}

	if writeErr == nil {
		writeErr = file.Sync()
	}

	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = unix.Unlinkat(dirfd, temp, 0)
		return "", err
	}

	return temp, nil
}

func verifyTargetIdentity(dirfd int, base string, wantDev, wantIno uint64) error {
	var stat unix.Stat_t
	if err := unix.Fstatat(dirfd, base, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}

	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 ||
		uint64(stat.Dev) != wantDev || stat.Ino != wantIno {

		return requestError("file changed while applying patch")
	}

	return nil
}

func verifyTargetContent(parent *os.File, base, wantHash string, wantDev, wantIno uint64, limit int64) error {
	data, info, err := readText(context.Background(), parent, base, limit)
	if err != nil {
		return err
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || uint64(stat.Dev) != wantDev || stat.Ino != wantIno {
		return requestError("file changed while applying patch")
	}

	if contentHash(data) != wantHash {
		return requestError("content hash mismatch while applying patch")
	}

	return nil
}

func removeCreatedDirs(root *os.File, dirs []string) {
	for i := len(dirs) - 1; i >= 0; i-- {
		parent, _, err := openParentDir(root, dirs[i], false)
		if err != nil {
			continue
		}

		_ = unix.Unlinkat(int(parent.Fd()), path.Base(dirs[i]), unix.AT_REMOVEDIR)
		if parent != root {
			_ = parent.Close()
		}
	}
}

func commitPreparedPatches(root *os.File, prepared []preparedPatch) ([]patchResultItem, error) {
	var rollbacks []func()
	rollbackAll := func() {
		for i := len(rollbacks) - 1; i >= 0; i-- {
			rollbacks[i]()
		}
	}

	items := make([]patchResultItem, 0, len(prepared))
	for _, pp := range prepared {
		if err := commitOnePatch(root, pp, &rollbacks); err != nil {
			rollbackAll()
			return nil, err
		}

		items = append(items, patchResultItem{
			Path:        pp.spec.path,
			Action:      pp.spec.kind.String(),
			ContentHash: pp.newHash,
		})
	}

	return items, nil
}

func commitOnePatch(root *os.File, pp preparedPatch, rollbacks *[]func()) error {
	base := path.Base(pp.spec.path)
	parent, createdDirs, err := openParentDir(root, pp.spec.path, pp.spec.kind == patchCreate)
	if err != nil {
		if len(createdDirs) > 0 {
			removeCreatedDirs(root, createdDirs)
		}

		return err
	}

	if parent != root {
		defer parent.Close()
	}

	dirfd := int(parent.Fd())
	switch pp.spec.kind {
	case patchCreate:
		temp, err := writeTempAt(dirfd, pp.newData, pp.oldPerm)
		if err != nil {
			removeCreatedDirs(root, createdDirs)
			return err
		}

		if err := renameNew(dirfd, temp, base); err != nil {
			_ = unix.Unlinkat(dirfd, temp, 0)
			removeCreatedDirs(root, createdDirs)
			return err
		}

		relPath := pp.spec.path
		dirs := createdDirs
		*rollbacks = append(*rollbacks, func() {
			p, _, pErr := openParentDir(root, relPath, false)
			if pErr == nil {
				_ = unix.Unlinkat(int(p.Fd()), path.Base(relPath), 0)
				if p != root {
					_ = p.Close()
				}
			}

			removeCreatedDirs(root, dirs)
		})

	case patchModify:
		if err := verifyTargetContent(parent, base, pp.expectHash, pp.oldDev, pp.oldIno, int64(len(pp.oldData))+1); err != nil {
			return err
		}

		temp, err := writeTempAt(dirfd, pp.newData, pp.oldPerm)
		if err != nil {
			return err
		}

		if err := verifyTargetIdentity(dirfd, base, pp.oldDev, pp.oldIno); err != nil {
			_ = unix.Unlinkat(dirfd, temp, 0)
			return err
		}

		if err := unix.Renameat(dirfd, temp, dirfd, base); err != nil {
			_ = unix.Unlinkat(dirfd, temp, 0)
			return err
		}

		relPath := pp.spec.path
		oldData := pp.oldData
		oldPerm := pp.oldPerm
		*rollbacks = append(*rollbacks, func() {
			p, _, pErr := openParentDir(root, relPath, false)
			if pErr != nil {
				return
			}

			if p != root {
				defer p.Close()
			}

			t, tErr := writeTempAt(int(p.Fd()), oldData, oldPerm)
			if tErr != nil {
				return
			}

			if rErr := unix.Renameat(int(p.Fd()), t, int(p.Fd()), path.Base(relPath)); rErr != nil {
				_ = unix.Unlinkat(int(p.Fd()), t, 0)
			}
		})

	case patchDelete:
		if err := verifyTargetContent(parent, base, pp.expectHash, pp.oldDev, pp.oldIno, int64(len(pp.oldData))+1); err != nil {
			return err
		}

		if err := verifyTargetIdentity(dirfd, base, pp.oldDev, pp.oldIno); err != nil {
			return err
		}

		if err := unix.Unlinkat(dirfd, base, 0); err != nil {
			return err
		}

		relPath := pp.spec.path
		oldData := pp.oldData
		oldPerm := pp.oldPerm
		*rollbacks = append(*rollbacks, func() {
			p, _, pErr := openParentDir(root, relPath, false)
			if pErr != nil {
				return
			}

			if p != root {
				defer p.Close()
			}

			t, tErr := writeTempAt(int(p.Fd()), oldData, oldPerm)
			if tErr != nil {
				return
			}

			if rErr := renameNew(int(p.Fd()), t, path.Base(relPath)); rErr != nil {
				_ = unix.Unlinkat(int(p.Fd()), t, 0)
			}
		})
	}

	return nil
}
