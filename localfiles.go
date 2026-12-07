package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
)

func localPath(name string) (string, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}

	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", err
	}

	return filepath.Join(parent, filepath.Base(abs)), nil
}

// trustedParent pins the directory and verifies every ancestor, including
// sticky system temporary directories where individual entries remain owned.
func trustedParent(name string) (*os.File, error) {
	dir := filepath.Dir(name)
	current, err := os.Open("/")
	if err != nil {
		return nil, err
	}

	if dir == "/" {
		return current, nil
	}

	for _, part := range strings.Split(strings.TrimPrefix(dir, "/"), "/") {
		next, info, err := openBelow(current, part, true)
		_ = current.Close()
		if err != nil {
			return nil, fmt.Errorf("open local settings directory: %w", err)
		}

		if !trustedDirectory(info) {
			_ = next.Close()
			return nil, errors.New("settings directory has unsafe ownership or write permissions")
		}

		current = next
	}

	return current, nil
}

func trustedDirectory(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}

	owner := int(stat.Uid)
	return (owner == 0 || owner == os.Geteuid()) &&
		(info.Mode().Perm()&0o022 == 0 || (owner == 0 && info.Mode()&os.ModeSticky != 0))
}

func privateFile(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && stat.Nlink == 1 &&
		info.Mode().IsRegular() && info.Mode().Perm()&0o177 == 0 &&
		info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == 0
}

func validateProjectRoot(name string) error {
	name = normalized(name)
	homes := []string{os.Getenv("HOME")}
	if account, err := user.Current(); err == nil {
		homes = append(homes, account.HomeDir)
	}

	for _, home := range homes {
		if !filepath.IsAbs(home) {
			continue
		}

		paths := []string{home}
		if resolved, err := filepath.EvalSymlinks(home); err == nil {
			paths = append(paths, resolved)
		}

		for _, candidate := range paths {
			if name == normalized(candidate) || strings.HasPrefix(normalized(candidate), strings.TrimSuffix(name, "/")+"/") {
				return errors.New("project root must not contain a user home directory")
			}

			for _, child := range []string{".config", ".local/share/keyrings", "library", "library/mail", "library/messages", "library/safari"} {
				target := filepath.Join(normalized(candidate), child)
				if name == target || (child != "library" && strings.HasPrefix(name, target+"/")) {
					return errors.New("project root is a sensitive home directory")
				}
			}
		}
	}

	if parent := filepath.Dir(name); parent == "/users" || parent == "/home" {
		return errors.New("project root must not be a user home directory")
	}

	switch name {
	case "/", "/users", "/home", "/root", "/private", "/private/var", "/var", "/tmp", "/private/tmp", "/private/var/folders", "/var/folders",
		"/volumes", "/mnt", "/media", "/library", "/applications":
		return errors.New("project root is a sensitive or broad system directory")
	}

	for _, base := range []string{
		"/etc", "/private/etc", "/dev", "/proc", "/sys", "/system", "/usr",
		"/bin", "/sbin", "/run", "/private/var/db", "/var/db", "/var/run", "/opt/homebrew",
	} {
		if name == base || strings.HasPrefix(name, base+"/") {
			return errors.New("project root is a sensitive system directory")
		}
	}

	for component := range strings.SplitSeq(name, "/") {
		switch component {
		case ".git", ".ssh", ".gnupg", ".aws", ".azure", ".kube", ".docker", ".password-store", "keychains":
			return errors.New("project root is inside a sensitive directory")
		}
	}

	return nil
}
