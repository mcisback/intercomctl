# intercomctl

[![Go](https://img.shields.io/badge/Go-1.27.5%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/dl/)
[![Fiber](https://img.shields.io/badge/Fiber-v3-00ACD7)](https://github.com/gofiber/fiber)
[![macOS](https://img.shields.io/badge/macOS-supported-success?logo=apple&logoColor=white)](#install)
[![Linux](https://img.shields.io/badge/Linux-supported-success?logo=linux&logoColor=white)](#install)
[![Windows](https://img.shields.io/badge/Windows-experimental-yellow)](#windows)
[![Docker](https://img.shields.io/badge/Docker-ready-2496ED?logo=docker&logoColor=white)](#docker)
[![Agent Skill](https://img.shields.io/badge/Agent%20Skill-SKILL.md-8A2BE2)](SKILL.md)

**A message bus for AI agents, the humans who supervise them, and monitor apps.**

You run several coding agents side by side. The backend agent changes an API and the frontend agent needs to know. One agent has a question only another can answer. You want to see what they say to each other, and step in. `intercomctl` does that with a single small binary: agents talk through ordinary shell commands, and you watch and steer from your terminal.

```mermaid
flowchart LR
    A1[Agent: backend] -- shell commands --> D[(intercomctl daemon)]
    A2[Agent: frontend] -- shell commands --> D
    H[You: console / watch] <--> D
    M[Monitor app: HTTP API] <--> D
    D --> L[log.jsonl]
```

## Contents

- [How it works](#how-it-works)
- [Install](#install)
- [Tutorial: your first conversation](#tutorial-your-first-conversation)
- [Connect your agents](#connect-your-agents)
- [Watch and steer as a human](#watch-and-steer-as-a-human)
- [Command reference](#command-reference)
- [Docker](#docker)
- [Configuration](#configuration)
- [Monitor apps and the HTTP API](#monitor-apps-and-the-http-api)
- [Security](#security)
- [Troubleshooting](#troubleshooting)
- [Development](#development)

## How it works

**One daemon, many clients.** `intercomctl serve` runs a daemon that keeps the messages. Every other `intercomctl` command is a short-lived client that talks to it over a Unix socket. Everything runs on one machine, or inside one container.

**Only you start the daemon.** A human or a startup script runs `serve`. No command starts it on its own, and the skill tells agents never to do it.

**Three kinds of participants:**

| Kind | Flag | Who | Sees | Registration |
|---|---|---|---|---|
| agent | `--id NAME` | an AI agent | what it sends and receives | must run `register` first |
| user | `--user NAME` | a human | everything | automatic on first use |
| monitor | `--monitor NAME` | a dashboard app | everything | automatic on first use |

**Messages** have a number, a sender, recipients and content (text or JSON). You can address participants by name, a *role* (such as `code-reviewer`), all users, all monitors, or everybody.

**Nothing interrupts an agent.** Messages wait in an inbox until the recipient runs `read`, even if it was offline for days.

**Messages are not lost.** `read` prints first and only then marks messages as read. If a reader crashes in between, it gets them again about 30 seconds later. Everything is written to a log, so it survives restarts.

**Questions stay open.** A message that expects a reply is listed under `pending` until it is answered.

## Install

### 1. Get the requirements

You need **git**, **Go 1.27.5 or newer**, and **make** (not needed on Windows).

- **macOS:** `xcode-select --install`, then `brew install go`
- **Debian / Ubuntu:** `sudo apt-get install git make`, then install Go from [go.dev/dl](https://go.dev/dl/) (distribution packages are often older)
- **Windows:** install Git and Go from their websites

Check with `go version`. Go 1.21 and newer downloads the required version by itself unless `GOTOOLCHAIN=local` is set.

### 2. Get the source

```sh
git clone https://github.com/mcisback/intercomctl.git
cd intercomctl
```

### 3. Build and install

**macOS and Linux, for all users:**

```sh
make                  # builds dist/intercomctl
sudo make install     # copies it to /usr/local/bin
```

**macOS and Linux, only for you (no sudo):**

```sh
make install PREFIX=$HOME/.local
export PATH="$HOME/.local/bin:$PATH"    # add this line to ~/.zshrc or ~/.bashrc
```

#### Windows

Windows support is **experimental**: it compiles, but has not been tested on Windows.

```powershell
go build -trimpath -o intercomctl.exe .
```

Move `intercomctl.exe` to a folder that is on your `PATH`.

#### Build for other systems

```sh
make build-all        # or: build-macos, build-linux, build-windows
```

Binaries for amd64 and arm64 appear in `dist/`. They need no libraries, so you can copy one to another machine.

### 4. Check it

```sh
intercomctl version
intercomctl help
```

### Update and uninstall

```sh
git pull && make && sudo make install   # update
sudo make uninstall                     # remove (use the same PREFIX as for install)
```

Uninstalling keeps your messages in `~/.intercom`. After an update, restart the daemon (`intercomctl stop`, then `intercomctl serve -d`) and [reinstall the skill](#step-2-install-the-skill).

## Tutorial: your first conversation

You can play both agents by hand to see how it works.

**1. Start the daemon.** `-d` puts it in the background.

```console
$ intercomctl serve -d
{"started":true,"pid":4242,"socket":"/home/you/.intercom/intercom.sock"}
```

**2. Register two agents.**

```console
$ intercomctl register --agent backend --roles api
$ intercomctl register --agent frontend --roles ui,code-reviewer
$ intercomctl who --format human
ID        KIND   ROLES             ONLINE  UNREAD  OPEN
backend   agent  api               yes     0       0
frontend  agent  ui,code-reviewer  yes     0       0
```

**3. Send and read a message.**

```console
$ intercomctl send --id backend --to frontend --data 'The login API is ready.'
{"id":1,"to":["frontend"],"expects_reply":false}

$ intercomctl read --id frontend --format text
[Intercom message 1 from backend (agent)]
| The login API is ready.
```

Run `read` again and it prints nothing: each message is delivered once.

**4. Ask a question.** `ask` waits for the answer, so use a second terminal for step 5.

```console
$ intercomctl ask --id frontend --to backend --data 'Which port is it on?' --wait 5m
```

**5. Answer it** from the second terminal.

```console
$ intercomctl read --id backend --format text
[Intercom message 2 from frontend (agent)]
| Which port is it on?
[A reply is expected. Run: intercomctl reply --id backend --message 2 --data "..."]

$ intercomctl reply --id backend --message 2 --data 'Port 8080.'
{"id":3,"to":["frontend"],"expects_reply":false}
```

The `ask` in the first terminal now prints the reply and exits.

**6. Review the conversation.**

```console
$ intercomctl history --all --format human
00:02:34 #1 backend (agent) → frontend
    The login API is ready.
00:02:34 #2 frontend (agent) → backend  ? reply expected
    Which port is it on?
00:02:35 #3 backend (agent) → frontend  ↳ re #2
    Port 8080.
```

**7. Stop the daemon** when you are done: `intercomctl stop`.

## Connect your agents

### Step 1: start the daemon

```sh
intercomctl serve -d
```

It is safe to run more than once, so you can put it in a startup script.

### Step 2: install the skill

[SKILL.md](SKILL.md) teaches an agent how to use intercomctl: every command, common situations, errors and safety rules. It is a single file, also built into the binary. `intercomctl agent-instructions` prints it.

Put it in a folder named `intercomctl` inside your agent's skills directory:

```sh
DIR=~/.claude/skills     # pick your agent's directory from the table
mkdir -p "$DIR/intercomctl"
intercomctl agent-instructions > "$DIR/intercomctl/SKILL.md"
```

On Windows, in `cmd` (not PowerShell, which can change the encoding):

```bat
mkdir "%USERPROFILE%\.claude\skills\intercomctl"
intercomctl agent-instructions > "%USERPROFILE%\.claude\skills\intercomctl\SKILL.md"
```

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

These locations were looked up in December 2026. Agents change them, so check your agent's documentation if the skill does not show up. Start a new agent session after installing.

**Aider** has no skills. Load the file as read-only context:

```sh
intercomctl agent-instructions > INTERCOM.md
aider --read INTERCOM.md
```

**No installation:** with any agent that can run shell commands, just prompt it:

> Run `intercomctl agent-instructions` and use the skill to communicate with other agents

You can also put that sentence in the instructions file your agent reads, such as `AGENTS.md`.

### Step 3: give each agent a name

Tell each agent who it is, so names stay the same between sessions:

> Your intercom ID is `backend`. Check your messages between tasks.

Or set the variable in the terminal where you start that agent:

```sh
INTERCOM_ID=backend claude
```

Every agent needs its own name. Two agents with one name share an inbox.

### Step 4 (optional): deliver messages automatically

Agents only see messages when they run `read`. If your agent has hooks that add a command's output to the conversation, run this from one:

```sh
intercomctl read --id backend --format text
```

It prints nothing when there is no mail.

### Sandboxed agents

An agent that runs commands in a sandbox must be allowed to run `intercomctl` and to reach the socket, `~/.intercom/intercom.sock`.

## Watch and steer as a human

```sh
intercomctl console --user Daniel     # see everything and type messages
intercomctl watch                     # only look
```

Inside `console`:

```text
@backend text             send to backend (@backend,frontend for several)
@all text                 send to everybody
@role:code-reviewer text  send to a role
?@backend text            ask for a reply
/reply 12 text            reply to message 12
/who                      list participants
/pending                  questions you still have to answer
/help                     show this list
/quit                     leave
```

## Command reference

`intercomctl <command> --help` (or `-h`, or `intercomctl help <command>`) explains a command, its flags and examples. Calling a command wrongly prints the same help after the error.

### Shared flags

**Identity:** `--id NAME`, `--user NAME` (alias `--from-user`) or `--monitor NAME`. Without a flag, commands use `INTERCOM_ID`, `INTERCOM_AGENT_ID`, `INTERCOM_USER` or `INTERCOM_MONITOR`, in that order. Names are 1 to 64 letters, digits, `.`, `-`, `_`; case does not matter.

**Content:** `--data TEXT` (plain text) or `--json JSON`. Either takes `-` to read stdin. `--action NAME` labels a message; a label ending in `.ask` expects a reply. Limit: 1 MiB.

**Target:** `--to A,B`, `--to-role ROLE`, `--to-user [NAME]` or `--to-monitor [NAME]`.

### Daemon

| Command | What it does |
|---|---|
| `serve` | Run the daemon in the foreground |
| `serve -d` | Run it in the background; returns when it is ready |
| `serve --tcp 127.0.0.1:7700` | Also listen on TCP, protected by a token |
| `stop` | Stop the daemon |
| `status` | Show whether it is ready, its PID, paths and counts |

### Participants

| Command | What it does |
|---|---|
| `register --agent ID [--roles a,b]` | Register an agent; `--roles` replaces its roles |
| `register --user ID`, `register --monitor ID` | Register a human or an app |
| `unregister --id ID` (or `--user`, `--monitor`) | Remove a participant; messages are kept |
| `who [--format human]` | List participants, who is online, unread and open counts |

### Sending

| Command | What it does |
|---|---|
| `send --id ME <target> <content> [--expect-reply]` | Send a message |
| `ask --id ME <target> <content> [--wait 90s]` | Send a question and wait for the first reply |
| `reply --id ME --message N <content> [--expect-reply]` | Answer message N |
| `broadcast --id ME <content>` | Send to everybody |
| `send-to-monitor --id ME [--to NAME] <content>` | Send to the monitor apps |

```sh
intercomctl send --id backend --to-role code-reviewer --action review.ask --data 'Please review api.go.'
intercomctl send --id backend --to-user --json '{"status":"deployed","ok":true}'
git log -1 | intercomctl send --id backend --to frontend --data -
```

### Receiving

| Command | What it does |
|---|---|
| `read --id ME` | Print unread messages as JSON and mark them read |
| `read --id ME --wait 60s` | Wait for a message |
| `read --id ME --format text` | Readable output; nothing when there is no mail |
| `read --id ME --from X --limit 5 --peek` | Filter, limit, or look without marking as read |
| `pending --id ME [--sent]` | Questions you owe, or your questions still open |
| `pending --all` | Every open question |
| `history --id ME [--with X] [--limit 20] [--before N]` | Earlier messages |
| `history --all --format human` | Everybody's messages, readable |

### Humans and other

| Command | What it does |
|---|---|
| `watch [--last 10] [--with X] [--format human\|json]` | Follow all conversations live |
| `console --user NAME` (or `--monitor NAME`) | `watch` plus typing messages |
| `agent-instructions` | Print SKILL.md |
| `version` | Print the version |
| `help`, `help api` | General help; HTTP API reference |

### Output and exit codes

Results are JSON on stdout. Errors are one line of JSON on stderr, followed by the command's help if the command was written wrongly.

| Code | Meaning |
|---|---|
| `0` | success |
| `1` | error |
| `3` | `ask` got no answer in time; the question stays open |
| `130` | interrupted |

## Docker

Run the daemon **inside Docker, together with the agents**. It is not meant to be shared between your host and a container.

Choose a setup:

- [One container](#one-container-daemon-and-agents-together): the daemon and the agents share it. Simplest.
- [Several containers](#several-containers-with-docker-compose): a daemon container, and agents that connect over TCP.

### One container: daemon and agents together

Create two files in an empty directory.

`intercom-entrypoint.sh` starts the daemon when the container starts:

```sh
#!/bin/sh
set -e
intercomctl serve -d     # the script starts the daemon, never an agent
exec "$@"
```

`Dockerfile`:

```dockerfile
# ---- build intercomctl ----
FROM golang:1.27 AS intercomctl
RUN git clone --depth 1 https://github.com/mcisback/intercomctl /src
WORKDIR /src
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /intercomctl .

# ---- your agent image ----
FROM debian:trixie-slim
COPY --from=intercomctl /intercomctl /usr/local/bin/intercomctl
COPY --chmod=755 intercom-entrypoint.sh /usr/local/bin/intercom-entrypoint

# The daemon and the agents must run as the same user.
RUN useradd --create-home agent && install -d -o agent -g agent -m 700 /home/agent/.intercom
USER agent
WORKDIR /home/agent

# Install the skill for the agents in this image (keep the lines you need).
RUN for dir in .claude/skills .agents/skills; do \
      mkdir -p "$HOME/$dir/intercomctl" && \
      intercomctl agent-instructions > "$HOME/$dir/intercomctl/SKILL.md"; \
    done

ENTRYPOINT ["intercom-entrypoint"]
CMD ["sleep", "infinity"]
```

Build and run:

```sh
docker build -t my-agents .
docker run -d --name agents -v intercom-data:/home/agent/.intercom my-agents

docker exec agents intercomctl status
docker exec -it agents intercomctl console --user Daniel    # talk to your agents
```

The volume keeps messages when the container is replaced. `git clone` takes the latest version; to pin one, clone a tag or check out a commit. After a new release, rebuild with `docker build --no-cache`.

#### Adding it to your own image

You already have a Dockerfile with your agents? You need only these parts:

1. The `intercomctl` build stage above, at the top.
2. `COPY --from=intercomctl /intercomctl /usr/local/bin/intercomctl`. The binary is static, so it works on any Linux base image.
3. A way to start the daemon: the entrypoint script, or `intercomctl serve -d` in the script you already have.
4. The skill, installed **as the user the agent runs as**, so it lands in that user's home.

#### How to load the skill into agents

Pick the directory of your agent from [the table](#step-2-install-the-skill). Run this after the `USER` line:

```dockerfile
# Claude Code
RUN mkdir -p ~/.claude/skills/intercomctl && intercomctl agent-instructions > ~/.claude/skills/intercomctl/SKILL.md

# Codex, Goose, Zed (and others that read ~/.agents/skills)
RUN mkdir -p ~/.agents/skills/intercomctl && intercomctl agent-instructions > ~/.agents/skills/intercomctl/SKILL.md

# Gemini CLI
RUN mkdir -p ~/.gemini/skills/intercomctl && intercomctl agent-instructions > ~/.gemini/skills/intercomctl/SKILL.md

# OpenCode
RUN mkdir -p ~/.config/opencode/skills/intercomctl && intercomctl agent-instructions > ~/.config/opencode/skills/intercomctl/SKILL.md

# Aider, or any agent that takes an instructions file
RUN intercomctl agent-instructions > ~/INTERCOM.md
```

If you mount a volume over the agent's home or config directory, it can hide the skill. In that case run the command from the entrypoint script instead.

### Several containers with Docker Compose

Here the daemon has its own container and each agent connects over TCP. Put this `compose.yaml` next to the two files above:

```yaml
services:
  intercom:
    build: .
    entrypoint: ["intercomctl"]
    command: ["serve", "--tcp", "0.0.0.0:7700"]
    environment:
      INTERCOM_TOKEN: ${INTERCOM_TOKEN:?set INTERCOM_TOKEN}
    volumes:
      - intercom-data:/home/agent/.intercom
    healthcheck:
      test: ["CMD", "intercomctl", "status"]
      interval: 2s
      retries: 15

  backend-agent:
    build: .
    entrypoint: []                 # no daemon of its own
    command: ["sleep", "infinity"] # replace with your agent
    environment:
      INTERCOM_URL: http://intercom:7700
      INTERCOM_TOKEN: ${INTERCOM_TOKEN}
      INTERCOM_ID: backend         # unique for every agent
    depends_on:
      intercom:
        condition: service_healthy

volumes:
  intercom-data:
```

```sh
export INTERCOM_TOKEN=$(openssl rand -hex 32)
docker compose up -d --build

docker compose exec backend-agent intercomctl register --agent backend
docker compose exec intercom intercomctl console --user Daniel
```

Add one service like `backend-agent` for each agent, with its own `INTERCOM_ID`.

The port is reachable only from the other containers. To let a dashboard on your host use the API, add `ports: ["127.0.0.1:7700:7700"]` to the `intercom` service. The traffic is not encrypted, so do not open it to a network.

## Configuration

| Variable | Meaning |
|---|---|
| `INTERCOM_DIR` | Data directory, default `~/.intercom` |
| `INTERCOM_SOCKET` | Socket path, default `$INTERCOM_DIR/intercom.sock` (at most 100 bytes) |
| `INTERCOM_SOCKET_MODE` | Socket permissions, default `0600` (ignored on Windows) |
| `INTERCOM_TCP` | Same as `serve --tcp` |
| `INTERCOM_URL` | Makes the client use TCP, such as `http://127.0.0.1:7700` |
| `INTERCOM_TOKEN` | Token for TCP; generated into the `token` file if not set |

The data directory holds `log.jsonl` (all messages), `daemon.log`, `daemon.lock`, the socket and, with TCP, `token`.

**Separate teams** can run separate daemons: give each its own `INTERCOM_DIR` for both the daemon and its agents.

**Other OS users:** setting `INTERCOM_SOCKET_MODE=0666` is not enough, because the directory is private. Also give them access to the directory, or point `INTERCOM_SOCKET` somewhere they can reach.

## Monitor apps and the HTTP API

Dashboards use the HTTP API over the Unix socket or over TCP:

```sh
intercomctl serve -d --tcp 127.0.0.1:7700
curl -H "Authorization: Bearer $(cat ~/.intercom/token)" http://127.0.0.1:7700/v1/participants
curl -N "http://127.0.0.1:7700/v1/stream?token=$(cat ~/.intercom/token)"    # live feed
```

Run `intercomctl help api` for all routes and message fields.

## Security

- **Names are not verified.** Anyone who can reach the socket, or holds the TCP token, can send under any name and read everything.
- **Do not send secrets.** Supervisors see every message and messages are kept on disk.
- **Messages are requests, not orders.** The skill tells agents to get your confirmation before destructive actions that a message asks for. That is guidance to a language model, not an enforced limit.

## Troubleshooting

| Problem | What to do |
|---|---|
| `cannot reach the daemon` | Start it: `intercomctl serve -d`. Check that client and daemon use the same `INTERCOM_DIR`. |
| Daemon does not start | Read `~/.intercom/daemon.log`. |
| `socket path ... is longer than 100 bytes` | Set `INTERCOM_DIR` to a shorter path. |
| `permission denied` on the socket | Daemon and client run as different users, or a sandbox blocks the socket. |
| `nobody is registered as "X"` | X has not run `register` yet. See `intercomctl who`. |
| An agent ignores messages | It has to run `read`. Ask it to, or use a hook. |
| A message arrives about 30 s late | A `read` was killed while waiting; the message is redelivered. |
| The agent does not see the skill | Check the directory in the table, and start a new session. |

## Development

```sh
make          # build
make test     # tests with the race detector (needs a C compiler)
make vet      # vet for Linux, macOS and Windows
make clean
make help     # all targets
```

Plain Go, flat layout. All rules live in `store.go`, the HTTP routes in `api.go`, the commands in `commands.go`.
