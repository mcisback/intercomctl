//go:build unix

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "icbin")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "intercomctl")
	args := []string{"build", "-o", binary}
	if raceEnabled {
		args = append(args, "-race")
	}
	cmd := exec.Command("go", append(args, ".")...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		panic(err)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type bus struct {
	t   *testing.T
	dir string
	env []string
}

// newBus prepares an empty directory without a daemon.
func newBus(t *testing.T, env ...string) *bus {
	t.Helper()
	dir, err := os.MkdirTemp("", "ic") // t.TempDir can exceed the socket path limit
	if err != nil {
		t.Fatal(err)
	}
	b := &bus{t: t, dir: dir}
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "INTERCOM_") && !strings.HasPrefix(v, "NO_COLOR=") {
			b.env = append(b.env, v)
		}
	}
	// A race detected in the daemon is written to daemon.log.
	// Without the second setting a race-built binary lingers 1 s on every exit.
	b.env = append(append(b.env, "INTERCOM_DIR="+dir, "GORACE=atexit_sleep_ms=0"), env...)
	t.Cleanup(func() {
		b.run("stop")
		log, _ := os.ReadFile(filepath.Join(dir, "daemon.log"))
		if bytes.Contains(log, []byte("DATA RACE")) || bytes.Contains(log, []byte("panic")) || bytes.Contains(log, []byte("internal error")) {
			t.Errorf("daemon.log:\n%s", log)
		}
		os.RemoveAll(dir)
	})
	return b
}

// startBus also starts a daemon and registers agents Ann and Bob.
func startBus(t *testing.T, env ...string) *bus {
	t.Helper()
	b := newBus(t, env...)
	b.ok("serve", "-d")
	b.ok("register", "--agent", "Ann")
	b.ok("register", "--agent", "Bob", "--roles", "dev")
	return b
}

type result struct {
	out, err string
	code     int
}

func (b *bus) command(args ...string) *exec.Cmd {
	cmd := exec.Command(binary, args...)
	cmd.Env = b.env
	return cmd
}

func (b *bus) exec(stdin string, args ...string) result {
	cmd := b.command(args...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := cmd.Start(); err != nil {
		b.t.Error(err)
		return result{code: -1}
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		cmd.Process.Kill()
		<-done
		b.t.Errorf("%v hangs", args)
	}
	if strings.Contains(errOut.String(), "DATA RACE") || strings.Contains(errOut.String(), "goroutine ") {
		b.t.Errorf("%v: %s", args, errOut.String())
	}
	return result{out.String(), errOut.String(), cmd.ProcessState.ExitCode()}
}

func (b *bus) run(args ...string) result { return b.exec("", args...) }

// ok runs a command that must succeed and returns its stdout.
func (b *bus) ok(args ...string) string {
	b.t.Helper()
	r := b.run(args...)
	if r.code != 0 {
		b.t.Errorf("%v: exit %d: %s", args, r.code, r.err)
	}
	return r.out
}

// fail expects the exit code and a one-line JSON error containing phrase.
func (b *bus) fail(code int, phrase string, args ...string) {
	b.t.Helper()
	b.check(b.run(args...), code, phrase, args)
}

func (b *bus) check(r result, code int, phrase string, args []string) {
	b.t.Helper()
	var e errorBody
	line, help, _ := strings.Cut(r.err, "\n")
	if r.code != code || r.out != "" || (help != "" && !strings.HasPrefix(help, "\n")) || json.Unmarshal([]byte(line), &e) != nil || !strings.Contains(e.Error, phrase) {
		b.t.Errorf("%v: exit %d, stdout %q, stderr %q; want exit %d and %q", args, r.code, r.out, r.err, code, phrase)
	}
}

func decodeAs[T any](t *testing.T, s string) (v T) {
	t.Helper()
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Errorf("bad JSON %q: %v", s, err)
	}
	return v
}

func (b *bus) status() Status { b.t.Helper(); return decodeAs[Status](b.t, b.ok("status")) }

func (b *bus) read(args ...string) []Message {
	b.t.Helper()
	return decodeAs[[]Message](b.t, b.ok(append([]string{"read"}, args...)...))
}

func text(m Message) (s string) {
	json.Unmarshal(m.Data, &s)
	return s
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !cond(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestNoDaemon(t *testing.T) {
	b := newBus(t)
	for _, args := range [][]string{
		{"who"}, {"send", "--id", "Ann", "--to", "Bob", "--data", "x"}, {"read", "--id", "Ann"},
		{"status"}, {"stop"}, {"watch"}, {"console", "--user", "Dan"}, {"register", "--agent", "Ann"},
		{"ask", "--id", "Ann", "--to", "Bob", "--data", "x"}, {"history", "--all"}, {"pending", "--all"},
	} {
		start := time.Now()
		b.fail(1, "cannot reach the daemon at "+filepath.Join(b.dir, "intercom.sock"), args...)
		if time.Since(start) > 3*time.Second {
			t.Error(args, "was slow")
		}
	}
	if entries, _ := os.ReadDir(b.dir); len(entries) != 0 {
		t.Error("files were created:", entries)
	}
	// A missing directory stays missing.
	missing := filepath.Join(b.dir, "none")
	b.env = append(b.env, "INTERCOM_DIR="+missing)
	b.fail(1, "start it with: intercomctl serve -d", "who")
	if _, err := os.Stat(missing); err == nil {
		t.Error("directory created")
	}
	b.env = append(b.env, "INTERCOM_URL=http://127.0.0.1:1")
	b.fail(1, "cannot reach the daemon at http://127.0.0.1:1", "who")
	b.env = b.env[:len(b.env)-2]
}

func TestServeDetach(t *testing.T) {
	b := newBus(t)
	first := decodeAs[startResult](t, b.ok("serve", "-d"))
	if !first.Started || first.PID == 0 || first.Socket != filepath.Join(b.dir, "intercom.sock") {
		t.Fatalf("%+v", first)
	}
	second := decodeAs[startResult](t, b.ok("serve", "--detach"))
	if second.Started || second.Reason != "already running" || second.PID != first.PID {
		t.Errorf("%+v", second)
	}
	fg := decodeAs[startResult](t, b.ok("serve"))
	if fg.Started || fg.PID != first.PID {
		t.Errorf("foreground: %+v", fg)
	}
	// It has its own session and survives the loss of a terminal.
	if sid, _, errno := syscall.Syscall(syscall.SYS_GETSID, uintptr(first.PID), 0, 0); errno != 0 || int(sid) != first.PID {
		t.Error("not a session leader", sid, errno)
	}
	syscall.Kill(first.PID, syscall.SIGHUP)
	time.Sleep(200 * time.Millisecond)
	if st := b.status(); !st.Ready || st.PID != first.PID {
		t.Errorf("%+v", st)
	}
	for name, mode := range map[string]os.FileMode{"intercom.sock": 0o600, "log.jsonl": 0o600, "daemon.log": 0o600} {
		if fi, err := os.Stat(filepath.Join(b.dir, name)); err != nil || fi.Mode().Perm() != mode {
			t.Error(name, fi.Mode(), err)
		}
	}
	if got := b.ok("stop"); got != `{"stopped":true}`+"\n" {
		t.Error(got)
	}
	if _, err := os.Stat(filepath.Join(b.dir, "intercom.sock")); err == nil {
		t.Error("socket left behind")
	}
}

func TestConcurrentDetach(t *testing.T) {
	for range 10 {
		b := newBus(t)
		var out [3]string
		var wg sync.WaitGroup
		for i := range out {
			wg.Go(func() { out[i] = b.ok("serve", "-d") })
		}
		wg.Wait()
		started, pids := 0, map[int]bool{}
		for _, s := range out {
			r := decodeAs[startResult](t, s)
			pids[r.PID] = true
			if r.Started {
				started++
			}
		}
		if started != 1 || len(pids) != 1 {
			t.Errorf("%d started, pids %v: %v", started, pids, out)
		}
		b.ok("stop")
	}
}

func TestStopThenImmediateRestart(t *testing.T) {
	b := newBus(t)
	for range 10 {
		if r := decodeAs[startResult](t, b.ok("serve", "-d")); !r.Started {
			t.Errorf("%+v", r)
		}
		b.ok("stop")
	}
}

func TestDetachFailure(t *testing.T) {
	b := newBus(t)
	os.Mkdir(filepath.Join(b.dir, "log.jsonl"), 0o700)
	b.fail(1, "log.jsonl", "serve", "-d")
	b.env = append(b.env, "INTERCOM_DIR="+filepath.Join(b.dir, strings.Repeat("long", 30)))
	b.fail(1, "set INTERCOM_DIR to a shorter path", "serve")
	b.fail(1, "set INTERCOM_DIR to a shorter path", "status")
	b.env = b.env[:len(b.env)-1]
}

func TestSlowStart(t *testing.T) {
	const delay = 7 * time.Second // longer than the 5 s of silence serve -d tolerates
	b := newBus(t, "INTERCOM_TEST_REPLAY_DELAY="+delay.String())
	writeBigLog(t, filepath.Join(b.dir, "log.jsonl"), 1000)
	start := time.Now()
	served := make(chan string, 1)
	go func() { served <- b.ok("serve", "-d") }()
	eventually(t, "status", func() bool { return b.run("status").code == 0 })
	if st := b.status(); st.Ready {
		t.Error("ready too early")
	}
	list := decodeAs[[]ParticipantListItem](t, b.ok("who"))
	if len(list) != 2 || time.Since(start) < delay {
		t.Error("who did not wait for the replay", list)
	}
	r := decodeAs[startResult](t, <-served)
	if !r.Started || time.Since(start) < delay {
		t.Errorf("%+v after %s", r, time.Since(start))
	}
	if st := b.status(); !st.Ready || st.Messages != 1000 {
		t.Errorf("%+v", st)
	}
}

func TestSendAndRead(t *testing.T) {
	b := startBus(t)
	list := decodeAs[[]ParticipantListItem](t, b.ok("who"))
	if len(list) != 2 || list[0].ID != "Ann" || !list[1].Online || list[1].Roles[0] != "dev" {
		t.Errorf("%+v", list)
	}
	if human := b.ok("who", "--format", "human"); !strings.HasPrefix(human, "ID ") || !strings.Contains(human, "Bob") || strings.Contains(human, "\x1b") {
		t.Error(human)
	}
	res := decodeAs[SendResponse](t, b.ok("send", "--id", "ann", "--to", "bob,BOB", "--to", "Bob", "--data", "hello"))
	if res.ID != 1 || len(res.To) != 1 || res.To[0] != "Bob" {
		t.Errorf("%+v", res)
	}
	if got := b.read("--id", "Bob", "--peek"); len(got) != 1 {
		t.Error(got)
	}
	got := b.read("--id", "bob")
	if len(got) != 1 || text(got[0]) != "hello" || got[0].From != "Ann" {
		t.Errorf("%+v", got)
	}
	if out := b.ok("read", "--id", "Bob"); out != "[]\n" {
		t.Error(out)
	}
	if out := b.ok("read", "--id", "Bob", "--format", "text"); out != "" {
		t.Errorf("text for nothing: %q", out)
	}

	// Identity from the environment.
	b.env = append(b.env, "INTERCOM_AGENT_ID=Bob")
	b.ok("send", "--to", "Ann", "--data", "from env")
	b.env = b.env[:len(b.env)-1]

	start := time.Now()
	if out := b.ok("read", "--id", "Bob", "--wait", "1"); out != "[]\n" || time.Since(start) < time.Second {
		t.Error("wait:", out)
	}
	done := make(chan []Message)
	go func() { done <- b.read("--id", "Bob", "--wait", "20s") }()
	time.Sleep(300 * time.Millisecond)
	b.ok("send", "--id", "Ann", "--to", "Bob", "--data", "wake up")
	if got := <-done; len(got) != 1 || text(got[0]) != "wake up" {
		t.Error(got)
	}
}

func TestContentRoundTrip(t *testing.T) {
	b := startBus(t)
	tricky := "\"quotes\" $HOME `tick` \\ <a>&amp; 😀 \u2028 \x1b[31m\r\nlast\n"
	b.ok("send", "--id", "Ann", "--to", "Bob", "--data", tricky)
	b.check(b.exec("", "send", "--id", "Ann", "--to", "Bob", "--data", "-"), 1, "give the content", nil)
	if r := b.exec("from stdin\n\n", "send", "--id", "Ann", "--to", "Bob", "--data", "-"); r.code != 0 {
		t.Error(r.err)
	}
	shaped := `{"z":1,"a":[1.50,12345678901234567890,null,true,{}],"s":"<\u0041>"}`
	b.ok("send", "--id", "Ann", "--to", "Bob", "--json", shaped)
	if r := b.exec(" [ 1 , 2 ]\n", "send", "--id", "Ann", "--to", "Bob", "--json", "-"); r.code != 0 {
		t.Error(r.err)
	}
	got := b.read("--id", "Bob")
	if len(got) != 4 {
		t.Fatal(got)
	}
	if text(got[0]) != tricky || text(got[1]) != "from stdin\n" {
		t.Errorf("%q %q", text(got[0]), text(got[1]))
	}
	if string(got[2].Data) != shaped || string(got[3].Data) != "[1,2]" {
		t.Errorf("%s %s", got[2].Data, got[3].Data)
	}
	// Forged header lines stay prefixed or indented end to end.
	if r := b.exec(hostile, "send", "--id", "Ann", "--to", "Bob", "--data", "-"); r.code != 0 { // NUL cannot be an argument
		t.Error(r.err)
	}
	out := b.ok("read", "--id", "Bob", "--format", "text")
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n")[1:] {
		if !strings.HasPrefix(line, "|") {
			t.Errorf("unprefixed %q", line)
		}
	}
	out = b.ok("history", "--id", "Bob", "--limit", "1", "--format", "human")
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n")[1:] {
		if !strings.HasPrefix(line, "    ") {
			t.Errorf("unindented %q", line)
		}
	}
}

func TestUnwrittenOutputIsNotAcknowledged(t *testing.T) {
	b := startBus(t)
	b.ok("send", "--id", "Ann", "--to", "Bob", "--data", "keep me")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	cmd := b.command("read", "--id", "Bob")
	cmd.Stdout = w
	cmd.Run()
	w.Close()
	if code := cmd.ProcessState.ExitCode(); code != 1 {
		t.Error("exit", code)
	}
	list := decodeAs[[]ParticipantListItem](t, b.ok("who"))
	if list[1].Unread != 1 {
		t.Error("message was marked read")
	}
}

func TestAsk(t *testing.T) {
	b := startBus(t)
	done := make(chan result)
	go func() { done <- b.run("ask", "--id", "Ann", "--to", "Bob", "--data", "why?", "--wait", "30s") }()
	q := b.read("--id", "Bob", "--wait", "20s")
	if len(q) != 1 || !q[0].ExpectsReply {
		t.Fatal(q)
	}
	b.ok("reply", "--id", "Bob", "--message", "1", "--data", "because")
	r := <-done
	if r.code != 0 || text(decodeAs[Message](t, r.out)) != "because" {
		t.Errorf("%+v", r)
	}
	if got := b.read("--id", "Ann"); len(got) != 0 {
		t.Error("the answer was not acknowledged", got)
	}

	// Offline recipient, no answer: exit 3, and the answer arrives later.
	b.fail(3, "no answer before the timeout (1s); the question stays open and the answer will arrive as a normal message",
		"ask", "--id", "Ann", "--to", "Bob", "--data", "still there?", "--wait", "1s")
	open := decodeAs[[]PendingMessage](t, b.ok("pending", "--id", "Bob"))
	if len(open) != 1 || open[0].WaitingOn[0] != "Bob" {
		t.Fatalf("%+v", open)
	}
	if got := decodeAs[[]PendingMessage](t, b.ok("pending", "--id", "Ann", "--sent")); len(got) != 1 {
		t.Error(got)
	}
	b.ok("reply", "--id", "Bob", "--message", strconv.FormatUint(open[0].ID, 10), "--data", "yes")
	if got := b.read("--id", "Ann"); len(got) != 1 || text(got[0]) != "yes" {
		t.Error(got)
	}
	if out := b.ok("pending", "--all"); out != "[]\n" {
		t.Error(out)
	}
}

func TestAskRacingRead(t *testing.T) {
	b := startBus(t)
	const rounds = 30
	readWon := 0
	for i := range rounds {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		var mu sync.Mutex
		var seen []Message
		// In half of the rounds a loop of reads is already waiting when ask
		// starts, so that read often takes the reply first.
		if i%2 == 0 {
			wg.Go(func() {
				for {
					got := b.read("--id", "Ann", "--wait", "1s")
					mu.Lock()
					seen = append(seen, got...)
					mu.Unlock()
					select {
					case <-stop:
						return
					default:
					}
				}
			})
			time.Sleep(200 * time.Millisecond)
		}
		done := make(chan result)
		go func() { done <- b.run("ask", "--id", "Ann", "--to", "Bob", "--data", "q", "--wait", "20s") }()
		q := b.read("--id", "Bob", "--wait", "20s")
		if len(q) != 1 {
			t.Fatal(q)
		}
		b.ok("reply", "--id", "Bob", "--message", strconv.FormatUint(q[0].ID, 10), "--data", "a"+strconv.Itoa(i))
		r := <-done
		close(stop)
		wg.Wait()
		if r.code != 0 || text(decodeAs[Message](t, r.out)) != "a"+strconv.Itoa(i) {
			t.Fatalf("round %d: %+v", i, r)
		}
		readWon += len(seen)
		b.read("--id", "Ann")
	}
	t.Logf("read also delivered the reply in %d of %d rounds", readWon, rounds)
	if readWon == 0 || readWon == rounds {
		t.Error("only one order was exercised")
	}
}

// socketClient keeps one connection alive, unlike the CLI.
func (b *bus) socketClient() (*http.Client, *int) {
	dials := new(int)
	return &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1, DialContext: func(context.Context, string, string) (net.Conn, error) {
		*dials++
		return net.Dial("unix", filepath.Join(b.dir, "intercom.sock"))
	}}}, dials
}

func TestBuffersAreNotRetained(t *testing.T) {
	b := startBus(t)
	hc, dials := b.socketClient()
	call := func(method, path string, body []byte) []byte {
		req, _ := http.NewRequest(method, "http://x"+path, bytes.NewReader(body))
		res, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		out, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 {
			t.Fatal(res.Status, string(out))
		}
		return out
	}
	var want []SendRequest
	for i := range 320 {
		size := 10 + i*7%900
		if i%40 == 0 {
			size = maxData - 100 - i
		}
		data := strings.Repeat(string(rune('a'+i%26)), size) + strconv.Itoa(i)
		req := SendRequest{From: fmt.Sprintf("U%03d", i), FromKind: kindUser, To: []string{"Bob"},
			Action: fmt.Sprintf("act.%03d", i), Data: json.RawMessage(`"` + data + `"`)}
		if i%3 == 0 {
			req.To, req.ToRole = nil, "dev"
		}
		body, err := marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		call("POST", "/v1/messages", body)
		want = append(want, req)
		// Query and path values are request buffers too.
		call("GET", fmt.Sprintf("/v1/inbox?id=Bob&peek=true&limit=1&from=U%03d", i), nil)
	}
	got := decodeAs[[]HistoryMessage](t, string(call("GET", "/v1/messages?limit=1000", nil)))
	if len(got) != len(want) || *dials != 1 {
		t.Fatal(len(got), "messages over connections:", *dials)
	}
	for i, m := range got {
		w := want[i]
		if m.From != w.From || m.Action != w.Action || !bytes.Equal(m.Data, w.Data) || m.Role != w.ToRole || m.To[0] != "Bob" {
			t.Fatalf("message %d changed: %s %s %d bytes", i, m.From, m.Action, len(m.Data))
		}
	}
	list := decodeAs[[]ParticipantListItem](t, string(call("GET", "/v1/participants", nil)))
	if len(list) != 322 || list[0].ID != "Ann" || list[2].ID != "U000" || list[321].ID != "U319" {
		t.Error("participants changed", len(list))
	}
}

func TestRolesBroadcastAndUsers(t *testing.T) {
	b := startBus(t)
	b.ok("register", "--agent", "Cat", "--roles", "dev,qa")
	to := func(args ...string) string {
		return strings.Join(decodeAs[SendResponse](t, b.ok(append([]string{"send", "--id", "Ann", "--data", "x"}, args...)...)).To, ",")
	}
	if got := to("--to-role", "DEV"); got != "Bob,Cat" {
		t.Error(got)
	}
	if got := decodeAs[SendResponse](t, b.ok("broadcast", "--id", "Bob", "--data", "x")); strings.Join(got.To, ",") != "Ann,Cat" {
		t.Error(got.To)
	}
	res := decodeAs[SendResponse](t, b.ok("send", "--id", "Ann", "--to-user", "--data", "anyone?", "--expect-reply"))
	if len(res.To) != 0 || res.Warning == "" {
		t.Errorf("%+v", res)
	}
	b.fail(1, `no recipient matches role "Dan"; run 'intercomctl who' to see the roles`, "send", "--id", "Ann", "--to-user", "Dan", "--data", "x")
	// The first command of a user registers them; they then see the question.
	if got := decodeAs[[]PendingMessage](t, b.ok("pending", "--user", "Dan")); len(got) != 1 || got[0].ID != res.ID {
		t.Error(got)
	}
	if got := to("--to-user"); got != "Dan" {
		t.Error(got)
	}
	if got := to("--to-user", "dan"); got != "Dan" {
		t.Error(got)
	}
	b.ok("reply", "--user", "Dan", "--message", strconv.FormatUint(res.ID, 10), "--data", "me")
	if got := b.ok("pending", "--user", "Dan"); got != "[]\n" {
		t.Error(got)
	}
	b.ok("register", "--monitor", "dash")
	if got := to("--to-monitor"); got != "dash" {
		t.Error(got)
	}
	if got := decodeAs[SendResponse](t, b.ok("send-to-monitor", "--id", "Ann", "--data", "x")); got.To[0] != "dash" {
		t.Error(got)
	}
	b.ok("send-to-monitor", "--id", "Ann", "--to", "DASH", "--data", "x")
	out := b.ok("read", "--user", "dan", "--format", "text")
	if !strings.HasPrefix(out, "[Intercom message ") {
		t.Error(out)
	}
	if got := b.ok("unregister", "--id", "cat"); got != `{"unregistered":"Cat"}`+"\n" {
		t.Error(got)
	}
	if got := to("--to-role", "dev"); got != "Bob" {
		t.Error(got)
	}
	b.ok("register", "--agent", "Cat")
	if got := b.read("--id", "Cat"); len(got) != 2 {
		t.Error("messages were lost by unregistering", got)
	}
}

func TestRestartKeepsState(t *testing.T) {
	b := startBus(t)
	b.ok("send", "--id", "Ann", "--to", "Bob", "--data", "one")
	b.ok("send", "--id", "Ann", "--to", "Bob", "--data", "two")
	b.read("--id", "Bob", "--limit", "1")
	b.ok("stop")
	b.ok("serve", "-d")
	if got := b.read("--id", "Bob"); len(got) != 1 || text(got[0]) != "two" {
		t.Error(got)
	}
	if res := decodeAs[SendResponse](t, b.ok("send", "--id", "Bob", "--to", "Ann", "--data", "x")); res.ID != 3 {
		t.Error(res.ID)
	}
}

func TestKilledDaemonRecovers(t *testing.T) {
	b := startBus(t)
	b.ok("send", "--id", "Ann", "--to", "Bob", "--data", "survives")
	pid := b.status().PID
	syscall.Kill(pid, syscall.SIGKILL)
	eventually(t, "death", func() bool { return b.run("status").code == 1 })
	if _, err := os.Stat(filepath.Join(b.dir, "intercom.sock")); err != nil {
		t.Fatal("expected a stale socket")
	}
	f, _ := os.OpenFile(filepath.Join(b.dir, "log.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"t":"msg","m":{"id":2,`)
	f.Close()
	b.ok("serve", "-d")
	b.ok("send", "--id", "Ann", "--to", "Bob", "--data", "after")
	b.ok("stop")
	b.ok("serve", "-d")
	if got := b.read("--id", "Bob"); len(got) != 2 || text(got[0]) != "survives" || text(got[1]) != "after" {
		t.Error(got)
	}
}

func TestParallelClients(t *testing.T) {
	b := startBus(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	sent, got := map[uint64]bool{}, map[uint64]int{}
	collect := func(msgs []Message) {
		mu.Lock()
		defer mu.Unlock()
		for _, m := range msgs {
			got[m.ID]++
		}
	}
	for range 20 {
		wg.Go(func() {
			for range 5 {
				id := decodeAs[SendResponse](t, b.ok("send", "--id", "Ann", "--to", "Bob", "--data", "x")).ID
				mu.Lock()
				if sent[id] {
					t.Error("duplicate ID", id)
				}
				sent[id] = true
				mu.Unlock()
				collect(b.read("--id", "Bob"))
			}
		})
	}
	wg.Wait()
	collect(b.read("--id", "Bob"))
	for id := range sent {
		if got[id] != 1 {
			t.Errorf("message %d delivered %d times", id, got[id])
		}
	}
}

func TestHugeBacklogIsAcknowledged(t *testing.T) {
	b := newBus(t)
	writeBigLog(t, filepath.Join(b.dir, "log.jsonl"), 50_000) // 25,000 unread
	b.ok("serve", "-d")
	if got := b.read("--id", "B"); len(got) != 25_000 {
		t.Fatal(len(got))
	}
	if list := decodeAs[[]ParticipantListItem](t, b.ok("who")); list[1].Unread != 0 {
		t.Error("still unread:", list[1].Unread)
	}
}

func TestInterruptedAsk(t *testing.T) {
	b := startBus(t)
	cmd := b.command("ask", "--id", "Ann", "--to", "Bob", "--data", "q")
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	b.read("--id", "Bob", "--wait", "20s")
	cmd.Process.Signal(os.Interrupt)
	cmd.Wait()
	if cmd.ProcessState.ExitCode() != 130 || !strings.Contains(errOut.String(), "already sent as message 1") {
		t.Error(cmd.ProcessState, errOut.String())
	}
}

// tail collects the output of a long-running command.
type tail struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.b.Write(p)
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.b.String()
}

func TestWatchStreamsAndReconnects(t *testing.T) {
	b := startBus(t)
	b.ok("send", "--id", "Ann", "--to", "Bob", "--data", "backlog")
	var out, errOut tail
	cmd := b.command("watch", "--format", "json", "--user", "Dan")
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	has := func(s string) func() bool { return func() bool { return strings.Contains(out.String(), s) } }
	eventually(t, "backlog", has(`"data":"backlog"`))
	b.ok("send", "--id", "Ann", "--to", "Bob", "--data", "live")
	eventually(t, "live", has(`"data":"live"`))
	b.ok("register", "--agent", "Cat")
	eventually(t, "participant", has(`{"event":"participant","data":{"change":"registered"`))
	b.read("--id", "Bob")
	eventually(t, "ack", has(`{"event":"ack","data":{"id":"Bob","ids":[1,2]}}`))

	start := time.Now()
	b.ok("stop") // an open stream must not delay shutdown
	if time.Since(start) > 2*time.Second {
		t.Error("slow stop", time.Since(start))
	}
	b.ok("serve", "-d")
	b.ok("send", "--id", "Ann", "--to", "Bob", "--data", "after restart")
	eventually(t, "reconnect", has(`"data":"after restart"`))
	for _, s := range []string{`"data":"backlog"`, `"data":"live"`, `"data":"after restart"`} {
		if strings.Count(out.String(), s) != 1 {
			t.Error("not exactly once:", s, out.String())
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		decodeAs[map[string]any](t, line)
	}
	cmd.Process.Signal(os.Interrupt)
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 130 {
		t.Error("exit", code, errOut.String())
	}
	b.status()
}

func TestInterruptedWait(t *testing.T) {
	b := startBus(t)
	cmd := b.command("read", "--id", "Bob", "--wait", "1m")
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.Start()
	time.Sleep(500 * time.Millisecond)
	cmd.Process.Signal(os.Interrupt)
	cmd.Wait()
	if cmd.ProcessState.ExitCode() != 130 || out.Len() != 0 {
		t.Error(cmd.ProcessState, out.String(), errOut.String())
	}
	b.status()
}

func TestStopWakesLongPolls(t *testing.T) {
	b := startBus(t)
	done := make(chan result)
	go func() { done <- b.run("read", "--id", "Bob", "--wait", "1m") }()
	time.Sleep(500 * time.Millisecond)
	start := time.Now()
	b.ok("stop")
	<-done
	if time.Since(start) > 2*time.Second {
		t.Error("slow", time.Since(start))
	}
}

func TestStreamBacklogThenLive(t *testing.T) {
	b := startBus(t)
	for _, s := range []string{"1", "2"} {
		b.ok("send", "--id", "Ann", "--to", "Bob", "--data", s)
	}
	hc, _ := b.socketClient()
	req, _ := http.NewRequest("GET", "http://x/v1/stream?since=0", nil)
	req.Header.Set("Last-Event-ID", "1")
	res, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	lines := make(chan string)
	go func() {
		for s := bufio.NewScanner(res.Body); s.Scan(); {
			if id, ok := strings.CutPrefix(s.Text(), "id: "); ok {
				lines <- id
			}
		}
		close(lines)
	}()
	next := func() string {
		select {
		case s := <-lines:
			return s
		case <-time.After(10 * time.Second):
			return "timeout"
		}
	}
	if got := next(); got != "2" {
		t.Fatal("backlog", got)
	}
	b.ok("send", "--id", "Ann", "--to", "Bob", "--data", "3")
	if got := next(); got != "3" {
		t.Fatal("live", got)
	}
}

func TestConsole(t *testing.T) {
	b := startBus(t)
	input := strings.Join([]string{
		"@Ann hi ann", "?@Ann,Bob both?", "@all everybody", "?@role:dev devs", "/reply 1 again",
		"@Zed nobody", "nonsense", "/who", "/pending", "/help", "/quit", "@Ann never sent",
	}, "\n") + "\n"
	r := b.exec(input, "console", "--user", "Dan")
	if r.code != 0 || r.err != "" {
		t.Fatalf("%+v", r)
	}
	for _, want := range []string{"sent #1", "sent #5", `error: nobody is registered as "Zed"`, "error: unknown input", "no open questions", "UNREAD", "@role:NAME"} {
		if !strings.Contains(r.out, want) {
			t.Errorf("missing %q in:\n%s", want, r.out)
		}
	}
	got := decodeAs[[]HistoryMessage](t, b.ok("history", "--all"))
	if len(got) != 5 || !got[1].ExpectsReply || got[2].Scope != scopeBroadcast || got[3].Role != "dev" || got[4].ReplyTo != 1 {
		t.Errorf("%+v", got)
	}
	// End of input quits too.
	if r := b.exec("", "console", "--monitor", "dash"); r.code != 0 || !strings.Contains(r.out, "hi ann") {
		t.Errorf("%+v", r)
	}
}

func TestErrors(t *testing.T) {
	b := startBus(t)
	b.ok("register", "--user", "Daniel")
	b.ok("send", "--id", "Ann", "--to", "Ann,Bob", "--data", "x")
	b.ok("register", "--agent", "Cat")
	send := func(args ...string) []string { return append([]string{"send", "--id", "Ann"}, args...) }
	big := strings.Repeat("a", maxData+1)
	for _, c := range []struct {
		phrase string
		args   []string
	}{
		{`nobody is registered as "Zed"; registered IDs: Ann, Bob, Cat, Daniel`, send("--to", "Zed", "--data", "x")},
		{"register first: intercomctl register --agent Zed", []string{"send", "--id", "Zed", "--to", "Ann", "--data", "x"}},
		{"register first: intercomctl register --agent Zed", []string{"read", "--id", "Zed"}},
		{"say who you are: add --id YOUR_ID (or set INTERCOM_ID)", []string{"read"}},
		{"use only one of --id", []string{"read", "--id", "Ann", "--user", "Daniel"}},
		{`no recipient matches role "x"; run 'intercomctl who' to see the roles`, send("--to-role", "x", "--data", "x")},
		{`no recipient matches role "Bob"`, send("--to-monitor", "Bob", "--data", "x")},
		{"message 1 was not sent to Cat; you can reply only to messages that you received or sent", []string{"reply", "--id", "Cat", "--message", "1", "--data", "x"}},
		{"message 99 does not exist", []string{"reply", "--id", "Cat", "--message", "99", "--data", "x"}},
		{`"Daniel" is registered as a user, not an agent`, []string{"read", "--id", "Daniel"}},
		{`"Daniel" is registered as a user, not an agent`, []string{"register", "--agent", "Daniel"}},
		{`"Daniel" is registered as a user, not an agent`, []string{"send", "--id", "Daniel", "--to", "Ann", "--data", "x"}},
		{`invalid ID "Data Based": use letters, digits, dot, dash or underscore, without spaces (for example "DataBased")`, []string{"register", "--agent", "Data Based"}},
		{"give the content with --data or --json", send("--to", "Bob")},
		{"give the content with --data or --json", send("--to", "Bob", "--data", "")},
		{"use either --data or --json, not both", send("--to", "Bob", "--data", "x", "--json", "1")},
		{"--json is not valid JSON: ", send("--to", "Bob", "--json", "{")},
		{"say who it is for: --to, --to-role, --to-user or --to-monitor", send("--data", "x")},
		{"use only one of --to, --to-role, --to-user, --to-monitor", send("--to", "Bob", "--to-user", "--data", "x")},
		{"you cannot send a message only to yourself", send("--to", "ann", "--data", "x")},
		{"valid flags of who: --format, --help", []string{"who", "--nope"}},
		{"unknown command", []string{"nope"}},
		{"invalid --format", []string{"who", "--format", "text"}},
		{"invalid duration", []string{"read", "--id", "Ann", "--wait", "soon"}},
	} {
		b.fail(1, c.phrase, c.args...)
	}
	for _, args := range [][]string{send("--to", "Bob", "--data", "-"), send("--to", "Bob", "--json", "-")} {
		in := big
		if args[len(args)-2] == "--json" {
			in = `"` + big + `"`
		}
		b.check(b.exec(in, args...), 1, "the content is larger than 1 MiB; write it to a file and send the path", args)
	}
	// Within 1 MiB, but escaping pushes the request over the body limit.
	args := send("--to", "Bob", "--data", "-")
	b.check(b.exec(strings.Repeat("\x01", maxData/2), args...), 1, "write it to a file and send the path", args)

	// The server says the same to other clients. It refuses an oversized body
	// from its declared length, so none is sent here.
	for request, status := range map[string]int{
		fmt.Sprintf("Content-Length: %d\r\n\r\n", maxBody+1): 413,
		"Content-Length: 1\r\n\r\n{":                         400,
	} {
		conn, err := net.Dial("unix", filepath.Join(b.dir, "intercom.sock"))
		if err != nil {
			t.Fatal(err)
		}
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		io.WriteString(conn, "POST /v1/messages HTTP/1.1\r\nHost: x\r\n"+request)
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		var e errorBody
		if json.NewDecoder(res.Body).Decode(&e); res.StatusCode != status || e.Error == "" {
			t.Error(res.Status, e)
		}
		conn.Close()
	}
}

func TestTCP(t *testing.T) {
	b := newBus(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	b.ok("serve", "-d", "--tcp", addr)
	if st := b.status(); st.TCP != addr {
		t.Error(st.TCP)
	}
	token, err := os.ReadFile(filepath.Join(b.dir, "token"))
	if fi, _ := os.Stat(filepath.Join(b.dir, "token")); err != nil || len(strings.TrimSpace(string(token))) != 64 || fi.Mode().Perm() != 0o600 {
		t.Fatal("token", err)
	}
	tok := strings.TrimSpace(string(token))
	base := b.env
	b.env = append(base, "INTERCOM_URL=http://"+addr, "INTERCOM_TOKEN="+tok)
	b.ok("register", "--agent", "Ann")
	b.ok("who")
	b.env = append(base, "INTERCOM_URL=http://"+addr, "INTERCOM_TOKEN=wrong")
	b.fail(1, "missing or wrong token", "who")
	b.env = append(base, "INTERCOM_URL=http://"+addr)
	b.fail(1, "missing or wrong token", "status")
	b.env = base

	for query, want := range map[string]int{"": 401, "?token=bad": 401, "?token=" + tok: 200} {
		res, err := http.Get("http://" + addr + "/v1/participants" + query)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Error(query, res.Status)
		}
	}
	// A stream over TCP does not hold up the shutdown either.
	res, err := http.Get("http://" + addr + "/v1/stream?token=" + tok)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b.env = append(base, "INTERCOM_URL=http://"+addr, "INTERCOM_TOKEN="+tok)
	b.ok("stop")
	b.env = base
	if _, err := io.ReadAll(res.Body); err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Error(err)
	}
}

func TestAgentInstructions(t *testing.T) {
	b := newBus(t) // no daemon
	want, err := os.ReadFile("SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	if got := b.ok("agent-instructions"); got != string(want) {
		t.Error("output differs from SKILL.md")
	}
	if entries, _ := os.ReadDir(b.dir); len(entries) != 0 {
		t.Error("files were created:", entries)
	}
}

func TestWrongCallsPrintHelp(t *testing.T) {
	b := newBus(t) // no daemon: none of these may get that far
	help := func(r result, name string) {
		t.Helper()
		line, rest, _ := strings.Cut(r.err, "\n")
		if r.code != 1 || r.out != "" || !strings.HasPrefix(line, `{"error":`) ||
			!strings.HasPrefix(rest, "\nUsage: intercomctl "+name) || !strings.Contains(rest, "\nFlags:\n") || !strings.Contains(rest, "\nExamples:\n") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", name, r.code, r.out, r.err)
		}
	}
	for _, name := range []string{"send", "ask", "reply", "broadcast", "send-to-monitor", "register", "unregister", "read", "pending", "history", "console"} {
		help(b.run(name), name)
	}
	for _, c := range commands() {
		help(b.run(c.name, "--nope"), c.name)
	}
	for _, args := range [][]string{
		{"send", "--id", "Ann"},
		{"send", "--id", "Ann", "--data", "x"},
		{"send", "--id", "Ann", "--to", "Bob", "--data", "x", "--action", "No Good"},
		{"register", "--agent", "Ann", "--roles", "a b"},
		{"reply", "--id", "Ann", "--data", "x"},
		{"read", "--id", "Ann", "--wait", "soon"},
		{"who", "--format", "xml"},
		{"watch", "--last", "many"},
		{"serve", "--tcp="},
	} {
		help(b.run(args...), args[0])
	}
	if r := b.run("nope"); r.code != 1 || !strings.Contains(r.err, "\nCommands:\n") {
		t.Error(r.err)
	}

	// A well-formed command that fails gets the error line alone.
	for _, args := range [][]string{{"send", "--id", "Ann", "--to", "Bob", "--data", "x"}, {"who"}, {"read", "--id", "Ann"}} {
		if r := b.run(args...); r.code != 1 || strings.Count(r.err, "\n") != 1 {
			t.Errorf("%v: %q", args, r.err)
		}
	}
	if r := b.exec(strings.Repeat("a", maxData+1), "send", "--id", "Ann", "--to", "Bob", "--data", "-"); strings.Count(r.err, "\n") != 1 {
		t.Errorf("help for oversized content: %.200q", r.err)
	}
}

func TestEveryCommandHasHelp(t *testing.T) {
	b := newBus(t)
	for _, c := range commands() {
		out := b.ok(c.name, "--help")
		if !strings.HasPrefix(out, "Usage: intercomctl "+c.name) || b.ok(c.name, "-h") != out || b.ok("help", c.name) != out || len(commandDocs[c.name].examples) == 0 {
			t.Errorf("%s:\n%s", c.name, out)
		}
		// Every example must use flags that exist. The parser stops at
		// --help after checking what comes before it.
		for _, example := range commandDocs[c.name].examples {
			line := example[strings.Index(example, "intercomctl "):]
			line, redirect, _ := strings.Cut(line, " > ")
			cmd := exec.Command("sh", "-c", strings.Replace(line, "intercomctl", binary, 1)+" --help")
			cmd.Env = b.env
			if got, err := cmd.CombinedOutput(); err != nil || !strings.HasPrefix(string(got), "Usage: intercomctl "+c.name) {
				t.Errorf("example %q %q: %v: %s", example, redirect, err, got)
			}
		}
	}
}

func TestHelp(t *testing.T) {
	b := newBus(t)
	if out := b.ok(); !strings.Contains(out, "send-to-monitor") || b.ok("help") != out || b.ok("-h") != out {
		t.Error(out)
	}
	if out := b.ok("send", "--help"); !strings.Contains(out, "e.g. --to-role code-reviewer") {
		t.Error(out)
	}
	if out := b.ok("help", "api"); !strings.Contains(out, "/v1/stream") {
		t.Error(out)
	}
	if out := b.ok("version"); out != "dev\n" {
		t.Error(out)
	}
}
