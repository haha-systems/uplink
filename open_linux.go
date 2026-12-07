package main

import "golang.org/x/sys/unix"

func containedOpen(dirfd int, name string, flags int) (int, error) {
	return unix.Openat2(dirfd, name, &unix.OpenHow{
		Flags: uint64(flags), Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
}

func inspectAt(dirfd int, name string, info *unix.Stat_t) error {
	fd, err := containedOpen(dirfd, name, unix.O_PATH|unix.O_CLOEXEC)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Fstat(fd, info)
}
