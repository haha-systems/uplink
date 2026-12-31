package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	maxStoredTasks = 128

	taskStatusRunning   = "running"
	taskStatusSucceeded = "succeeded"
	taskStatusFailed    = "failed"
	taskStatusTimedOut  = "timed_out"
	taskStatusCancelled = "cancelled"
)

type runTaskArgs struct {
	Project string `json:"project" jsonschema:"Configured project alias"`
	Task    string `json:"task" jsonschema:"Name of a configured task in the project"`
}

type taskResultArgs struct {
	Project string `json:"project,omitempty" jsonschema:"Optional configured project alias that must own the task"`
	TaskID  string `json:"task_id" jsonschema:"Task ID returned by run_task"`
}

type runTaskItem struct {
	TaskID  string `json:"task_id"`
	Project string `json:"project"`
	Task    string `json:"task"`
	Status  string `json:"status"`
}

type taskResultItem struct {
	TaskID     string `json:"task_id"`
	Project    string `json:"project"`
	Task       string `json:"task"`
	Status     string `json:"status"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	DurationMS int64  `json:"duration_ms"`
	Truncated  bool   `json:"truncated"`
}

type outputBudget struct {
	mu        sync.Mutex
	remaining int
	truncated bool
}

type limitedBuffer struct {
	budget *outputBudget
	buf    bytes.Buffer
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.budget.mu.Lock()
	defer b.budget.mu.Unlock()

	if len(p) <= b.budget.remaining {
		_, _ = b.buf.Write(p)
		b.budget.remaining -= len(p)
		return len(p), nil
	}

	if b.budget.remaining > 0 {
		_, _ = b.buf.Write(p[:b.budget.remaining])
		b.budget.remaining = 0
	}

	b.budget.truncated = true
	return len(p), nil
}

func (b *limitedBuffer) snapshot() (string, bool) {
	b.budget.mu.Lock()
	defer b.budget.mu.Unlock()

	data := b.buf.Bytes()
	data = clipValidUTF8End(data)
	return strings.ToValidUTF8(string(data), ""), b.budget.truncated
}

func clipValidUTF8End(data []byte) []byte {
	for len(data) > 0 && len(data) >= len(data)-utf8.UTFMax {
		r, size := utf8.DecodeLastRune(data)
		if r != utf8.RuneError || size != 1 {
			break
		}

		// Trim incomplete trailing UTF-8 sequence bytes without dropping valid data.
		start := len(data) - 1
		for start > 0 && len(data)-start < utf8.UTFMax && !utf8.RuneStart(data[start]) {
			start--
		}

		if start >= 0 && !utf8.FullRune(data[start:]) {
			return data[:start]
		}

		break
	}

	return data
}

type taskRecord struct {
	id         string
	project    string
	rootPath   string
	taskName   string
	startedAt  time.Time
	cancel     context.CancelFunc
	budget     *outputBudget
	stdout     *limitedBuffer
	stderr     *limitedBuffer
	mu         sync.Mutex
	finishedAt time.Time
	status     string
	exitCode   *int
}

type taskManager struct {
	baseCtx    context.Context
	baseCancel context.CancelFunc
	wg         sync.WaitGroup
	mu         sync.Mutex
	tasks      map[string]*taskRecord
	order      []string
	running    int
	closed     bool
}

func newTaskManager() *taskManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &taskManager{
		baseCtx:    ctx,
		baseCancel: cancel,
		tasks:      make(map[string]*taskRecord),
	}
}

func (m *taskManager) projectOf(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec := m.tasks[id]; rec != nil {
		return rec.project
	}

	return ""
}

func (m *taskManager) taskNameOf(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec := m.tasks[id]; rec != nil {
		return rec.taskName
	}

	return ""
}

func (m *taskManager) get(id string) *taskRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tasks[id]
}

func (m *taskManager) cancelForReload(old, next *snapshot) {
	m.mu.Lock()
	var toCancel []context.CancelFunc
	for _, rec := range m.tasks {
		rec.mu.Lock()
		running := rec.status == taskStatusRunning
		rec.mu.Unlock()
		if !running {
			continue
		}

		np := next.projects[rec.project]
		op := old.projects[rec.project]
		revoked := np == nil || !np.allowTasks || np.rootPath != rec.rootPath
		if !revoked && op != nil {
			oldTask, oldOK := op.tasks[rec.taskName]
			newTask, newOK := np.tasks[rec.taskName]
			if !oldOK || !newOK || !reflect.DeepEqual(oldTask, newTask) {
				revoked = true
			}
		}

		if revoked {
			toCancel = append(toCancel, rec.cancel)
		}
	}

	m.mu.Unlock()

	for _, cancel := range toCancel {
		cancel()
	}
}

func (m *taskManager) close() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.baseCancel()
	m.wg.Wait()
}

func (m *taskManager) evictLocked() {
	for len(m.tasks) >= maxStoredTasks {
		evicted := false
		for i, id := range m.order {
			rec := m.tasks[id]
			if rec == nil {
				m.order = append(m.order[:i], m.order[i+1:]...)
				evicted = true
				break
			}

			rec.mu.Lock()
			done := rec.status != taskStatusRunning
			rec.mu.Unlock()
			if done {
				delete(m.tasks, id)
				m.order = append(m.order[:i], m.order[i+1:]...)
				evicted = true
				break
			}
		}

		if !evicted {
			return
		}
	}
}

func verifyPinnedRoot(p *project) error {
	var pinned unix.Stat_t
	if err := unix.Fstat(int(p.root.Fd()), &pinned); err != nil {
		return errPath
	}

	current, err := openProjectRoot(p.rootPath)
	if err != nil {
		return errPath
	}
	defer current.Close()

	var stat unix.Stat_t
	if err := unix.Fstat(int(current.Fd()), &stat); err != nil {
		return errPath
	}

	if stat.Dev != pinned.Dev || stat.Ino != pinned.Ino {
		return requestError("project root directory changed; reload or restart Uplink")
	}

	return nil
}

func taskEnv() []string {
	env := make([]string, 0, len(os.Environ()))
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, tokenEnv+"=") || strings.HasPrefix(entry, tokenFileEnv+"=") {
			continue
		}

		env = append(env, entry)
	}

	return env
}

func (s *service) runTask(snap *snapshot, _ context.Context, in runTaskArgs) (result, error) {
	p, err := snap.project(in.Project)
	if err != nil {
		return result{}, err
	}

	if !p.allowTasks {
		return result{}, requestError("project does not allow task execution")
	}

	spec, ok := p.tasks[in.Task]
	if !ok {
		return result{}, requestError("unknown task name")
	}

	if err := verifyPinnedRoot(p); err != nil {
		return result{}, err
	}

	timeout := spec.TimeoutSeconds
	if timeout == 0 {
		timeout = snap.config.TaskTimeoutSeconds
	}

	maxOut := spec.MaxOutputBytes
	if maxOut == 0 {
		maxOut = snap.config.TaskMaxOutputBytes
	}

	m := s.tasks
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return result{}, requestError("server is shutting down")
	}

	if m.running >= snap.config.MaxConcurrent {
		m.mu.Unlock()
		return result{}, requestError("too many active tasks")
	}

	m.running++
	m.mu.Unlock()

	taskCtx, cancel := context.WithTimeout(m.baseCtx, time.Duration(timeout)*time.Second)
	budget := &outputBudget{remaining: maxOut}
	stdout := &limitedBuffer{budget: budget}
	stderr := &limitedBuffer{budget: budget}

	cmd := exec.CommandContext(taskCtx, spec.Command[0], spec.Command[1:]...)
	cmd.Dir = p.rootPath
	cmd.Env = taskEnv()
	cmd.Stdin = nil
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second

	if err := cmd.Start(); err != nil {
		cancel()
		m.mu.Lock()
		m.running--
		m.mu.Unlock()
		return result{}, requestError("task failed to start")
	}

	id := rand.Text()
	rec := &taskRecord{
		id:        id,
		project:   p.name,
		rootPath:  p.rootPath,
		taskName:  in.Task,
		startedAt: time.Now(),
		cancel:    cancel,
		budget:    budget,
		stdout:    stdout,
		stderr:    stderr,
		status:    taskStatusRunning,
	}

	m.mu.Lock()
	m.evictLocked()
	m.tasks[id] = rec
	m.order = append(m.order, id)
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		defer cancel()

		waitErr := cmd.Wait()
		finished := time.Now()
		ctxErr := taskCtx.Err()

		status := taskStatusSucceeded
		switch {
		case errors.Is(ctxErr, context.DeadlineExceeded):
			status = taskStatusTimedOut
		case errors.Is(ctxErr, context.Canceled):
			status = taskStatusCancelled
		case waitErr != nil:
			status = taskStatusFailed
		}

		var exitCode *int
		if cmd.ProcessState != nil && cmd.ProcessState.Exited() {
			code := cmd.ProcessState.ExitCode()
			exitCode = &code
		}

		rec.mu.Lock()
		rec.finishedAt = finished
		rec.status = status
		rec.exitCode = exitCode
		rec.mu.Unlock()

		m.mu.Lock()
		m.running--
		m.mu.Unlock()
	}()

	page := snap.page(0, 1, nil)
	page.add(runTaskItem{
		TaskID:  id,
		Project: p.name,
		Task:    in.Task,
		Status:  taskStatusRunning,
	})
	return page.result, nil
}

func (s *service) getTaskResult(snap *snapshot, _ context.Context, in taskResultArgs) (result, error) {
	if in.TaskID == "" {
		return result{}, requestError("task_id is required")
	}

	rec := s.tasks.get(in.TaskID)
	if rec == nil {
		return result{}, requestError("task not found or not authorized")
	}

	if in.Project != "" && in.Project != rec.project {
		return result{}, requestError("task not found or not authorized")
	}

	p := snap.projects[rec.project]
	if p == nil || !p.allowTasks || p.rootPath != rec.rootPath {
		return result{}, requestError("task not found or not authorized")
	}

	rec.mu.Lock()
	status := rec.status
	exitCode := rec.exitCode
	end := rec.finishedAt
	if end.IsZero() {
		end = time.Now()
	}

	durationMS := end.Sub(rec.startedAt).Milliseconds()
	rec.mu.Unlock()

	stdout, outTrunc := rec.stdout.snapshot()
	stderr, errTrunc := rec.stderr.snapshot()
	item := taskResultItem{
		TaskID:     rec.id,
		Project:    rec.project,
		Task:       rec.taskName,
		Status:     status,
		ExitCode:   exitCode,
		Stdout:     stdout,
		Stderr:     stderr,
		DurationMS: durationMS,
		Truncated:  outTrunc || errTrunc,
	}

	page := snap.page(0, 1, nil)
	item = fitTaskResult(item, page.remaining)
	if !page.add(item) {
		page.NextOffset = nil
	}

	page.Truncated = item.Truncated
	return page.result, nil
}

func fitTaskResult(item taskResultItem, budget int) taskResultItem {
	raw, err := json.Marshal(item)
	if err == nil && dualWireCost(raw) <= budget {
		return item
	}

	item.Truncated = true
	for len(item.Stdout) > 0 || len(item.Stderr) > 0 {
		if len(item.Stdout) >= len(item.Stderr) {
			item.Stdout = clipUTF8(item.Stdout, len(item.Stdout)/2)
		} else {
			item.Stderr = clipUTF8(item.Stderr, len(item.Stderr)/2)
		}

		raw, err = json.Marshal(item)
		if err == nil && dualWireCost(raw) <= budget {
			return item
		}
	}

	return item
}
