package main

import "golang.org/x/sys/unix"

func flushInboxInput(fd int) error {
	return unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, unix.TCIFLUSH)
}
