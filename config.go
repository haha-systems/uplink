package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/pelletier/go-toml/v2"
	"golang.org/x/sys/unix"
)

const maxConfigBytes = 1 << 20

type projectConfig struct {
	Root        string   `toml:"root"`
	Description string   `toml:"description,omitempty"`
	Exclude     []string `toml:"exclude,omitempty"`
}

type config struct {
	Transport        string                   `toml:"transport"`
	Listen           string                   `toml:"listen"`
	Exclude          []string                 `toml:"exclude"`
	RespectGitignore bool                     `toml:"respect_gitignore"`
	MaxFileBytes     int64                    `toml:"max_file_bytes"`
	MaxResponseBytes int                      `toml:"max_response_bytes"`
	MaxSearchResults int                      `toml:"max_search_results"`
	MaxConcurrent    int                      `toml:"max_concurrent"`
	TimeoutSeconds   int                      `toml:"timeout_seconds"`
	Audit            bool                     `toml:"audit"`
	AuditPath        string                   `toml:"audit_path"`
	Projects         map[string]projectConfig `toml:"projects"`
}

func defaults() config {
	return config{
		Transport: "http", Listen: "127.0.0.1:8765", RespectGitignore: true,
		MaxFileBytes: 1 << 20, MaxResponseBytes: 256 << 10, MaxSearchResults: 100,
		MaxConcurrent: 4, TimeoutSeconds: 15, Audit: true,
		AuditPath: "audit.jsonl", Projects: map[string]projectConfig{},
	}
}

func loadConfig(name string) (config, error) {
	c := defaults()
	file, err := os.Open(name)
	if err != nil {
		return c, err
	}
	defer file.Close()
	if err := toml.NewDecoder(io.LimitReader(file, maxConfigBytes+1)).DisallowUnknownFields().Decode(&c); err != nil {
		return c, err
	}

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxConfigBytes {
		return c, errors.New("configuration must be a regular file of at most 1 MiB")
	}

	return c, c.validate()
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

	if c.Audit && c.AuditPath == "" {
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

		if err := validateGlobs(project.Exclude); err != nil {
			return err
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

	file, err := os.CreateTemp(filepath.Dir(name), ".uplink-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	writeErr := toml.NewEncoder(file).Encode(c)
	if writeErr == nil {
		writeErr = file.Sync()
	}

	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}

	if create {
		return os.Link(file.Name(), name)
	}

	return os.Rename(file.Name(), name)
}

func lockConfig(name string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		return nil, err
	}

	fd, err := unix.Open(name+".lock", unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}

	file := os.NewFile(uintptr(fd), name+".lock")
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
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
