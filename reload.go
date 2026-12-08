package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

type snapshot struct {
	config   config
	projects map[string]*project
	rg       string
	// Reference counts and retirement are protected by service.mu.
	users   int
	retired bool
}

type activeCall struct {
	snapshot *snapshot
	ctx      context.Context
	cancel   context.CancelFunc
	alias    string
	revoked  bool
}

type service struct {
	mu          sync.Mutex
	current     *snapshot
	active      map[*activeCall]struct{}
	configPath  string
	auditPath   string
	diagnostics io.Writer
	auditError  string
	httpAuth    httpAuth
	closed      bool
}

func newService(c config, name string) (*service, error) {
	auth, err := loadHTTPAuth(c.Transport)
	if err != nil {
		return nil, err
	}

	s := &service{
		configPath: name, auditPath: auditFilename(c, name), httpAuth: auth,
		active: make(map[*activeCall]struct{}), diagnostics: os.Stderr,
	}
	if err := s.apply(c); err != nil {
		return nil, err
	}

	return s, nil
}

func buildSnapshot(c config, name, audit string, old *snapshot) (*snapshot, error) {
	c.Exclude = slices.Clone(c.Exclude)
	c.Projects = maps.Clone(c.Projects)
	for alias, spec := range c.Projects {
		spec.Exclude = slices.Clone(spec.Exclude)
		c.Projects[alias] = spec
	}

	next := &snapshot{config: c, projects: make(map[string]*project), rg: ripgrepPath()}
	for _, alias := range slices.Sorted(maps.Keys(c.Projects)) {
		spec := c.Projects[alias]
		root, err := pinProject(alias, spec.Root, old)
		if err != nil {
			next.retire()
			return nil, fmt.Errorf("open project %q: %w", alias, err)
		}

		exclude := slices.Concat(c.Exclude, spec.Exclude, []string{".uplink-*"})
		for _, local := range []string{name, name + ".lock", audit, audit + ".1", audit + ".lock"} {
			rel, err := filepath.Rel(spec.Root, local)
			if err == nil && validPath(rel) && rel != "." {
				exclude = append(exclude, globLiteral(rel))
			}
		}

		for i := range exclude {
			exclude[i] = normalized(exclude[i])
		}

		slices.Sort(exclude)
		next.projects[alias] = &project{name: alias, description: spec.Description, root: root, exclude: slices.Compact(exclude)}
	}

	return next, nil
}

func pinProject(alias, path string, old *snapshot) (*os.File, error) {
	if old != nil && old.config.Projects[alias].Root == path {
		// Preserve the authorised directory's identity across edits.
		fd, err := unix.FcntlInt(old.projects[alias].root.Fd(), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}

		return os.NewFile(uintptr(fd), path), nil
	}

	return openProjectRoot(path)
}

func (s *snapshot) retire() {
	s.retired = true
	s.closeIfUnused()
}

func (s *snapshot) closeIfUnused() {
	if s.retired && s.users == 0 {
		for _, p := range s.projects {
			_ = p.root.Close()
		}
	}
}

func (s *service) apply(c config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}

	if err := c.validate(); err != nil {
		return err
	}

	old := s.current
	if old != nil && reflect.DeepEqual(old.config, c) {
		return nil
	}

	if old != nil && (old.config.Transport != c.Transport || old.config.Listen != c.Listen ||
		auditFilename(c, s.configPath) != s.auditPath) {

		return fmt.Errorf("changing transport, listen or audit_path requires restarting Uplink")
	}

	if err := s.httpAuth.checkProjects(c); err != nil {
		return err
	}

	if err := checkAuditConfig(c, s.configPath, s.auditPath); err != nil {
		return err
	}

	next, err := buildSnapshot(c, s.configPath, s.auditPath, old)
	if err != nil {
		return err
	}

	s.current = next
	for call := range s.active {
		if affected(call, next) {
			call.revoked = true
			call.cancel()
		}
	}

	if old != nil {
		old.retire()
	}

	return nil
}

func affected(call *activeCall, next *snapshot) bool {
	old := call.snapshot
	if old.config.RespectGitignore != next.config.RespectGitignore ||
		next.config.MaxFileBytes < old.config.MaxFileBytes || next.config.MaxResponseBytes < old.config.MaxResponseBytes {

		return true
	}

	changed := func(alias string) bool {
		p := old.projects[alias]
		if p == nil {
			return false
		}

		q := next.projects[alias]
		return q == nil || old.config.Projects[alias].Root != next.config.Projects[alias].Root ||
			!slices.Equal(p.exclude, q.exclude) ||
			(old.config.Projects[alias].AllowUnreachableGitHistory && !next.config.Projects[alias].AllowUnreachableGitHistory)
	}
	if call.alias != "" {
		return changed(call.alias)
	}

	for alias := range old.projects {
		if changed(alias) {
			return true
		}
	}

	return false
}

func (s *service) begin(ctx context.Context, alias string) (*activeCall, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || len(s.active) >= s.current.config.MaxConcurrent {
		return nil, false
	}

	current := s.current
	ctx, cancel := context.WithTimeout(ctx, time.Duration(current.config.TimeoutSeconds)*time.Second)
	call := &activeCall{snapshot: current, ctx: ctx, cancel: cancel, alias: alias}
	current.users++
	s.active[call] = struct{}{}
	return call, true
}

func (s *service) finish(call *activeCall, name string, request requestMeta, outcome string, start time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer call.cancel()
	delete(s.active, call)
	call.snapshot.users--
	call.snapshot.closeIfUnused()
	failure := ""
	switch {
	case call.revoked:
		outcome, failure = "revoked", "project access changed during request"
	case call.ctx.Err() != nil:
		outcome, failure = "cancelled", "request cancelled or timed out"
	}

	if err := s.recordLocked(call.snapshot, name, request, outcome, start); err != nil {
		return "audit logging failed"
	}

	// Logging may have taken enough time to hit the deadline.
	if failure == "" && call.ctx.Err() != nil {
		return "request cancelled or timed out"
	}

	return failure
}

func (s *service) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		for call := range s.active {
			call.cancel()
		}

		s.current.retire()
	}
}

func (s *service) reload(transport string) error {
	c, err := loadCanonicalConfig(s.configPath)
	if err != nil {
		return err
	}

	if transport != "" {
		c.Transport = transport
	}

	return s.apply(c)
}

func (s *service) watch(ctx context.Context, transport string) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastError := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		err := s.reload(transport)
		if err == nil {
			if lastError != "" {
				s.diagnostic("configuration reload recovered")
				lastError = ""
			}
		} else if message := err.Error(); message != lastError {
			lastError = message
			s.diagnostic("configuration reload rejected: %s", message)
		}
	}
}

func (s *service) diagnostic(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Fprintf(s.diagnostics, "uplink: "+format+"\n", args...)
}
