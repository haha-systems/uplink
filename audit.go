package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

func checkAuditConfig(c config, configPath, auditPath string) error {
	for _, target := range []string{auditPath, auditPath + ".1", auditPath + ".lock"} {
		if normalized(target) == normalized(configPath) || normalized(target) == normalized(configPath+".lock") {
			return errors.New("audit files must not overlap configuration files")
		}
	}

	if !c.Audit {
		return nil
	}

	return withAuditFiles(auditPath, 0, nil)
}

func openPrivateFileAt(dir int, name string, flags int) (*os.File, fs.FileInfo, error) {
	// Reject existing unsafe nodes before opening and check the opened file
	// again in case a local process replaced it.
	var stat unix.Stat_t
	err := unix.Fstatat(dir, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil && (stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&0o177 != 0 ||
		stat.Nlink != 1 || int(stat.Uid) != os.Geteuid()) {

		return nil, nil, errors.New("local file must be a private, user-owned regular file without links")
	}

	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}

	fd, err := unix.Openat(dir, name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOCTTY, 0o600)
	if err != nil {
		return nil, nil, err
	}

	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	if err != nil || !privateFile(info) || (flags&(unix.O_WRONLY|unix.O_RDWR) != 0 && info.Mode().Perm() != 0o600) {
		_ = file.Close()
		return nil, nil, errors.New("local file must be a private, user-owned regular file without links")
	}

	return file, info, nil
}

func withAuditFiles(path string, maxArchive int64, write func(int, string, *os.File, int64) error) error {
	parent, err := trustedParent(path)
	if err != nil {
		return fmt.Errorf("audit directory: %w", err)
	}
	defer parent.Close()
	fd, base := int(parent.Fd()), filepath.Base(path)
	lock, _, err := openPrivateFileAt(fd, base+".lock", unix.O_RDWR|unix.O_CREAT)
	if err != nil {
		return fmt.Errorf("audit lock: %w", err)
	}
	defer lock.Close()
	if err := lockAudit(int(lock.Fd())); err != nil {
		return fmt.Errorf("audit lock: %w", err)
	}

	archive, archiveInfo, err := openPrivateFileAt(fd, base+".1", unix.O_RDONLY)
	if err == nil {
		_ = archive.Close()
		if maxArchive > 0 && archiveInfo.Size() > maxArchive {
			if err := unix.Unlinkat(fd, base+".1", 0); err != nil {
				return fmt.Errorf("audit archive: %w", err)
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("audit archive: %w", err)
	}

	file, info, err := openPrivateFileAt(fd, base, unix.O_WRONLY|unix.O_CREAT|unix.O_APPEND)
	if err != nil {
		return fmt.Errorf("audit log: %w", err)
	}

	if write != nil {
		err = write(fd, base, file, info.Size())
	}

	return errors.Join(err, file.Close())
}

func lockAudit(fd int) error {
	for range 25 {
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			return err
		}

		time.Sleep(4 * time.Millisecond)
	}

	return errors.New("timed out waiting for the audit lock")
}

func appendAudit(path string, limit int64, data []byte) error {
	n := int64(len(data))
	if n > limit {
		return errors.New("audit record exceeds audit_max_bytes")
	}

	return withAuditFiles(path, limit, func(dir int, base string, file *os.File, size int64) error {
		if size+n <= limit {
			return writeAudit(file, data, size)
		}

		if size > limit {
			// Drop a legacy oversized log instead of retaining it as an archive.
			if err := unix.Unlinkat(dir, base, 0); err != nil {
				return err
			}
		} else if err := unix.Renameat(dir, base, dir, base+".1"); err != nil {
			return err
		}

		next, _, err := openPrivateFileAt(dir, base, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_APPEND)
		if err != nil {
			return err
		}

		return errors.Join(writeAudit(next, data, 0), next.Close())
	})
}

func writeAudit(file *os.File, data []byte, originalSize int64) error {
	n, err := file.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}

	return err
}

func (s *service) record(tool string, request requestMeta, outcome string, start time.Time) error {
	s.mu.Lock()
	alias, path, _ := s.sanitizeRequestLocked(nil, request)
	err := s.recordLocked(nil, tool, request, outcome, start)
	s.mu.Unlock()

	logOutcome := outcome
	if err != nil {
		logOutcome = "audit_error"
	}

	s.logToolRequest(tool, alias, path, logOutcome, time.Since(start))

	return err
}

func (s *service) sanitizeRequestLocked(initial *snapshot, request requestMeta) (string, string, string) {
	current := s.current
	alias, path, task := current.auditFields(request)
	if initial != nil {
		oldAlias, oldPath, oldTask := initial.auditFields(request)
		if oldAlias == "[unknown]" {
			alias = oldAlias
		}

		if oldPath == "[redacted]" {
			path = oldPath
		}

		if oldTask == "[unknown]" {
			task = oldTask
		}
	}

	// Bound the record even for paths containing characters escaped by JSON.
	if len(path) > 512 {
		path = "[path exceeds audit length limit]"
	}

	return alias, path, task
}

func (s *service) recordLocked(initial *snapshot, tool string, request requestMeta, outcome string, start time.Time) error {
	current := s.current
	enabled := current.config.Audit || (initial != nil && initial.config.Audit)
	if !enabled {
		return nil
	}

	alias, path, task := s.sanitizeRequestLocked(initial, request)
	record := map[string]any{
		"time": time.Now().UTC(), "level": "INFO", "msg": "tool call",
		"tool": tool, "project": alias, "path": path, "outcome": outcome,
		"duration_ms": time.Since(start).Milliseconds(),
	}
	if task != "" {
		record["task"] = task
	}

	data, err := json.Marshal(record)
	if err == nil {
		err = appendAudit(s.auditPath, current.config.AuditMaxBytes, append(data, '\n'))
	}

	if err != nil && s.auditError != err.Error() {
		s.auditError = err.Error()
		fmt.Fprintf(s.diagnostics, "uplink: audit logging failed: %v\n", err)
	} else if err == nil && s.auditError != "" {
		s.auditError = ""
		fmt.Fprintln(s.diagnostics, "uplink: audit logging recovered")
	}

	return err
}
