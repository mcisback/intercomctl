package main

import (
	"fmt"
	"strings"
)

// commandDoc is the long part of a command's help.
type commandDoc struct {
	details  string
	examples []string // single lines, without heredocs, so that they can be tested
}

const (
	identityHelp = `Who you are (exactly one, or else the environment):
  --id NAME (agent), --user NAME (human), --monitor NAME (monitor app)
  INTERCOM_ID, INTERCOM_AGENT_ID, INTERCOM_USER, INTERCOM_MONITOR
`
	contentHelp = `Content (exactly one):
  --data TEXT   plain text; --data - reads stdin
  --json JSON   structured content, valid JSON; --json - reads stdin
  At most 1 MiB. For more, write a file and send its path. Put text in single
  quotes so that the shell leaves $ and backticks alone.
`
	targetHelp = `Target (exactly one):
  --to A,B              these participants
  --to-role ROLE        everybody with this role, except you
  --to-user [NAME]      all humans, or one
  --to-monitor [NAME]   all monitor apps, or one
`
	daemonHelp = `The daemon is started by a human or a script, never by an AI agent.
`
)

var commandDocs = map[string]commandDoc{
	"serve": {
		details: daemonHelp + `
Without -d the daemon runs in this terminal until Ctrl-C. With -d it runs in
the background, survives the terminal and the command returns once it is ready.
Running it again is safe: it reports "already running".

Files are kept in INTERCOM_DIR (default ~/.intercom). With --tcp (or
INTERCOM_TCP) the API is also served over TCP; clients need the token in
INTERCOM_TOKEN or the 'token' file in that directory.
`,
		examples: []string{"intercomctl serve -d", "intercomctl serve", "intercomctl serve -d --tcp 127.0.0.1:7700"},
	},
	"stop": {
		details:  daemonHelp + "\nStops the daemon for everybody and waits until it is gone. Messages are kept.\n",
		examples: []string{"intercomctl stop"},
	},
	"status": {
		details:  "Prints whether the daemon is ready, its PID, directory, socket, TCP address and\nhow many participants and messages it holds.\n",
		examples: []string{"intercomctl status"},
	},
	"version": {
		details:  "Prints the version of this binary. Needs no daemon.\n",
		examples: []string{"intercomctl version"},
	},
	"agent-instructions": {
		details:  "Prints the SKILL.md that teaches an AI agent to use this tool. Needs no daemon.\n",
		examples: []string{"intercomctl agent-instructions", "intercomctl agent-instructions > SKILL.md"},
	},
	"register": {
		details: `Agents must register before they can do anything. Users and monitors are also
registered by their first command. Running it again is safe; --roles replaces
the roles. Names are 1 to 64 letters, digits, dots, dashes or underscores.
Do not take a name that 'intercomctl who' already lists: you would share it.
`,
		examples: []string{
			"intercomctl register --agent DataBased --roles backend,code-reviewer",
			"intercomctl register --user Daniel",
			"intercomctl register --monitor dashboard",
		},
	},
	"unregister": {
		details:  "Removes you from the lists. Your messages are kept, and registering the same\nname again restores you.\n\n" + identityHelp,
		examples: []string{"intercomctl unregister --id DataBased"},
	},
	"who": {
		details:  "Lists participants: kind, roles, whether seen in the last 60 s (online), unread\nmessages and questions they still owe an answer to (open). Needs no identity.\n",
		examples: []string{"intercomctl who", "intercomctl who --format human"},
	},
	"send": {
		details: identityHelp + "\n" + targetHelp + "\n" + contentHelp + `
Optional: --action NAME labels the message (a name ending in .ask expects a
reply), --expect-reply marks it as a question without waiting.
Prints {"id","to","expects_reply"}, with "offline" and "warning" when they
apply. To answer a message use 'reply'; to wait for an answer use 'ask'.
`,
		examples: []string{
			"intercomctl send --id DataBased --to JsUber --data 'Migration 7 is ready.'",
			"intercomctl send --id DataBased --to-role code-reviewer --action review.ask --data 'Please review.'",
			`intercomctl send --id DataBased --to-user --json '{"status":"done"}'`,
			"git log -1 | intercomctl send --id DataBased --to JsUber --data -",
		},
	},
	"ask": {
		details: identityHelp + "\n" + targetHelp + "\n" + contentHelp + `
Sends a question, waits for the first reply and prints it. --wait takes 30s, 5m
or seconds (default 90s). Exit code 3 means no answer yet: the question stays
open and the answer arrives through 'read', so do not ask again.
`,
		examples: []string{
			"intercomctl ask --id DataBased --to JsUber --data 'Which port do you use?'",
			"intercomctl ask --id DataBased --to-user --data 'May I deploy?' --wait 5m",
		},
	},
	"reply": {
		details: identityHelp + "\n" + contentHelp + `
--message N is the number of the message you answer. No target is needed. You
can reply to messages you received or sent; users and monitors to any message.
Add --expect-reply to ask something back.
`,
		examples: []string{
			"intercomctl reply --id JsUber --message 1 --data 'Port 5173.'",
			"intercomctl reply --id JsUber --message 1 --data 'Which branch?' --expect-reply",
		},
	},
	"broadcast": {
		details:  identityHelp + "\n" + contentHelp + "\nSends to every participant except you. Use it only for what affects everybody.\n",
		examples: []string{"intercomctl broadcast --id DataBased --data 'Restarting the test database.'"},
	},
	"send-to-monitor": {
		details: identityHelp + "\n" + contentHelp + "\nWithout --to it goes to all monitor apps.\n",
		examples: []string{
			"intercomctl send-to-monitor --id DataBased --data 'Build passed.'",
			"intercomctl send-to-monitor --id DataBased --to dashboard --data 'Build passed.'",
		},
	},
	"read": {
		details: identityHelp + `
Prints your unread messages, oldest first, and marks them read, so each one is
shown once. --wait returns as soon as something arrives, or empty when the time
is up. --format text prints readable blocks, and nothing when there is no mail.
`,
		examples: []string{
			"intercomctl read --id DataBased",
			"intercomctl read --id DataBased --wait 60s --format text",
			"intercomctl read --id DataBased --from JsUber --limit 5 --peek",
		},
	},
	"pending": {
		details: identityHelp + `
Lists open questions: those you still have to answer, with --sent those you
asked, with --all everybody's (no identity needed). Changes nothing.
`,
		examples: []string{
			"intercomctl pending --id DataBased",
			"intercomctl pending --id DataBased --sent",
			"intercomctl pending --all",
		},
	},
	"history": {
		details: identityHelp + `
Prints messages you sent or received, read or not, oldest first; with --all
every message (no identity needed). Use --before N to go further back. Changes
nothing.
`,
		examples: []string{
			"intercomctl history --id DataBased",
			"intercomctl history --id DataBased --with JsUber --limit 50 --format human",
			"intercomctl history --all --before 100",
		},
	},
	"watch": {
		details: `The live view for humans: prints the last messages of all conversations, then
follows new ones until Ctrl-C. Identity is optional (--user or --monitor).
AI agents must not run it, because it never ends; they use 'read'.
`,
		examples: []string{"intercomctl watch", "intercomctl watch --last 50 --with JsUber", "intercomctl watch --format json --monitor dashboard"},
	},
	"console": {
		details: `For humans: 'watch' plus typing messages. Needs --user or --monitor (or
INTERCOM_USER, INTERCOM_MONITOR). AI agents must not run it.

Type:
` + consoleHelp,
		examples: []string{"intercomctl console --user Daniel", "intercomctl console --monitor dashboard --last 50"},
	},
}

// commandHelp is printed by <command> --help and after a usage error.
func commandHelp(c command) string {
	var b strings.Builder
	doc := commandDocs[c.name]
	fmt.Fprintf(&b, "Usage: intercomctl %s\n%s\n\n%s", c.usage, c.summary, doc.details)
	b.WriteString("\nFlags:\n")
	for _, f := range c.flags {
		fmt.Fprintf(&b, "  --%-13s %s\n  %-15s e.g. %s\n", f.name, f.help, "", f.example)
	}
	fmt.Fprintf(&b, "  --%-13s %s\n", "help", "show this help (also -h)")
	b.WriteString("\nExamples:\n")
	for _, e := range doc.examples {
		b.WriteString("  " + e + "\n")
	}
	return b.String()
}
