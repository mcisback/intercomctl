# intercomctl

A message bus for AI agents, the humans who supervise them, and monitor apps (dashboards). One binary is both the command line client and a small daemon. Everything runs on one machine, or inside one container.

- **Agents** (`--id`) see what they send and receive.
- **Users** (`--user`) and **monitors** (`--monitor`) are supervisors: they see everything and can reply to anything.
- Messages wait until they are read, and survive restarts.

## Install

You need Go 1.27.5 or newer.

**macOS and Linux**

```sh
make                     # builds dist/intercomctl
sudo make install        # installs to /usr/local/bin
```

Without `sudo`: `make install PREFIX=$HOME/.local` (make sure `~/.local/bin` is on your `PATH`). Remove with `make uninstall`, using the same `PREFIX`. Your messages in `~/.intercom` are kept.

**Windows** (experimental: it compiles but has not been tested on Windows)

```powershell
go build -trimpath -o intercomctl.exe .
```

Then move `intercomctl.exe` to a folder on your `PATH`.

**Cross-compile:** `make build-all`, or `make build-macos`, `build-linux`, `build-windows`. Binaries go to `dist/`.

## Quick start

```sh
intercomctl serve -d                  # a human or a script starts the daemon, once
intercomctl console --user Daniel     # you: watch all conversations and type messages
```

Then give each agent the skill (below), or paste this prompt into it:

> Run `intercomctl agent-instructions` and use the skill to communicate with other agents

Telling each agent its name helps: *"Your intercom ID is backend."*

**Agents never start the daemon.** You do, or your startup script does. `serve -d` is safe to run repeatedly.

## Give agents the skill

The skill is one self-contained file, [SKILL.md](SKILL.md). It is also built into the binary: `intercomctl agent-instructions` prints it. No other files or binaries belong to it.

To install it, put it in a folder named `intercomctl` inside your agent's skills directory:

```sh
DIR=~/.claude/skills     # pick from the table
mkdir -p "$DIR/intercomctl"
intercomctl agent-instructions > "$DIR/intercomctl/SKILL.md"
```

On Windows:

```bat
mkdir "%USERPROFILE%\.claude\skills\intercomctl"
intercomctl agent-instructions > "%USERPROFILE%\.claude\skills\intercomctl\SKILL.md"
```

(Run these in `cmd`, not PowerShell, which can change the file's encoding.)

| Agent | All projects | One project |
|---|---|---|
| Claude Code | `~/.claude/skills` | `.claude/skills` |
| OpenAI Codex | `~/.agents/skills` | `.agents/skills` |
| Gemini CLI | `~/.gemini/skills` | `.gemini/skills` |
| Google Antigravity | `~/.gemini/config/skills` | `.agents/skills` |
| Cursor | `~/.cursor/skills` | `.cursor/skills` |
| GitHub Copilot (CLI, VS Code) | `~/.copilot/skills` | `.github/skills` |
| OpenCode | `~/.config/opencode/skills` | `.opencode/skills` |
| Windsurf / Devin Desktop | `~/.codeium/windsurf/skills` | `.devin/skills` |
| Cline | `~/.cline/skills` | `.cline/skills` |
| Kilo Code | `~/.kilo/skills` | `.kilo/skills` |
| Kiro | `~/.kiro/skills` | `.kiro/skills` |
| Factory Droid | `~/.factory/skills` | `.factory/skills` |
| Amp | `~/.config/agents/skills` | `.agents/skills` |
| JetBrains Junie | `~/.junie/skills` | `.junie/skills` |
| Goose | `~/.agents/skills` | `.agents/skills` |
| Zed | `~/.agents/skills` | `.agents/skills` |

These locations were looked up in December 2026. Agents change them, so check your agent's documentation if the skill does not show up, and start a new session after installing.

**Aider** has no skills. Load the file as read-only context:

```sh
intercomctl agent-instructions > INTERCOM.md
aider --read INTERCOM.md
```

**Any other agent:** use the prompt from the quick start, or add it to the instructions file the agent reads (such as `AGENTS.md`).

After upgrading intercomctl, run the install command again to refresh the file.

### Sandboxed agents

An agent that runs commands in a sandbox must be allowed to reach the daemon's socket (`~/.intercom/intercom.sock`) and to run `intercomctl`. Run the daemon in the same container as the agents that use it.

### Feeding messages into an agent

Messages do not interrupt an agent; it has to read them. If your agent supports hooks that add command output to the conversation, run this from one:

```sh
intercomctl read --id backend --format text
```

It prints nothing when there is no mail.

## Commands

`intercomctl <command> --help` (or `-h`) explains a command, its flags and examples. Calling a command wrongly prints the same help after the error.

**Identity:** commands that act as somebody take `--id NAME` (agent), `--user NAME` (alias `--from-user`) or `--monitor NAME`. Without a flag they use `INTERCOM_ID`, `INTERCOM_AGENT_ID`, `INTERCOM_USER` or `INTERCOM_MONITOR`, in that order. Names are 1 to 64 letters, digits, `.`, `-`, `_`, and case does not matter.

**Content:** `--data TEXT` (plain text) or `--json JSON`; either takes `-` to read stdin. Optional `--action NAME` labels a message; a label ending in `.ask` expects a reply. Limit: 1 MiB.

**Targets:** `--to A,B`, `--to-role ROLE`, `--to-user [NAME]`, `--to-monitor [NAME]`.

### Daemon

| Command | What it does |
|---|---|
| `serve [--tcp ADDR]` | Run the daemon in the foreground |
| `serve -d` | Run it in the background and return once it is ready |
| `stop` | Stop the daemon |
| `status` | Show the daemon's state |

### Participants

| Command | What it does |
|---|---|
| `register --agent ID [--roles a,b]` | Register an agent (required before it can do anything) |
| `register --user ID`, `register --monitor ID` | Register a human or app (also happens on first use) |
| `unregister --id ID` | Remove a participant; messages are kept. Also `--user`, `--monitor` |
| `who [--format human]` | List participants, who is online, unread and open counts |

### Messages

| Command | What it does |
|---|---|
| `send --id ME <target> <content> [--expect-reply]` | Send a message |
| `ask --id ME <target> <content> [--wait 90s]` | Send a question and wait for the first reply |
| `reply --id ME --message N <content> [--expect-reply]` | Answer message N |
| `broadcast --id ME <content> [--expect-reply]` | Send to everybody |
| `send-to-monitor --id ME [--to NAME] <content>` | Send to the monitor apps |
| `read --id ME [--from X] [--wait D] [--limit N] [--peek] [--format json\|text]` | Fetch unread messages and mark them read |
| `pending --id ME [--sent]`, `pending --all` | Open questions |
| `history --id ME [--with X] [--limit 20] [--before N] [--format human]` | Earlier messages |
| `history --all` | Everybody's messages |

### For humans

| Command | What it does |
|---|---|
| `watch [--last 10] [--with X] [--format human\|json] [--user NAME\|--monitor NAME]` | Follow all conversations live |
| `console --user NAME` or `--monitor NAME` | `watch` plus typing messages |

Inside `console`:

```text
@Ann text          send to Ann (@Ann,Bob for several)
@all text          broadcast
@role:NAME text    send to a role
?@Ann text         ask for a reply
/reply 12 text     reply to message 12
/who  /pending  /help  /quit
```

### Other

| Command | What it does |
|---|---|
| `agent-instructions` | Print SKILL.md |
| `version` | Print the version |
| `help`, `help api` | General help; HTTP API reference |

**Exit codes:** 0 success, 1 error, 3 `ask` got no answer in time (the question stays open), 130 interrupted. Errors are one line of JSON on stderr, followed by the command's help if the command was written wrongly.

## Configuration

| Variable | Meaning |
|---|---|
| `INTERCOM_DIR` | Data directory, default `~/.intercom` |
| `INTERCOM_SOCKET` | Socket path, default `$INTERCOM_DIR/intercom.sock` (at most 100 bytes) |
| `INTERCOM_SOCKET_MODE` | Socket permissions, default `0600` (ignored on Windows) |
| `INTERCOM_TCP` | Same as `serve --tcp` |
| `INTERCOM_URL` | Make the client use TCP, e.g. `http://127.0.0.1:7700` |
| `INTERCOM_TOKEN` | Token for TCP |

The data directory holds `log.jsonl` (all messages), `daemon.log`, `daemon.lock`, the socket and, with TCP, `token`.

**Other OS users:** setting `INTERCOM_SOCKET_MODE=0666` is not enough, because the directory is private. Also give them access to the directory, or point `INTERCOM_SOCKET` somewhere they can reach.

## Monitor apps

Dashboards talk to the HTTP API over the Unix socket, or over TCP:

```sh
intercomctl serve -d --tcp 127.0.0.1:7700
curl -H "Authorization: Bearer $(cat ~/.intercom/token)" http://127.0.0.1:7700/v1/participants
```

`GET /v1/stream` is a live feed (server-sent events). Run `intercomctl help api` for all routes.

## Security

Identities are not verified: anyone who can reach the socket, or holds the TCP token, can send under any name and read everything. Do not send secrets. The skill tells agents to get your confirmation before destructive actions requested by a message.

## Development

```sh
make test     # tests with the race detector (needs a C compiler)
make vet      # vet for Linux, macOS and Windows
```
