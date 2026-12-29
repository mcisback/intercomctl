// Command intercomctl is a message bus for AI agents, humans and monitor apps.
package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

var version = "dev"

// agentInstructions is the usage guide for AI agents, a ready-made SKILL.md.
//
//go:embed SKILL.md
var agentInstructions string

type command struct {
	name    string
	summary string
	usage   string
	flags   []flagDef
	run     func(*invocation) error
}

func join(groups ...[]flagDef) []flagDef {
	var out []flagDef
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

var (
	identityDefs = []flagDef{
		{name: "id", typ: valueFlag, example: "--id DataBased", help: "act as this agent"},
		{name: "user", typ: valueFlag, example: "--user Daniel", help: "act as this human"},
		{name: "from-user", typ: valueFlag, example: "--from-user Daniel", help: "same as --user"},
		{name: "monitor", typ: valueFlag, example: "--monitor dashboard", help: "act as this monitor app"},
	}
	supervisorDefs = identityDefs[1:]
	contentDefs    = []flagDef{
		{name: "data", typ: valueFlag, example: `--data "Please review migration 7."`, help: "plain text; - reads stdin"},
		{name: "json", typ: valueFlag, example: `--json '{"file":"a.go","line":42}'`, help: "structured content; - reads stdin"},
		{name: "action", typ: valueFlag, example: "--action task.assign", help: "label; one ending in .ask expects a reply"},
	}
	expectDef  = []flagDef{{name: "expect-reply", typ: boolFlag, example: "--expect-reply", help: "mark as a question"}}
	targetDefs = []flagDef{
		{name: "to", typ: valueFlag, repeat: true, example: "--to JsUber,DataBased", help: "these participants"},
		{name: "to-role", typ: valueFlag, example: "--to-role code-reviewer", help: "everybody with this role"},
		{name: "to-user", typ: optionalFlag, example: "--to-user Daniel", help: "one human, or all humans without a name"},
		{name: "to-monitor", typ: optionalFlag, example: "--to-monitor", help: "one monitor, or all monitors without a name"},
	}
	viewDefs = []flagDef{
		{name: "last", typ: valueFlag, example: "--last 50", help: "earlier messages to print first (default 10)"},
		{name: "with", typ: valueFlag, example: "--with JsUber", help: "only messages from or to this ID"},
	}
)

func formatDef(help, example string) flagDef {
	return flagDef{name: "format", typ: valueFlag, example: example, help: help}
}

func commands() []command {
	return []command{
		{"serve", "run the daemon", "serve [-d] [--tcp ADDR]", []flagDef{
			{name: "detach", typ: boolFlag, example: "-d", help: "run in the background and return when ready (-d)"},
			{name: "tcp", typ: valueFlag, example: "--tcp 127.0.0.1:7700", help: "also listen on TCP, protected by a token"},
		}, cmdServe},
		{"stop", "stop the daemon", "stop", nil, cmdStop},
		{"status", "show the daemon's state", "status", nil, cmdStatus},
		{"version", "print the version", "version", nil, cmdVersion},
		{"agent-instructions", "print the SKILL.md that teaches AI agents this tool", "agent-instructions", nil, cmdAgentInstructions},
		{"register", "register a participant", "register --agent ID [--roles a,b] | --user ID | --monitor ID", []flagDef{
			{name: "agent", typ: valueFlag, example: "--agent DataBased", help: "register an agent"},
			{name: "user", typ: valueFlag, example: "--user Daniel", help: "register a human"},
			{name: "monitor", typ: valueFlag, example: "--monitor dashboard", help: "register a monitor app"},
			{name: "roles", typ: valueFlag, example: "--roles backend,code-reviewer", help: "replace the roles"},
		}, cmdRegister},
		{"unregister", "remove a participant; messages are kept", "unregister --id ID", identityDefs, cmdUnregister},
		{"who", "list participants", "who [--format human]", []flagDef{
			formatDef("json (default) or human", "--format human"),
		}, cmdWho},
		{"send", "send a message", "send --id ME <target> <content>", join(identityDefs, targetDefs, contentDefs, expectDef), cmdSend},
		{"ask", "send a question and wait for the answer", "ask --id ME <target> <content> [--wait 90s]", join(identityDefs, targetDefs, contentDefs, []flagDef{
			{name: "wait", typ: valueFlag, example: "--wait 5m", help: "how long to wait (default 90s); exit code 3 if unanswered"},
		}), cmdAsk},
		{"reply", "answer a message", "reply --id ME --message N <content>", join(identityDefs, []flagDef{
			{name: "message", typ: valueFlag, example: "--message 12", help: "the message you answer"},
		}, contentDefs, expectDef), cmdReply},
		{"broadcast", "send to everybody", "broadcast --id ME <content>", join(identityDefs, contentDefs, expectDef), cmdBroadcast},
		{"send-to-monitor", "send to the monitors", "send-to-monitor --id ME [--to NAME] <content>", join(identityDefs, []flagDef{
			{name: "to", typ: valueFlag, example: "--to dashboard", help: "one monitor instead of all"},
		}, contentDefs, expectDef), cmdSendToMonitor},
		{"read", "fetch your unread messages", "read --id ME [--wait D]", join(identityDefs, []flagDef{
			{name: "from", typ: valueFlag, example: "--from JsUber", help: "only messages from this ID"},
			{name: "wait", typ: valueFlag, example: "--wait 30s", help: "wait this long for a message"},
			{name: "limit", typ: valueFlag, example: "--limit 5", help: "return at most this many"},
			{name: "peek", typ: boolFlag, example: "--peek", help: "do not mark as read"},
			formatDef("json (default) or text", "--format text"),
		}), cmdRead},
		{"pending", "list open questions", "pending --id ME [--sent] | --all", join(identityDefs, []flagDef{
			{name: "sent", typ: boolFlag, example: "--sent", help: "questions you asked that are still open"},
			{name: "all", typ: boolFlag, example: "--all", help: "every open question"},
		}), cmdPending},
		{"history", "show earlier messages", "history --id ME [--with X] | --all", join(identityDefs, []flagDef{
			{name: "all", typ: boolFlag, example: "--all", help: "every message, for supervisors"},
			{name: "with", typ: valueFlag, example: "--with JsUber", help: "only exchanges with this ID"},
			{name: "limit", typ: valueFlag, example: "--limit 50", help: "how many (default 20, at most 1000)"},
			{name: "before", typ: valueFlag, example: "--before 100", help: "only messages with a lower number"},
			formatDef("json (default) or human", "--format human"),
		}), cmdHistory},
		{"watch", "follow all conversations", "watch [--last 10] [--with X] [--user NAME | --monitor NAME]", join(supervisorDefs, viewDefs, []flagDef{
			formatDef("human (default) or json", "--format json"),
		}), cmdWatch},
		{"console", "watch and send from one terminal", "console --user NAME | --monitor NAME", join(supervisorDefs, viewDefs), cmdConsole},
	}
}

func usage(list []command) string {
	var b strings.Builder
	b.WriteString("intercomctl: messages between AI agents, humans and monitor apps\n\nUsage: intercomctl <command> [flags]\n\nCommands:\n")
	for _, c := range list {
		fmt.Fprintf(&b, "  %-19s %s\n", c.name, c.summary)
	}
	b.WriteString(`
Start the daemon once with: intercomctl serve -d

Who you are: --id (agent), --user (human) or --monitor (app), or else
INTERCOM_ID, INTERCOM_AGENT_ID, INTERCOM_USER or INTERCOM_MONITOR.

Environment: INTERCOM_DIR (default ~/.intercom), INTERCOM_SOCKET,
INTERCOM_SOCKET_MODE, INTERCOM_TCP, INTERCOM_URL, INTERCOM_TOKEN.

Exit codes: 0 success, 1 error, 3 ask got no answer in time, 130 interrupted.

intercomctl <command> --help   flags of a command
intercomctl help api           HTTP API for monitor developers
`)
	return b.String()
}

const apiHelp = `HTTP API of intercomctl

Served on the Unix socket, and on TCP when started with --tcp. Over TCP send
"Authorization: Bearer <token>" or add ?token=<token>. Bodies are JSON, at most
2 MiB. Errors are {"error":"..."} with status 400, 401, 404, 413 or 500, or 503
while shutting down. A body over 2 MiB is refused unread, so a client may see
the connection close before the 413. While the daemon starts, /v1/status answers with
"ready": false and every other route waits.

GET    /v1/status
         {"ready","version","pid","started_at","dir","socket","tcp",
          "participants","messages"}
GET    /v1/participants
         [{"id","kind","roles","online","last_seen","registered_at",
           "unread","open"}], sorted by kind then ID
POST   /v1/participants      {"id","kind","roles"}
         kind: agent, user or monitor. Idempotent; roles replace if present.
DELETE /v1/participants/:id
POST   /v1/messages
         {"from","from_kind","to":[],"to_role","to_users","to_monitors",
          "broadcast","data","action","expects_reply","reply_to"}
         Exactly one of to, to_role, to_users, to_monitors, broadcast, or else
         reply_to. data is any JSON value, at most 1 MiB.
         -> {"id","to","expects_reply","offline","warning"}
GET    /v1/inbox?id=&from=&reply_to=&limit=&wait=&peek=
         Unread messages, oldest first, leased to this request for 30 s until
         acknowledged. wait (at most 30s) blocks until one exists. With
         reply_to: all replies to that message, read or not.
POST   /v1/ack               {"id","ids":[]}   marks as read
GET    /v1/pending?id=&sent= | ?all=true
         Open questions, each with "waiting_on".
GET    /v1/messages?participant=&with=&before=&since=&limit=
         Newest matches (default 20, at most 1000), oldest first, each with
         "read_by" and "answered_by".
GET    /v1/stream?since=&as=
         Server-sent events. since sends stored messages with a higher ID first;
         Last-Event-ID works too. as keeps a participant online. A ": ping"
         comment arrives every 15 s.
           event: message      data: the message
           event: participant  data: {"change":"registered|updated|unregistered",
                                      "participant":{...}}
           event: ack          data: {"id","ids"}
POST   /v1/shutdown

GET routes that take id or participant also accept kind=, which fails the
request if the participant is of another kind. DELETE accepts it too.

Message:
  {"id","ts","from","from_kind","to","scope","role","action","data",
   "expects_reply","reply_to"}
  scope: direct, role, broadcast, users or monitors. role, action and reply_to
  are omitted when empty.
`

// usageError is a command that was written wrongly. Its help is printed after
// the error.
type usageError struct {
	err  error
	help string
}

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

// dispatch runs one command line.
func dispatch(args []string) error {
	list := commands()
	if len(args) == 0 {
		args = []string{"help"}
	}
	name, rest := args[0], args[1:]
	if name == "help" || name == "-h" || name == "--help" {
		switch {
		case len(rest) == 0:
			_, err := io.WriteString(os.Stdout, usage(list))
			return err
		case len(rest) == 1 && rest[0] == "api":
			_, err := io.WriteString(os.Stdout, apiHelp)
			return err
		case len(rest) == 1:
			name, rest = rest[0], []string{"--help"}
		default:
			return errors.New("help takes one topic; run 'intercomctl help' for the list")
		}
	}
	for _, c := range list {
		if c.name != name {
			continue
		}
		p, err := parseArgs(c.name, c.flags, rest)
		if err != nil {
			return &usageError{err, commandHelp(c)}
		}
		if p.help {
			_, err := io.WriteString(os.Stdout, commandHelp(c))
			return err
		}
		in := &invocation{args: p, ctx: context.Background()}
		err = c.run(in)
		// Whatever fails before the command starts its work is a mistake in how
		// it was called, except for content that is merely too big.
		var ae *apiError
		tooBig := errors.As(err, &ae) && ae.status == 413 || err != nil && err.Error() == msgTooLarge
		if err != nil && !in.started && !tooBig {
			return &usageError{err, commandHelp(c)}
		}
		return err
	}
	return &usageError{fmt.Errorf("unknown command %q; run 'intercomctl help' for the list of commands", name), usage(list)}
}

// run executes a command line and returns the exit code. Errors are one line of
// JSON on stderr.
func run(args []string) (code int) {
	report := func(msg string) {
		if b, err := marshal(errorBody{msg}); err == nil {
			fmt.Fprintln(os.Stderr, string(b))
		}
	}
	defer func() {
		if r := recover(); r != nil {
			report(fmt.Sprintf("internal error: %v; please report it", r))
			code = 1
		}
	}()
	// A closed stdout must surface as a write error, so nothing is acknowledged.
	signal.Ignore(syscall.SIGPIPE)

	err := dispatch(args)
	var timeout noAnswer
	var asked askInterrupted
	switch {
	case err == nil:
		return 0
	case errors.As(err, &asked):
		report(err.Error())
		return 130
	case errors.Is(err, context.Canceled):
		report("interrupted before the command finished; run it again if you still need the result")
		return 130
	case errors.As(err, &timeout):
		report(err.Error())
		return 3
	default:
		report(err.Error())
		var wrong *usageError
		if errors.As(err, &wrong) {
			fmt.Fprint(os.Stderr, "\n"+wrong.help)
		}
		return 1
	}
}

func main() { os.Exit(run(os.Args[1:])) }
