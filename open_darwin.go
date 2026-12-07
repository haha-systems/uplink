package main

import "golang.org/x/sys/unix"

func containedOpen(dirfd int, name string, flags int) (int, error) {
	return unix.Openat(dirfd, name, flags|unix.O_NOFOLLOW_ANY, 0)
}

func inspectAt(dirfd int, name string, info *unix.Stat_t) error {
	// This metadata check avoids opening stable special files. The actual
	// open uses O_NOFOLLOW_ANY, then verifies identity on the descriptor.
	return unix.Fstatat(dirfd, name, info, unix.AT_SYMLINK_NOFOLLOW)
}
