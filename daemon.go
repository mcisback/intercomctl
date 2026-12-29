//go:build unix

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v3"
)

const (
	maxSocketPath = 100
	// Set for the background child so that it survives its terminal.
	envDetached = "INTERCOM_DETACHED"
	// Lets tests observe the starting state.
	envReplayDelay = "INTERCOM_TEST_REPLAY_DELAY"
)

type paths struct{ dir, socket string }

func resolvePaths() (paths, error) {
	p := paths{dir: os.Getenv("INTERCOM_DIR"), socket: os.Getenv("INTERCOM_SOCKET")}
	if p.dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return p, fmt.Errorf("cannot find the home directory: %w; set INTERCOM_DIR", err)
		}
		p.dir = filepath.Join(home, ".intercom")
	}
	if p.socket == "" {
		p.socket = filepath.Join(p.dir, "intercom.sock")
	}
	return p, nil
}

func checkSocketPath(path string) error {
	if len(path) > maxSocketPath {
		return fmt.Errorf("the socket path %s is longer than %d bytes; set INTERCOM_DIR to a shorter path", path, maxSocketPath)
	}
	return nil
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "%s "+format+"\n", append([]any{time.Now().Format(time.RFC3339)}, args...)...)
}

type startResult struct {
	Started bool   `json:"started"`
	Reason  string `json:"reason,omitempty"`
	PID     int    `json:"pid"`
	Socket  string `json:"socket,omitempty"`
}

func alreadyRunning(pid int) error {
	return printJSON(startResult{Reason: "already running", PID: pid})
}

// acquireLock returns the held lock file, or a nil file and the holder's PID.
func acquireLock(path string) (*os.File, int, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, 0, fmt.Errorf("open the lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		defer f.Close()
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, 0, fmt.Errorf("lock %s: %w; use a directory on a local file system", path, err)
		}
		// The holder may not have written its PID yet.
		for i := 0; ; i++ {
			b, _ := os.ReadFile(path)
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err == nil || i == 100 {
				return nil, pid, nil
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err = f.Truncate(0); err == nil {
		_, err = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	}
	if err != nil {
		f.Close()
		return nil, 0, fmt.Errorf("write the lock file: %w", err)
	}
	return f, 0, nil
}

func listenUnix(path string) (net.Listener, error) {
	mode := os.FileMode(0o600)
	if v := os.Getenv("INTERCOM_SOCKET_MODE"); v != "" {
		n, err := strconv.ParseUint(v, 8, 32)
		if err != nil || n > 0o777 {
			return nil, fmt.Errorf("invalid INTERCOM_SOCKET_MODE %q: use an octal mode such as 0660", v)
		}
		mode = os.FileMode(n)
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket; remove it or set INTERCOM_SOCKET to another path", path)
		}
		// The lock guards the directory only; the socket may belong to a daemon of another one.
		if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
			conn.Close()
			return nil, fmt.Errorf("another daemon is listening on %s; stop it or set INTERCOM_SOCKET to another path", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove the stale socket: %w", err)
		}
	}
	// No moment in which others could connect before the mode is set.
	old := syscall.Umask(0o177)
	ln, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	// serve removes the file itself, last, because stop waits for that.
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := os.Chmod(path, mode); err != nil {
		ln.Close()
		return nil, fmt.Errorf("set the socket mode: %w", err)
	}
	return ln, nil
}

func loadToken(dir string) (string, error) {
	if t := os.Getenv("INTERCOM_TOKEN"); t != "" {
		return t, nil
	}
	path := filepath.Join(dir, "token")
	b, err := os.ReadFile(path)
	if t := strings.TrimSpace(string(b)); err == nil && t != "" {
		return t, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read the token: %w", err)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate a token: %w", err)
	}
	t := hex.EncodeToString(raw)
	if err := os.WriteFile(path, []byte(t+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("store the token: %w", err)
	}
	return t, nil
}

// serve runs the daemon in the foreground until it is told to stop.
func serve(tcp string) error {
	if os.Getenv(envDetached) != "" {
		signal.Ignore(syscall.SIGHUP)
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)

	p, err := resolvePaths()
	if err != nil {
		return err
	}
	if err := checkSocketPath(p.socket); err != nil {
		return err
	}
	if err := os.MkdirAll(p.dir, 0o700); err != nil {
		return fmt.Errorf("create the directory: %w; set INTERCOM_DIR to a writable path", err)
	}
	lock, holder, err := acquireLock(filepath.Join(p.dir, "daemon.lock"))
	if err != nil {
		return err
	}
	if lock == nil {
		return alreadyRunning(holder)
	}
	defer lock.Close()
	defer lock.Truncate(0) // no stale PID for the next holder's rivals to read

	ln, err := listenUnix(p.socket)
	if err != nil {
		return err
	}
	defer os.Remove(p.socket)
	defer ln.Close()

	srv := newServer(Status{Version: version, PID: os.Getpid(), StartedAt: time.Now().UTC(), Dir: p.dir, Socket: p.socket})
	apps := []*fiber.App{srv.newApp("")}
	listeners := []net.Listener{ln}
	if tcp != "" {
		token, err := loadToken(p.dir)
		if err != nil {
			return err
		}
		tl, err := net.Listen("tcp", tcp)
		if err != nil {
			return fmt.Errorf("listen on %s: %w; choose a free address with --tcp", tcp, err)
		}
		defer tl.Close()
		srv.info.TCP = tl.Addr().String()
		apps = append(apps, srv.newApp(token))
		listeners = append(listeners, tl)
	}

	failed := make(chan error, len(apps)+1)
	for i, app := range apps {
		go func() {
			err := app.Listener(listeners[i], fiber.ListenConfig{DisableStartupMessage: true})
			if err != nil && !isClosed(srv.down) {
				failed <- fmt.Errorf("serve %s: %w", listeners[i].Addr(), err)
			}
		}()
	}
	logf("listening on %s %s (pid %d)", p.socket, srv.info.TCP, os.Getpid())

	go func() {
		if d, err := time.ParseDuration(os.Getenv(envReplayDelay)); err == nil {
			time.Sleep(d)
		}
		start := time.Now()
		skipped, err := srv.store.Load(filepath.Join(p.dir, "log.jsonl"))
		if err != nil {
			failed <- err
			return
		}
		if skipped > 0 {
			logf("skipped %d unreadable lines in log.jsonl", skipped)
		}
		participants, messages := srv.store.Counts()
		logf("ready: %d participants, %d messages, replayed in %s", participants, messages, time.Since(start).Round(time.Millisecond))
		close(srv.ready)
	}()

	select {
	case sig := <-sigs:
		logf("stopping on %s", sig)
	case <-srv.down:
		logf("stopping on request")
	case err = <-failed:
	}
	srv.stop()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	for i, app := range apps {
		go func() {
			if err := app.ShutdownWithContext(ctx); err != nil {
				logf("shutdown: %v", err)
			}
			// Covers a shutdown that arrived before the server took the listener.
			listeners[i].Close()
			done <- struct{}{}
		}()
	}
	for range apps {
		<-done
	}
	if cerr := srv.store.Close(); cerr != nil {
		logf("close the log: %v", cerr)
	}
	return err
}

type child struct {
	cmd     *exec.Cmd
	exited  chan error
	started time.Time
	logFrom int64
}

func spawn(dir, tcp string) (*child, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find the executable: %w; run 'intercomctl serve' instead", err)
	}
	logFile, err := os.OpenFile(filepath.Join(dir, "daemon.log"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open daemon.log: %w", err)
	}
	defer logFile.Close()
	from, err := logFile.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, fmt.Errorf("open daemon.log: %w", err)
	}
	args := []string{"serve"}
	if tcp != "" {
		args = append(args, "--tcp", tcp)
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), envDetached+"=1")
	cmd.Stdout, cmd.Stderr = logFile, logFile // a nil Stdin is /dev/null
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start the daemon: %w; run 'intercomctl serve' instead", err)
	}
	c := &child{cmd: cmd, exited: make(chan error, 1), started: time.Now(), logFrom: from}
	go func() { c.exited <- cmd.Wait() }()
	return c, nil
}

// failure describes a child that did not come up, quoting the end of its log.
func (c *child) failure(dir, cause string) error {
	b, err := os.ReadFile(filepath.Join(dir, "daemon.log"))
	if err == nil && int64(len(b)) >= c.logFrom {
		b = b[c.logFrom:]
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	lines = lines[max(0, len(lines)-5):]
	return fmt.Errorf("the daemon did not start (%s): %s; fix the cause, see %s, and run: intercomctl serve -d",
		cause, strings.Join(lines, " | "), filepath.Join(dir, "daemon.log"))
}

// detach starts the daemon in the background and returns once it is ready.
func detach(ctx context.Context, tcp string) error {
	p, err := resolvePaths()
	if err != nil {
		return err
	}
	if err := checkSocketPath(p.socket); err != nil {
		return err
	}
	cl := newSocketClient(p.socket)
	probe := func() (Status, error) {
		c, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		return cl.status(c)
	}

	var own *child
	st, err := probe()
	if err != nil {
		if err := os.MkdirAll(p.dir, 0o700); err != nil {
			return fmt.Errorf("create the directory: %w; set INTERCOM_DIR to a writable path", err)
		}
		if own, err = spawn(p.dir, tcp); err != nil {
			return err
		}
	}
	lastAnswer := time.Now()
	gone := false // the child lost the lock and exited
	for {
		st, err = probe()
		switch {
		case err == nil && st.Ready:
			if own != nil && st.PID == own.cmd.Process.Pid {
				return printJSON(startResult{Started: true, PID: st.PID, Socket: st.Socket})
			}
			return alreadyRunning(st.PID)
		case err == nil:
			lastAnswer = time.Now()
		case time.Since(lastAnswer) > 5*time.Second:
			if own == nil {
				return fmt.Errorf("the running daemon stopped answering: %v; run: intercomctl serve -d", err)
			}
			_ = own.cmd.Process.Kill() // it may already have exited
			return own.failure(p.dir, "no answer for 5 seconds")
		case own == nil && time.Since(lastAnswer) > 500*time.Millisecond,
			gone && time.Since(own.started) > 500*time.Millisecond:
			// The daemon or lock holder we saw is not answering: it was
			// probably on its way out.
			if own, err = spawn(p.dir, tcp); err != nil {
				return err
			}
			gone = false
		}
		var exited chan error
		if own != nil && !gone {
			exited = own.exited
		}
		select {
		case err := <-exited:
			if err != nil {
				return own.failure(p.dir, err.Error())
			}
			gone = true
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
