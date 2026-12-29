//go:build unix

package main

import (
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
)

// tryLock takes an exclusive lock without waiting. busy means another process has it.
func tryLock(f *os.File) (busy bool, err error) {
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	return errors.Is(err, syscall.EWOULDBLOCK), err
}

// listenPrivate creates the socket with no moment in which others could connect
// before its mode is set.
func listenPrivate(path string) (net.Listener, error) {
	old := syscall.Umask(0o177)
	defer syscall.Umask(old)
	return net.Listen("unix", path)
}

func setSocketMode(path string, mode os.FileMode) error { return os.Chmod(path, mode) }

// detachedProcess puts the daemon in its own session, away from the terminal.
func detachedProcess() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }

func colorTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func trimNewline(s string) string { return strings.TrimSuffix(s, "\n") }
