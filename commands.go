package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	waitSlice    = 25 * time.Second
	defaultAsk   = 90 * time.Second
	stopTimeout  = 5 * time.Second
	backoffStart = 500 * time.Millisecond
	backoffMax   = 5 * time.Second
	ackTimeout   = 30 * time.Second
	ackBatch     = 10_000
)

// invocation is one run of a command.
type invocation struct {
	args    parsed
	ctx     context.Context // cancelled by Ctrl-C once interruptible was called
	started bool            // the arguments were accepted and the work began
}

// interruptible turns Ctrl-C into a cancelled context. It is not done earlier so
// that Ctrl-C still works while stdin is being read.
func (in *invocation) interruptible() {
	ctx, cancel := context.WithCancel(context.Background())
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigs
		cancel()
		// Whatever does not react to the context, such as a full stdout pipe,
		// must not keep the process alive.
		time.Sleep(2 * time.Second)
		os.Exit(130)
	}()
	in.ctx = ctx
}

func (in *invocation) client() (*client, error) {
	in.started = true
	in.interruptible()
	return newClient()
}

func emit(b []byte) error {
	if _, err := os.Stdout.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("cannot write the output: %v; check where stdout goes and run the command again", err)
	}
	return nil
}

func printJSON(v any) error {
	b, err := marshal(v)
	if err != nil {
		return err
	}
	return emit(b)
}

func colors() painter {
	_, off := os.LookupEnv("NO_COLOR")
	return painter(!off && colorTerminal(os.Stdout))
}

func (in *invocation) format(def string, other string) (string, error) {
	switch f := in.args.get("format"); {
	case !in.args.has("format"):
		return def, nil
	case f == def || f == other:
		return f, nil
	default:
		return "", fmt.Errorf("invalid --format %q: use %s or %s", f, def, other)
	}
}

type identity struct{ id, kind, flag string }

func (i identity) supervisor() bool { return isSupervisor(i.kind) }

var identityFlags = []struct{ name, kind, flag string }{
	{"id", kindAgent, "--id"},
	{"user", kindUser, "--user"},
	{"from-user", kindUser, "--user"},
	{"monitor", kindMonitor, "--monitor"},
}

var identityEnv = []struct{ name, kind, flag string }{
	{"INTERCOM_ID", kindAgent, "--id"},
	{"INTERCOM_AGENT_ID", kindAgent, "--id"},
	{"INTERCOM_USER", kindUser, "--user"},
	{"INTERCOM_MONITOR", kindMonitor, "--monitor"},
}

var errNoIdentity = errors.New("say who you are: add --id YOUR_ID (or set INTERCOM_ID)")

// findIdentity returns the zero identity when none is given. Environment
// variables of kinds the command does not accept are ignored.
func (in *invocation) findIdentity(accept func(kind string) bool) (identity, error) {
	var found []identity
	for _, f := range identityFlags {
		if in.args.has(f.name) {
			found = append(found, identity{in.args.get(f.name), f.kind, f.flag})
		}
	}
	if len(found) > 1 {
		return identity{}, errors.New("use only one of --id, --user (or --from-user) and --monitor")
	}
	if len(found) == 0 {
		for _, e := range identityEnv {
			if v := os.Getenv(e.name); v != "" && accept(e.kind) {
				found = append(found, identity{v, e.kind, e.flag})
				break
			}
		}
	}
	if len(found) == 0 {
		return identity{}, nil
	}
	return found[0], validateID(found[0].id)
}

func anyKind(string) bool { return true }

func (in *invocation) identity() (identity, error) {
	who, err := in.findIdentity(anyKind)
	if err == nil && who.kind == "" {
		err = errNoIdentity
	}
	return who, err
}

// announce registers users and monitors the first time they show up.
func announce(ctx context.Context, cl *client, who identity) (identity, error) {
	if !who.supervisor() {
		return who, nil
	}
	var p ParticipantView
	if _, err := cl.call(ctx, http.MethodPost, "/v1/participants", nil, RegisterRequest{ID: who.id, Kind: who.kind}, &p); err != nil {
		return who, err
	}
	who.id = p.ID
	return who, nil
}

// content reads --data or --json.
func (in *invocation) content() (json.RawMessage, error) {
	switch {
	case in.args.has("data") && in.args.has("json"):
		return nil, errors.New("use either --data or --json, not both")
	case !in.args.has("data") && !in.args.has("json"):
		return nil, errors.New("give the content with --data or --json")
	}
	isJSON := in.args.has("json")
	text := in.args.get("data")
	if isJSON {
		text = in.args.get("json")
	}
	if text == "-" {
		// JSON may carry whitespace that does not count towards the limit.
		limit := maxData + 1
		if isJSON {
			limit = 8 * maxData
		}
		b, err := io.ReadAll(io.LimitReader(os.Stdin, int64(limit)+1))
		if err != nil {
			return nil, fmt.Errorf("cannot read stdin: %v; pipe the content in or pass it as the flag value", err)
		}
		if len(b) > limit {
			return nil, errors.New(msgTooLarge)
		}
		text = string(b)
		if !isJSON {
			text = trimNewline(text)
		}
	}
	// Encoding would silently replace invalid bytes, so refuse them first.
	if !utf8.ValidString(text) {
		return nil, errors.New("the content is not valid UTF-8 text; encode binary data (for example with base64) or write it to a file and send the path")
	}
	if !isJSON {
		b, err := marshal(text)
		if err != nil {
			return nil, err
		}
		return checkData(b)
	}
	if strings.TrimSpace(text) == "" {
		return nil, errors.New(msgNoContent)
	}
	return checkData([]byte(text))
}

// outgoing collects what every sending command shares.
func (in *invocation) outgoing() (SendRequest, identity, error) {
	who, err := in.identity()
	if err != nil {
		return SendRequest{}, who, err
	}
	data, err := in.content()
	if err != nil {
		return SendRequest{}, who, err
	}
	if err := checkAction(in.args.get("action")); err != nil {
		return SendRequest{}, who, err
	}
	return SendRequest{
		From: who.id, FromKind: who.kind, Data: data,
		Action: in.args.get("action"), ExpectsReply: in.args.has("expect-reply"),
	}, who, nil
}

type target struct {
	role, named, namedKind string
}

// addressing fills the target of req from the flags. A named user or monitor is
// returned for resolve, which needs the daemon.
func (in *invocation) addressing(req *SendRequest) (target, error) {
	var t target
	given := 0
	for _, name := range []string{"to", "to-role", "to-user", "to-monitor"} {
		if in.args.has(name) {
			given++
		}
	}
	if given == 0 {
		return t, errors.New("say who it is for: --to, --to-role, --to-user or --to-monitor")
	}
	if given > 1 {
		return t, errors.New("use only one of --to, --to-role, --to-user, --to-monitor")
	}
	switch {
	case in.args.has("to"):
		for _, list := range in.args.values["to"] {
			for _, id := range strings.Split(list, ",") {
				if id = strings.TrimSpace(id); id == "" {
					continue
				}
				if err := validateID(id); err != nil {
					return t, err
				}
				req.To = append(req.To, id)
			}
		}
		if len(req.To) == 0 {
			return t, errors.New("say who it is for: --to, --to-role, --to-user or --to-monitor")
		}
	case in.args.has("to-role"):
		req.ToRole = in.args.get("to-role")
		if req.ToRole == "" {
			return t, errors.New("say who it is for: --to-role needs a role name")
		}
	case in.args.has("to-user"):
		t.named, t.namedKind = in.args.get("to-user"), kindUser
		req.ToUsers = t.named == ""
	default:
		t.named, t.namedKind = in.args.get("to-monitor"), kindMonitor
		req.ToMonitors = t.named == ""
	}
	if t.named != "" {
		return t, validateID(t.named)
	}
	return t, nil
}

func resolve(ctx context.Context, cl *client, t target, req *SendRequest) error {
	if t.named == "" {
		return nil
	}
	var list []ParticipantListItem
	if _, err := cl.call(ctx, http.MethodGet, "/v1/participants", nil, nil, &list); err != nil {
		return err
	}
	for _, p := range list {
		if p.Kind == t.namedKind && strings.EqualFold(p.ID, t.named) {
			req.To = []string{p.ID}
			return nil
		}
	}
	return fmt.Errorf("no recipient matches role %q; run 'intercomctl who' to see the roles (no %s is registered with that name)", t.named, t.namedKind)
}

func post(ctx context.Context, cl *client, req SendRequest) (SendResponse, []byte, error) {
	var res SendResponse
	raw, err := cl.call(ctx, http.MethodPost, "/v1/messages", nil, req, &res)
	return res, raw, err
}

func (in *invocation) deliver(req SendRequest, t target) error {
	cl, err := in.client()
	if err != nil {
		return err
	}
	if err := resolve(in.ctx, cl, t, &req); err != nil {
		return err
	}
	_, raw, err := post(in.ctx, cl, req)
	if err != nil {
		return err
	}
	return emit(raw)
}

func cmdSend(in *invocation) error {
	req, _, err := in.outgoing()
	if err != nil {
		return err
	}
	t, err := in.addressing(&req)
	if err != nil {
		return err
	}
	return in.deliver(req, t)
}

func cmdSendToMonitor(in *invocation) error {
	req, _, err := in.outgoing()
	if err != nil {
		return err
	}
	t := target{named: in.args.get("to"), namedKind: kindMonitor}
	if in.args.has("to") {
		if err := validateID(t.named); err != nil {
			return err
		}
	} else {
		req.ToMonitors = true
	}
	return in.deliver(req, t)
}

func cmdBroadcast(in *invocation) error {
	req, _, err := in.outgoing()
	if err != nil {
		return err
	}
	req.Broadcast = true
	return in.deliver(req, target{})
}

func (in *invocation) number(name string, lowest uint64) (uint64, error) {
	n, err := strconv.ParseUint(in.args.get(name), 10, 64)
	if err != nil || n < lowest {
		return 0, fmt.Errorf("invalid --%s %q: use a whole number of at least %d", name, in.args.get(name), lowest)
	}
	return n, nil
}

func cmdReply(in *invocation) error {
	req, _, err := in.outgoing()
	if err != nil {
		return err
	}
	if !in.args.has("message") {
		return errors.New("say which message you answer: add --message N")
	}
	if req.ReplyTo, err = in.number("message", 1); err != nil {
		return err
	}
	return in.deliver(req, target{})
}

func (in *invocation) wait(def time.Duration) (time.Duration, error) {
	if !in.args.has("wait") {
		return def, nil
	}
	return parseDuration(in.args.get("wait"))
}

// poll asks the inbox in slices until something arrives or the wait is used up.
// It returns the messages and the daemon's JSON for them.
func poll(ctx context.Context, cl *client, query url.Values, wait time.Duration) ([]Message, []byte, error) {
	deadline := time.Now().Add(wait)
	for {
		remaining := max(time.Until(deadline), 0)
		query.Set("wait", min(remaining, waitSlice).String())
		var msgs []Message
		raw, err := cl.call(ctx, http.MethodGet, "/v1/inbox", query, nil, &msgs)
		if err != nil || len(msgs) > 0 || remaining == 0 {
			return msgs, raw, err
		}
	}
}

// ack runs even if Ctrl-C arrived meanwhile: the messages are already printed.
func ack(ctx context.Context, cl *client, id string, msgs []Message) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ackTimeout)
	defer cancel()
	// Batches keep a huge backlog within the request size limit.
	for batch := range slices.Chunk(msgs, ackBatch) {
		req := AckRequest{ID: id}
		for _, m := range batch {
			req.IDs = append(req.IDs, m.ID)
		}
		if _, err := cl.do(ctx, http.MethodPost, "/v1/ack", nil, req); err != nil {
			return err
		}
	}
	return nil
}

// askInterrupted tells an interrupted asker not to send the question again.
type askInterrupted struct{ id uint64 }

func (e askInterrupted) Error() string {
	return fmt.Sprintf("interrupted while waiting; your question was already sent as message %d, so do not send it again: its answer will arrive through read", e.id)
}

func (askInterrupted) Unwrap() error { return context.Canceled }

type noAnswer struct{ wait time.Duration }

func (e noAnswer) Error() string {
	return fmt.Sprintf("no answer before the timeout (%s); the question stays open and the answer will arrive as a normal message", formatDuration(e.wait))
}

func cmdAsk(in *invocation) error {
	req, who, err := in.outgoing()
	if err != nil {
		return err
	}
	req.ExpectsReply = true
	t, err := in.addressing(&req)
	if err != nil {
		return err
	}
	wait, err := in.wait(defaultAsk)
	if err != nil {
		return err
	}
	cl, err := in.client()
	if err != nil {
		return err
	}
	if err := resolve(in.ctx, cl, t, &req); err != nil {
		return err
	}
	sent, _, err := post(in.ctx, cl, req)
	if err != nil {
		return err
	}
	query := url.Values{"id": {who.id}, "kind": {who.kind}, "reply_to": {strconv.FormatUint(sent.ID, 10)}, "limit": {"1"}}
	msgs, raw, err := poll(in.ctx, cl, query, wait)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return askInterrupted{sent.ID}
		}
		return fmt.Errorf("%w; your question was already sent as message %d, so do not send it again: its answer will arrive through read", err, sent.ID)
	}
	if len(msgs) == 0 {
		return noAnswer{wait}
	}
	var replies []json.RawMessage
	if err := json.Unmarshal(raw, &replies); err != nil {
		return fmt.Errorf("unreadable reply: %v; fetch it with 'intercomctl history'", err)
	}
	if err := emit(replies[0]); err != nil {
		return err
	}
	// The answer is printed; a failed ack only means that read shows it again.
	_ = ack(in.ctx, cl, who.id, msgs[:1])
	return nil
}

func cmdRead(in *invocation) error {
	who, err := in.identity()
	if err != nil {
		return err
	}
	format, err := in.format("json", "text")
	if err != nil {
		return err
	}
	wait, err := in.wait(0)
	if err != nil {
		return err
	}
	query := url.Values{"id": {who.id}, "kind": {who.kind}}
	if in.args.has("from") {
		if err := validateID(in.args.get("from")); err != nil {
			return err
		}
		query.Set("from", in.args.get("from"))
	}
	if in.args.has("limit") {
		n, err := in.number("limit", 1)
		if err != nil {
			return err
		}
		query.Set("limit", strconv.FormatUint(n, 10))
	}
	peek := in.args.has("peek")
	if peek {
		query.Set("peek", "true")
	}
	cl, err := in.client()
	if err != nil {
		return err
	}
	if who, err = announce(in.ctx, cl, who); err != nil {
		return err
	}
	msgs, raw, err := poll(in.ctx, cl, query, wait)
	if err != nil {
		return err
	}
	if format == "json" {
		err = emit(raw)
	} else if len(msgs) > 0 {
		reader := who.id
		for _, to := range msgs[0].To {
			if strings.EqualFold(to, who.id) {
				reader = to
			}
		}
		_, err = os.Stdout.WriteString(renderText(msgs, reader, who.flag))
		if err != nil {
			err = fmt.Errorf("cannot write the output: %v; the messages stay unread, run read again", err)
		}
	}
	if err != nil || peek || len(msgs) == 0 {
		return err
	}
	if err := ack(in.ctx, cl, who.id, msgs); err != nil {
		return fmt.Errorf("the messages were printed but could not be marked as read, so they will be delivered again: %w", err)
	}
	return nil
}

func cmdPending(in *invocation) error {
	query := url.Values{}
	var who identity
	var err error
	if in.args.has("all") {
		if in.args.has("sent") {
			return errors.New("use either --all or --sent, not both")
		}
		query.Set("all", "true")
		who, err = in.findIdentity(isSupervisor)
	} else {
		who, err = in.identity()
		query.Set("id", who.id)
		query.Set("kind", who.kind)
		if in.args.has("sent") {
			query.Set("sent", "true")
		}
	}
	if err != nil {
		return err
	}
	cl, err := in.client()
	if err != nil {
		return err
	}
	if _, err := announce(in.ctx, cl, who); err != nil {
		return err
	}
	raw, err := cl.do(in.ctx, http.MethodGet, "/v1/pending", query, nil)
	if err != nil {
		return err
	}
	return emit(raw)
}

func cmdHistory(in *invocation) error {
	format, err := in.format("json", "human")
	if err != nil {
		return err
	}
	all := in.args.has("all")
	var who identity
	if all {
		who, err = in.findIdentity(isSupervisor)
	} else {
		who, err = in.identity()
	}
	if err != nil {
		return err
	}
	query := url.Values{"limit": {"20"}}
	for _, name := range []string{"limit", "before"} {
		if in.args.has(name) {
			n, err := in.number(name, 1)
			if err != nil {
				return err
			}
			query.Set(name, strconv.FormatUint(n, 10))
		}
	}
	if in.args.has("with") {
		if err := validateID(in.args.get("with")); err != nil {
			return err
		}
		query.Set("with", in.args.get("with"))
	}
	if !all {
		query.Set("participant", who.id)
		query.Set("kind", who.kind)
	}
	cl, err := in.client()
	if err != nil {
		return err
	}
	if _, err := announce(in.ctx, cl, who); err != nil {
		return err
	}
	var msgs []Message
	raw, err := cl.call(in.ctx, http.MethodGet, "/v1/messages", query, nil, &msgs)
	if err != nil {
		return err
	}
	if format == "json" {
		return emit(raw)
	}
	color := colors()
	for i := range msgs {
		if _, err := os.Stdout.WriteString(renderMessage(&msgs[i], color)); err != nil {
			return fmt.Errorf("cannot write the output: %v; run the command again", err)
		}
	}
	return nil
}

func cmdWho(in *invocation) error {
	format, err := in.format("json", "human")
	if err != nil {
		return err
	}
	cl, err := in.client()
	if err != nil {
		return err
	}
	var list []ParticipantListItem
	raw, err := cl.call(in.ctx, http.MethodGet, "/v1/participants", nil, nil, &list)
	if err != nil {
		return err
	}
	if format == "json" {
		return emit(raw)
	}
	return renderWho(os.Stdout, list)
}

func cmdRegister(in *invocation) error {
	var req RegisterRequest
	given := 0
	for _, kind := range []string{kindAgent, kindUser, kindMonitor} {
		if in.args.has(kind) {
			req.ID, req.Kind = in.args.get(kind), kind
			given++
		}
	}
	switch {
	case given == 0:
		return fmt.Errorf("%w; register takes --agent ID, --user ID or --monitor ID", errNoIdentity)
	case given > 1:
		return errors.New("use only one of --agent, --user and --monitor")
	}
	if err := validateID(req.ID); err != nil {
		return err
	}
	if in.args.has("roles") {
		roles := []string{}
		for _, r := range strings.Split(in.args.get("roles"), ",") {
			if r = strings.TrimSpace(r); r != "" {
				roles = append(roles, r)
			}
		}
		if _, err := cleanRoles(roles); err != nil {
			return err
		}
		req.Roles = &roles
	}
	cl, err := in.client()
	if err != nil {
		return err
	}
	raw, err := cl.do(in.ctx, http.MethodPost, "/v1/participants", nil, req)
	if err != nil {
		return err
	}
	return emit(raw)
}

func cmdUnregister(in *invocation) error {
	who, err := in.identity()
	if err != nil {
		return err
	}
	cl, err := in.client()
	if err != nil {
		return err
	}
	raw, err := cl.do(in.ctx, http.MethodDelete, "/v1/participants/"+url.PathEscape(who.id), url.Values{"kind": {who.kind}}, nil)
	if err != nil {
		return err
	}
	return emit(raw)
}

func cmdServe(in *invocation) error {
	tcp := os.Getenv("INTERCOM_TCP")
	if in.args.has("tcp") {
		if tcp = in.args.get("tcp"); tcp == "" {
			return errors.New("--tcp needs an address such as 127.0.0.1:7700")
		}
	}
	in.started = true
	if !in.args.has("detach") {
		return serve(tcp)
	}
	in.interruptible()
	return detach(in.ctx, tcp)
}

func cmdStatus(in *invocation) error {
	cl, err := in.client()
	if err != nil {
		return err
	}
	raw, err := cl.do(in.ctx, http.MethodGet, "/v1/status", nil, nil)
	if err != nil {
		return err
	}
	return emit(raw)
}

func cmdStop(in *invocation) error {
	cl, err := in.client()
	if err != nil {
		return err
	}
	if _, err := cl.do(in.ctx, http.MethodPost, "/v1/shutdown", nil, nil); err != nil {
		return err
	}
	gone := func() bool {
		if cl.socket != "" {
			_, err := os.Lstat(cl.socket)
			return errors.Is(err, os.ErrNotExist)
		}
		_, err := cl.status(in.ctx)
		var u *unreachable
		return errors.As(err, &u)
	}
	for deadline := time.Now().Add(stopTimeout); !gone(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			return errors.New("the daemon accepted the request but is still running after 5s; check 'intercomctl status' and end its process if needed")
		}
	}
	return printJSON(map[string]bool{"stopped": true})
}

// cmdAgentInstructions needs no daemon.
func cmdAgentInstructions(in *invocation) error {
	in.started = true
	if _, err := os.Stdout.WriteString(agentInstructions); err != nil {
		return fmt.Errorf("cannot write the output: %v; check where stdout goes and run the command again", err)
	}
	return nil
}

func cmdVersion(in *invocation) error {
	in.started = true
	return emit([]byte(version))
}

// view is the live view shared by watch and console.
type view struct {
	cl    *client
	who   identity // may be empty
	with  string
	last  uint64
	json  bool
	color painter

	mu      *sync.Mutex // shared, keeps console and stream output apart
	highest uint64
}

var errOutput = errors.New("cannot write the output; check where stdout goes")

func (v *view) print(s string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, err := os.Stdout.WriteString(s); err != nil {
		return errOutput
	}
	return nil
}

func (v *view) message(m *Message, raw []byte) error {
	if v.with != "" && !strings.EqualFold(m.From, v.with) && !containsFold(m.To, v.with) {
		return nil
	}
	if v.json {
		return v.print(`{"event":"message","data":` + string(raw) + "}\n")
	}
	return v.print(renderMessage(m, v.color))
}

func (in *invocation) newView() (*view, error) {
	v := &view{last: 10, color: colors(), mu: &sync.Mutex{}}
	var err error
	if v.who, err = in.findIdentity(isSupervisor); err != nil {
		return nil, err
	}
	if in.args.has("last") {
		if v.last, err = in.number("last", 0); err != nil {
			return nil, err
		}
	}
	if in.args.has("with") {
		v.with = in.args.get("with")
		if err := validateID(v.with); err != nil {
			return nil, err
		}
	}
	return v, nil
}

// backlog prints the last messages. It fails if the daemon cannot be reached.
func (v *view) backlog(ctx context.Context) error {
	var err error
	if v.who, err = announce(ctx, v.cl, v.who); err != nil {
		return err
	}
	// The newest ID overall marks where the live stream starts.
	var newest []Message
	if _, err := v.cl.call(ctx, http.MethodGet, "/v1/messages", url.Values{"limit": {"1"}}, nil, &newest); err != nil {
		return err
	}
	if len(newest) > 0 {
		v.highest = newest[0].ID
	}
	if v.last == 0 {
		return nil
	}
	query := url.Values{"limit": {strconv.FormatUint(v.last, 10)}}
	if v.with != "" {
		query.Set("with", v.with)
	}
	var msgs []Message
	if _, err := v.cl.call(ctx, http.MethodGet, "/v1/messages", query, nil, &msgs); err != nil {
		return err
	}
	for i := range msgs {
		raw, err := marshal(&msgs[i])
		if err != nil {
			return err
		}
		if err := v.message(&msgs[i], raw); err != nil {
			return err
		}
		v.highest = max(v.highest, msgs[i].ID)
	}
	return nil
}

func (v *view) handle(name string, data []byte) error {
	switch name {
	case "message":
		var m Message
		if err := json.Unmarshal(data, &m); err != nil {
			return fmt.Errorf("unreadable event: %w", err)
		}
		if m.ID <= v.highest {
			return nil
		}
		if err := v.message(&m, data); err != nil {
			return err
		}
		v.highest = m.ID
	case "participant", "ack":
		if v.json {
			return v.print(`{"event":"` + name + `","data":` + string(data) + "}\n")
		}
		if name == "ack" {
			return nil
		}
		var ev participantChange
		if err := json.Unmarshal(data, &ev); err != nil {
			return fmt.Errorf("unreadable event: %w", err)
		}
		return v.print(renderParticipantEvent(time.Now(), ev.Change, ev.Participant, v.color))
	}
	return nil
}

func notice(msg string) {
	b, err := marshal(map[string]string{"notice": msg})
	if err == nil {
		fmt.Fprintln(os.Stderr, string(b))
	}
}

// follow streams until ctx ends, reconnecting after failures.
func (v *view) follow(ctx context.Context) error {
	backoff := backoffStart
	lost := false
	for {
		query := url.Values{"since": {strconv.FormatUint(v.highest, 10)}}
		if v.who.id != "" {
			query.Set("as", v.who.id)
		}
		err := v.cl.stream(ctx, query, func() {
			if lost {
				notice("reconnected")
			}
			lost, backoff = false, backoffStart
		}, v.handle)
		if errors.Is(err, errOutput) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !lost {
			notice(fmt.Sprintf("lost the stream, reconnecting: %v", err))
			lost = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, backoffMax)
		// A restarted daemon should still know who is watching.
		if who, err := announce(ctx, v.cl, v.who); err == nil {
			v.who = who
		}
	}
}

func cmdWatch(in *invocation) error {
	format, err := in.format("human", "json")
	if err != nil {
		return err
	}
	v, err := in.newView()
	if err != nil {
		return err
	}
	v.json = format == "json"
	if v.cl, err = in.client(); err != nil {
		return err
	}
	if err := v.backlog(in.ctx); err != nil {
		return err
	}
	return v.follow(in.ctx)
}

const consoleHelp = `@A text          send to A (@A,B text for several)
@all text        broadcast
@role:NAME text  send to a role
?@A text         expect a reply (also ?@all and ?@role:NAME)
/reply N text    reply to message N
/who             list participants
/pending         questions you still have to answer
/help            this help
/quit            leave
`

// parseLine turns a console line that sends something into a request.
func parseLine(line string) (SendRequest, error) {
	var req SendRequest
	usage := errors.New("unknown input; type /help to see what you can type")
	text := ""
	if rest, ok := strings.CutPrefix(line, "/reply "); ok {
		num, body, _ := strings.Cut(strings.TrimLeft(rest, " "), " ")
		n, err := strconv.ParseUint(strings.TrimPrefix(num, "#"), 10, 64)
		if err != nil || n == 0 {
			return req, errors.New("use /reply N text, where N is a message number")
		}
		req.ReplyTo, text = n, body
	} else {
		line, req.ExpectsReply = strings.CutPrefix(line, "?")
		rest, ok := strings.CutPrefix(line, "@")
		if !ok {
			return req, usage
		}
		to, body, _ := strings.Cut(rest, " ")
		text = body
		switch role, isRole := strings.CutPrefix(to, "role:"); {
		case to == "all":
			req.Broadcast = true
		case isRole && role != "":
			req.ToRole = role
		case to != "" && !isRole:
			for _, id := range strings.Split(to, ",") {
				if id != "" {
					req.To = append(req.To, id)
				}
			}
		default:
			return req, usage
		}
	}
	if strings.TrimSpace(text) == "" {
		return req, errors.New("add the text of the message after the target")
	}
	var err error
	req.Data, err = marshal(strings.ToValidUTF8(text, "\uFFFD"))
	return req, err
}

func (v *view) command(ctx context.Context, line string) error {
	switch strings.TrimSpace(line) {
	case "":
		return nil
	case "/help":
		return v.print(consoleHelp)
	case "/who":
		var list []ParticipantListItem
		if _, err := v.cl.call(ctx, http.MethodGet, "/v1/participants", nil, nil, &list); err != nil {
			return err
		}
		var b bytes.Buffer
		if err := renderWho(&b, list); err != nil {
			return err
		}
		return v.print(b.String())
	case "/pending":
		var list []PendingMessage
		query := url.Values{"id": {v.who.id}, "kind": {v.who.kind}}
		if _, err := v.cl.call(ctx, http.MethodGet, "/v1/pending", query, nil, &list); err != nil {
			return err
		}
		if len(list) == 0 {
			return v.print("no open questions for you\n")
		}
		var b strings.Builder
		for _, q := range list {
			b.WriteString(renderMessage(q.Message, v.color))
		}
		return v.print(b.String())
	}
	req, err := parseLine(line)
	if err != nil {
		return err
	}
	req.From, req.FromKind = v.who.id, v.who.kind
	res, _, err := post(ctx, v.cl, req)
	if err != nil {
		return err
	}
	out := fmt.Sprintf("sent #%d", res.ID)
	if len(res.Offline) > 0 {
		out += " (offline: " + strings.Join(res.Offline, ", ") + ")"
	}
	if res.Warning != "" {
		out += " warning: " + res.Warning
	}
	return v.print(sanitize(out) + "\n")
}

func cmdConsole(in *invocation) error {
	v, err := in.newView()
	if err != nil {
		return err
	}
	if v.who.id == "" {
		return fmt.Errorf("%w; console takes --user NAME or --monitor NAME", errNoIdentity)
	}
	if v.cl, err = in.client(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(in.ctx)
	defer cancel()
	if err := v.backlog(ctx); err != nil {
		return err
	}
	who := v.who // follow may rewrite v.who while commands run
	sender := &view{cl: v.cl, who: who, color: v.color, mu: v.mu}

	followed := make(chan error, 1)
	go func() { followed <- v.follow(ctx) }()

	lines := make(chan string)
	// Ends with the process: a blocked read of stdin cannot be interrupted.
	go func() {
		defer close(lines)
		r := bufio.NewReader(os.Stdin)
		for {
			line, err := r.ReadString('\n')
			if line != "" {
				select {
				case lines <- strings.TrimRight(line, "\r\n"):
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		select {
		case err := <-followed:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case line, ok := <-lines:
			if !ok || strings.TrimSpace(line) == "/quit" {
				return nil
			}
			if err := sender.command(ctx, line); err != nil {
				if errors.Is(err, errOutput) {
					return err
				}
				if err := sender.print("error: " + strings.ReplaceAll(sanitize(err.Error()), "\n", " ") + "\n"); err != nil {
					return err
				}
			}
		}
	}
}
