package main

import (
	"errors"
	"net"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// tryLock takes an exclusive lock without waiting. busy means another process has it.
func tryLock(f *os.File) (busy bool, err error) {
	// Windows locks block reads too, so lock a byte far past the PID that
	// others need to read.
	at := &windows.Overlapped{Offset: 1 << 30}
	err = windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, at)
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION), err
}

// Windows has no umask or file modes for sockets: the access rights of the
// directory decide who can connect.
func listenPrivate(path string) (net.Listener, error) { return net.Listen("unix", path) }

func setSocketMode(string, os.FileMode) error { return nil }

// detachedProcess starts the daemon without a console, so closing the terminal
// does not end it.
func detachedProcess() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP}
}

// colorTerminal also switches on ANSI escape processing, which older consoles
// leave off.
func colorTerminal(f *os.File) bool {
	h := windows.Handle(f.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		return false
	}
	return windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}

// PowerShell and cmd end piped text with CRLF.
func trimNewline(s string) string {
	if t, ok := strings.CutSuffix(s, "\r\n"); ok {
		return t
	}
	return strings.TrimSuffix(s, "\n")
}
