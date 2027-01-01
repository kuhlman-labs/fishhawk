//go:build linux || darwin

package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	verifyOutputDirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	verifyOutputLimit    = 8 << 20
	verifyOutputDirLimit = 256 << 20
	verifyOutputCut      = "\n... [verify output truncated] ...\n"
)

var verifyOutputNameRE = regexp.MustCompile(`^verify-v1-[0-9a-f]{32}\.log$`)

func defaultVerifyOutputBase() string {
	if runtime.GOOS == "darwin" {
		return "/private/var/tmp"
	}
	return "/var/tmp"
}

// The only variable part of the directory is the runner's effective uid.
// Keep the same descriptor through creation, inspection and cleanup.
func init() {
	verifyOutputBase = defaultVerifyOutputBase()
	saveVerifyOutput = hostVerifyOutput.save
}

func verifyOutputDirName(uid int) string {
	return fmt.Sprintf("fishhawk-verify-output-%d", uid)
}

func checkVerifyOutputGit(fd int) error {
	var st unix.Stat_t
	err := unix.Fstatat(fd, ".git", &st, unix.AT_SYMLINK_NOFOLLOW)
	switch err {
	case unix.ENOENT:
		return nil
	case nil:
		return errors.New("verify output directory inside a checkout")
	default:
		return err
	}
}

func openVerifyOutputDir(base string, uid int) (*os.File, error) {
	fd, err := unix.Open("/", verifyOutputDirFlags, 0)
	if err != nil {
		return nil, err
	}
	// The parent is a fixed physical path, never supplied by a gate.
	for _, part := range strings.Split(strings.TrimPrefix(base, "/"), "/") {
		if err = checkVerifyOutputGit(fd); err != nil {
			break
		}
		next, openErr := unix.Openat(fd, part, verifyOutputDirFlags, 0)
		if openErr != nil {
			err = openErr
			break
		}
		_ = unix.Close(fd)
		fd = next
	}
	defer func() { _ = unix.Close(fd) }()
	if err != nil {
		return nil, err
	}
	if err = checkVerifyOutputGit(fd); err != nil {
		return nil, err
	}

	name := verifyOutputDirName(uid)
	if err = unix.Mkdirat(fd, name, 0700); err != nil && err != unix.EEXIST {
		return nil, err
	}
	leaf, err := unix.Openat(fd, name, verifyOutputDirFlags, 0)
	if err != nil {
		return nil, err
	}
	dir := os.NewFile(uintptr(leaf), filepath.Join(base, name))
	var st unix.Stat_t
	if err = unix.Fstat(leaf, &st); err == nil {
		if int(st.Uid) != uid || st.Mode != unix.S_IFDIR|0700 {
			err = errors.New("verify output directory must be runner-owned and mode 0700")
		} else {
			err = checkVerifyOutputGit(leaf)
		}
	}
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

type verifyOutputStore struct {
	now    func() time.Time
	name   func() string
	write  func(int, []byte) (int, error)
	close  func(int) error
	names  func(*os.File) ([]string, error)
	unlink func(int, string, int) error
}

var hostVerifyOutput = verifyOutputStore{
	now: time.Now,
	name: func() string {
		var id [16]byte
		rand.Read(id[:])
		return "verify-v1-" + hex.EncodeToString(id[:]) + ".log"
	},
	write:  unix.Write,
	close:  unix.Close,
	unlink: unix.Unlinkat,
	names:  func(dir *os.File) ([]string, error) { return dir.Readdirnames(-1) },
}

func boundVerifyOutput(s string) string {
	if len(s) <= verifyOutputLimit {
		return s
	}
	room := verifyOutputLimit - len(verifyOutputCut)
	return s[:room/2] + verifyOutputCut + s[len(s)-(room-room/2):]
}

func (s verifyOutputStore) save(base, redacted string) (path string, pruned verifyOutputPruned, writeErr, cleanupErr error) {
	uid := os.Geteuid()
	dir, err := openVerifyOutputDir(base, uid)
	if err != nil {
		return "", pruned, err, nil
	}
	defer func() { _ = dir.Close() }()
	fd := int(dir.Fd())
	name := s.name()
	// Exclude this name even if exclusive creation collides with an old peer.
	defer func() {
		var sweepErr error
		pruned, sweepErr = s.sweep(dir, name, uid, s.now(), writeErr == nil)
		cleanupErr = errors.Join(cleanupErr, sweepErr)
	}()
	file, err := unix.Openat(fd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return "", pruned, err, nil
	}
	data := []byte(boundVerifyOutput(redacted))
	n, err := s.write(file, data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err = errors.Join(err, s.close(file)); err != nil {
		return "", pruned, err, s.unlink(fd, name, 0)
	}
	return filepath.Join(dir.Name(), name), pruned, nil, nil
}

func (s verifyOutputStore) sweep(dir *os.File, current string, uid int, now time.Time, saved bool) (verifyOutputPruned, error) {
	ageCutoff := now.Add(-7 * 24 * time.Hour)
	sizeCutoff := now.Add(-time.Hour)
	type peer struct {
		name     string
		modified time.Time
		size     int64
	}
	var pruned verifyOutputPruned
	var total int64
	var peers []peer
	names, err := s.names(dir)
	fd := int(dir.Fd())
	// Concurrent sweeps may remove an entry between listing, stat and unlink.
	// Keep only the first real error and continue with the remaining names.
	record := func(e error) {
		if err == nil && e != unix.ENOENT {
			err = e
		}
	}
	for _, name := range names {
		if !verifyOutputNameRE.MatchString(name) {
			continue
		}
		var st unix.Stat_t
		if e := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); e != nil {
			record(e)
			continue
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != uid {
			continue
		}
		total += st.Size
		if name == current {
			continue
		}
		modified := time.Unix(st.Mtim.Unix())
		if modified.Before(ageCutoff) {
			if e := s.unlink(fd, name, 0); e == nil || e == unix.ENOENT {
				total -= st.Size
			} else {
				record(e)
			}
			continue // A failed age removal stays charged but is never retried.
		}
		// A recent peer may still be open for writing under its final name.
		if saved && !modified.After(sizeCutoff) {
			peers = append(peers, peer{name, modified, st.Size})
		}
	}
	if total <= verifyOutputDirLimit {
		return pruned, err
	}
	slices.SortFunc(peers, func(a, b peer) int {
		if order := a.modified.Compare(b.modified); order != 0 {
			return order
		}
		return strings.Compare(a.name, b.name)
	})
	for _, p := range peers {
		if total <= verifyOutputDirLimit {
			break
		}
		e := s.unlink(fd, p.name, 0)
		if e != nil && e != unix.ENOENT {
			record(e)
			continue
		}
		total -= p.size
		if e == nil {
			pruned.files++
			pruned.bytes += p.size
		}
	}
	return pruned, err
}
