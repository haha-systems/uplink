package main

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/pelletier/go-toml/v2"
	"golang.org/x/sys/unix"
)

const maxConfigBytes = 1 << 20

type taskConfig struct {
	Command        []string `toml:"command"`
	Description    string   `toml:"description,omitempty"`
	TimeoutSeconds int      `toml:"timeout_seconds,omitempty"`
	MaxOutputBytes int      `toml:"max_output_bytes,omitempty"`
}

type projectConfig struct {
	AllowUnreachableGitHistory bool                  `toml:"allow_unreachable_git_history,omitempty"`
	AllowWrite                 bool                  `toml:"allow_write,omitempty"`
	AllowTasks                 bool                  `toml:"allow_tasks,omitempty"`
	Root                       string                `toml:"root"`
	Description                string                `toml:"description,omitempty"`
	Exclude                    []string              `toml:"exclude,omitempty"`
	Tasks                      map[string]taskConfig `toml:"tasks,omitempty"`
}

type config struct {
	Transport          string                   `toml:"transport"`
	Listen             string                   `toml:"listen"`
	Exclude            []string                 `toml:"exclude"`
	RespectGitignore   bool                     `toml:"respect_gitignore"`
	MaxFileBytes       int64                    `toml:"max_file_bytes"`
	MaxResponseBytes   int                      `toml:"max_response_bytes"`
	MaxSearchResults   int                      `toml:"max_search_results"`
	MaxConcurrent      int                      `toml:"max_concurrent"`
	TimeoutSeconds     int                      `toml:"timeout_seconds"`
	TaskTimeoutSeconds int                      `toml:"task_timeout_seconds"`
	TaskMaxOutputBytes int                      `toml:"task_max_output_bytes"`
	Audit              bool                     `toml:"audit"`
	AuditMaxBytes      int64                    `toml:"audit_max_bytes"`
	AuditPath          string                   `toml:"audit_path"`
	Projects           map[string]projectConfig `toml:"projects"`
}

func defaults() config {
	return config{
		Transport: "http", Listen: "127.0.0.1:8765", RespectGitignore: true,
		MaxFileBytes: 1 << 20, MaxResponseBytes: 256 << 10, MaxSearchResults: 100,
		MaxConcurrent: 4, TimeoutSeconds: 15, TaskTimeoutSeconds: 60,
		TaskMaxOutputBytes: 64 << 10, Audit: true,
		AuditMaxBytes: 4 << 20, AuditPath: "audit.jsonl", Projects: map[string]projectConfig{},
	}
}

func loadConfig(name string) (config, error) {
	path, err := localPath(name)
	if err != nil {
		return defaults(), fmt.Errorf("locate configuration: %w", err)
	}

	return loadCanonicalConfig(path)
}

func loadCanonicalConfig(path string) (config, error) {
	c := defaults()
	dir, err := trustedParent(path)
	if err != nil {
		return c, err
	}
	defer dir.Close()
	file, info, err := openBelow(dir, filepath.Base(path), false)
	if err != nil {
		return c, fmt.Errorf("open configuration as a regular file without links: %w", err)
	}
	defer file.Close()
	if !validConfigFile(info) || info.Size() > maxConfigBytes {
		return c, errors.New("configuration must be a regular file owned by the current user, mode 0600 or 0400, and at most 1 MiB")
	}

	data, err := io.ReadAll(io.LimitReader(file, maxConfigBytes+1))
	if err != nil {
		return c, err
	}

	after, err := file.Stat()
	if err != nil || !validConfigFile(after) || int64(len(data)) != info.Size() || len(data) > maxConfigBytes ||
		!info.ModTime().Equal(after.ModTime()) || configChangeTime(info) != configChangeTime(after) || after.Size() != info.Size() {

		return c, errors.New("configuration changed while being read")
	}

	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&c); err != nil {
		return c, fmt.Errorf("invalid TOML configuration: %w", err)
	}

	return c, c.validate()
}

func validConfigFile(info fs.FileInfo) bool {
	return privateFile(info) && (info.Mode().Perm() == 0o600 || info.Mode().Perm() == 0o400)
}

var aliasPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

func (c config) validate() error {
	if c.Transport != "http" && c.Transport != "stdio" {
		return errors.New("transport must be http or stdio")
	}

	host, port, err := net.SplitHostPort(c.Listen)
	ip := net.ParseIP(host)
	number, portErr := strconv.Atoi(port)
	if err != nil || portErr != nil || number < 1 || number > 65535 ||
		(host != "localhost" && (ip == nil || !ip.IsLoopback())) {

		return errors.New("listen must use a loopback address and numeric port")
	}

	if c.MaxFileBytes < 1 || c.MaxFileBytes > 16<<20 || c.MaxResponseBytes < 1024 ||
		c.MaxResponseBytes > 4<<20 || c.MaxSearchResults < 1 || c.MaxSearchResults > 1000 ||
		c.MaxConcurrent < 1 || c.MaxConcurrent > 32 || c.TimeoutSeconds < 1 || c.TimeoutSeconds > 120 {

		return errors.New("invalid file, response, search, concurrency or timeout limit")
	}

	if c.TaskTimeoutSeconds < 1 || c.TaskTimeoutSeconds > 600 {
		return errors.New("task_timeout_seconds must be between 1 and 600")
	}

	if c.TaskMaxOutputBytes < 256 || c.TaskMaxOutputBytes > 4<<20 {
		return errors.New("task_max_output_bytes must be between 256 and 4194304")
	}

	if c.AuditMaxBytes < 4096 || c.AuditMaxBytes > 256<<20 {
		return errors.New("audit_max_bytes must be between 4096 and 268435456")
	}

	if strings.TrimSpace(c.AuditPath) == "" {
		return errors.New("audit_path is required when auditing is enabled")
	}

	if len(c.Projects) > 128 {
		return errors.New("at most 128 projects are supported")
	}

	if err := validateGlobs(c.Exclude); err != nil {
		return err
	}

	for alias, project := range c.Projects {
		if !aliasPattern.MatchString(alias) || !filepath.IsAbs(project.Root) ||
			filepath.Clean(project.Root) != project.Root || project.Root == "/" || len(project.Description) > 512 {

			return fmt.Errorf("invalid project configuration for %q", alias)
		}

		if err := validateProjectRoot(project.Root); err != nil {
			return fmt.Errorf("project %q: %w", alias, err)
		}

		if err := validateGlobs(project.Exclude); err != nil {
			return err
		}

		if err := validateTasks(alias, project.Tasks); err != nil {
			return err
		}
	}

	return nil
}

func validateTasks(alias string, tasks map[string]taskConfig) error {
	if len(tasks) > 64 {
		return fmt.Errorf("project %q defines more than 64 tasks", alias)
	}

	for name, task := range tasks {
		if !aliasPattern.MatchString(name) {
			return fmt.Errorf("project %q has an invalid task name %q", alias, name)
		}

		if len(task.Description) > 512 {
			return fmt.Errorf("task %q in project %q has a description longer than 512 bytes", name, alias)
		}

		if len(task.Command) < 1 || len(task.Command) > 64 {
			return fmt.Errorf("task %q in project %q must define between 1 and 64 command items", name, alias)
		}

		exe := task.Command[0]
		if strings.TrimSpace(exe) == "" || len(exe) > 4096 || !utf8.ValidString(exe) || strings.IndexFunc(exe, unicode.IsControl) >= 0 {
			return fmt.Errorf("task %q in project %q has an invalid executable", name, alias)
		}

		for _, arg := range task.Command {
			if len(arg) > 4096 || !utf8.ValidString(arg) || strings.ContainsRune(arg, '\x00') {
				return fmt.Errorf("task %q in project %q has an invalid command argument", name, alias)
			}
		}

		if task.TimeoutSeconds != 0 && (task.TimeoutSeconds < 1 || task.TimeoutSeconds > 600) {
			return fmt.Errorf("task %q in project %q timeout_seconds must be between 1 and 600", name, alias)
		}

		if task.MaxOutputBytes != 0 && (task.MaxOutputBytes < 256 || task.MaxOutputBytes > 4<<20) {
			return fmt.Errorf("task %q in project %q max_output_bytes must be between 256 and 4194304", name, alias)
		}
	}

	return nil
}

func validateGlobs(patterns []string) error {
	for _, pattern := range patterns {
		if pattern == "" || len(pattern) > 512 || !doublestar.ValidatePattern(pattern) {
			return fmt.Errorf("invalid glob %q", pattern)
		}
	}

	return nil
}

func writeConfig(name string, c config, create bool) error {
	if err := c.validate(); err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		return err
	}

	name, err := localPath(name)
	if err != nil {
		return err
	}

	parent, err := trustedParent(name)
	if err != nil {
		return err
	}
	defer parent.Close()
	dir := int(parent.Fd())
	temp := ".uplink-" + rand.Text()
	fd, err := unix.Openat(dir, temp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(dir, temp, 0)
	file := os.NewFile(uintptr(fd), temp)
	writeErr := toml.NewEncoder(file).Encode(c)
	if writeErr == nil {
		writeErr = file.Chmod(0o600)
	}

	if writeErr == nil {
		writeErr = file.Sync()
	}

	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}

	if create {
		return renameNew(dir, temp, filepath.Base(name))
	}

	return unix.Renameat(dir, temp, dir, filepath.Base(name))
}

func lockConfig(name string) (*os.File, error) {
	name, err := localPath(name)
	if err != nil {
		return nil, err
	}

	parent, err := trustedParent(name)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	file, _, err := openPrivateFileAt(int(parent.Fd()), filepath.Base(name)+".lock", unix.O_CREAT|unix.O_RDWR)
	if err != nil {
		return nil, err
	}

	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil {
		_ = file.Close()
		return nil, err
	}

	return file, nil
}

func defaultConfigPath() (string, error) {
	if dir := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "uplink", "config.toml"), nil
	}

	home, err := os.UserHomeDir()
	return filepath.Join(home, ".config", "uplink", "config.toml"), err
}

func auditFilename(c config, configPath string) string {
	if filepath.IsAbs(c.AuditPath) {
		return filepath.Clean(c.AuditPath)
	}

	return filepath.Join(filepath.Dir(configPath), strings.TrimSpace(c.AuditPath))
}
