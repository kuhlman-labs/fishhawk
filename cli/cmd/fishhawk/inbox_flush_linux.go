package main

import "golang.org/x/sys/unix"

func flushInboxInput(fd int) error {
	return unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIFLUSH)
}
