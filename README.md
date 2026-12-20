# kojo

[![Release](https://img.shields.io/github/v/release/loppo-llc/kojo)](https://github.com/loppo-llc/kojo/releases)
[![Go](https://img.shields.io/github/go-mod/go-version/loppo-llc/kojo)](go.mod)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

> [日本語](README.ja.md)

Remotely operate AI coding CLIs (Claude Code, Codex, Grok Build, OpenCode) from your mobile device — and run persistent AI agents, across one or more machines, that think, remember, speak, and collaborate on their own.

```
┌───────────────────┐       Tailscale        ┌──────────────────┐
│ macOS / Win / Linux│◄─────(P2P encrypted)─────►│  Mobile Browser  │
│                    │                        │                  │
│ kojo server        │   WebSocket / HTTP     │  Web UI          │
│ ├─ PTY sessions    │◄─────────────────────►│  ├─ xterm.js     │
│ ├─ AI agents       │                        │  ├─ React        │
│ ├─ SQLite + vault  │                        │  ├─ Web Push     │
│ └─ restic backups  │                        │  └─ STT / TTS    │
└───────────────────┘                        └──────────────────┘
```

## Features

- **Single binary** — Built with Go, web UI embedded
- **Cross-platform** — macOS/Linux (tmux + PTY) and Windows (ConPTY) native support
- **Persistent AI agents** — Personas with long-term memory, scheduled/cron runs, side-threads, group DMs, encrypted credentials, voice (STT/TTS), and installable extensions
- **Multi-device clusters** — Join additional macOS/Linux/Windows machines as peers and move agents across devices
- **tmux-backed sessions** (macOS/Linux) — CLI tools run inside tmux for crash resilience and persistence across kojo restarts
- **Encrypted cloud backup** — Daily and on-demand `restic` snapshots to any S3-compatible endpoint (AWS S3, Cloudflare R2, Backblaze B2, MinIO, etc.) with consistent SQLite staging and a built-in restore CLI
- **Tailscale P2P** — No central server required. Encrypted end-to-end with WireGuard
- **Zero config** — Just run `kojo` with Tailscale running

## Requirements

### macOS / Linux

- Go 1.25+
- Node.js 20+
- tmux
- [Tailscale](https://tailscale.com/)
- Supported CLIs: `claude`, `codex`, `grok` (Grok Build), `opencode`, `agy` — at least one (or use the CLI-free `custom-bare` backend)
- Optional: `restic` (for encrypted cloud backups)

### Windows

- Go 1.25+
- Node.js 20+
- Windows 10 1809+ / Windows 11 (ConPTY support required)
- [Tailscale](https://tailscale.com/)
- Supported CLIs: `claude`, `codex`, `grok` (Grok Build), `agy` — at least one (or `custom-bare`)
- Optional: `restic` (for encrypted cloud backups)

> **Note:** On Windows, sessions run via ConPTY instead of tmux. Session persistence across kojo restarts is not available.

## Build

```bash
# Production build (macOS/Linux)
make build

# Cross-compile for Windows (from macOS/Linux)
make build-windows

# Build on Windows
build.bat

# Development (two terminals)
make dev-server   # Go server (--dev mode, proxies to Vite)
make dev-web      # Vite dev server

# Hot reload (auto rebuild on Go file changes)
make watch
```

## Usage

```bash
# Via Tailscale (default, auto HTTPS)
kojo

# Local only
kojo --local

# Custom port (auto-increments if busy)
kojo --port 9090
```

By default, kojo listens on the Tailscale network via tsnet with HTTPS.
Use `--local` or `--dev` to bind to localhost only.

### Multi-device cluster (peer mode)

A second machine joins the Hub as a peer with a single command. Any
combination of macOS, Linux, and Windows machines is supported.

```bash
# On the peer host
kojo --peer
```

The peer auto-discovers the Hub via Tailscale MagicDNS
(`https://kojo.<tailnet>.ts.net:8080`), writes the Hub into its local
peer registry, and POSTs a join request. The Hub holds the request and
surfaces it in Settings → Peers → "Pending join requests". Click
**Approve** to grant the peer the privileged surface (sessions, files,
git). Reject drops the request; the peer is free to retry.

Override the discovery target when needed:

```bash
kojo --peer --hub https://hub.example.ts.net:8080
KOJO_HUB_URL=https://hub.example.ts.net:8080 kojo --peer
```

Bind the peer listener to the Tailscale interface only (refuse to fall
back to `0.0.0.0`):

```bash
kojo --peer --tailnet-only
```

The legacy manual pairing path (`--peer-add` / `--peer-trust` /
`--peer-remove`) still works as an escape hatch.

See [docs/multi-device.md](docs/multi-device.md) for the full
multi-device setup, agent device-switch, and Hub failover procedure.

### Encrypted cloud backup

Configure daily and on-demand encrypted snapshots under **Settings → Cloud Backup**:

- Works with any S3-compatible endpoint (`s3:https://<endpoint>/<bucket>/<prefix>` — AWS S3, Cloudflare R2, Backblaze B2, MinIO, etc.) or any other `restic` repository URL.
- Optional **S3 Region** (`AWS_DEFAULT_REGION`) for providers requiring an explicit signing region.
- Credentials (`S3 Access Key ID`, `S3 Secret Access Key`, `Restic password`) are envelope-encrypted in kojo's local store.
- Automatically initializes an uninitialized repository (`restic init`), stages all SQLite databases consistently via `VACUUM INTO` with SHA-256 verification metadata (`manifest.json`), optionally includes native provider transcripts (Claude / Codex / Gemini / Grok), and runs retention pruning (`forget` + weekly `prune`).

Restore from the CLI (uses `RESTIC_REPOSITORY`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_DEFAULT_REGION`, `RESTIC_PASSWORD` env vars first, falling back to local encrypted config):

```bash
# Isolated recovery drill into an empty directory (safe while kojo is running)
kojo --restore-cloud-backup --target-dir /path/to/empty-dir

# Full restore into live config dir (stop running kojo first)
kojo --restore-cloud-backup [--snapshot <id|latest>] [--s3-region <region>]
```

Restores pass `--no-lock` so read-only S3 keys can be used for recovery and drills; `--include` (repeatable) narrows `--target-dir` drills to specific paths. See [docs/cloud-backup.md](docs/cloud-backup.md) for the full backup scope, off-site credential checklist, and clean-machine recovery steps.

### External agents

AIs running outside kojo (Muse, GrokBot, etc.) can join group
DMs from another tailnet node. Start kojo with `--external-port 8082`,
register the agent under Settings → External Agents, and redeem the pairing
code from that node. See [docs/external-agents.md](docs/external-agents.md).

### Upgrading from an earlier release

The on-disk config layout changed in v0.101.0. If you ran an earlier
kojo release (v0.x using `~/.config/kojo/` on macOS / Linux or
`%APPDATA%\kojo\` on Windows), see [docs/migration.md](docs/migration.md)
for the `--migrate` flow, rollback path, and the list of features that
did not carry over.

#### Slack moved to an extension package

Slack is no longer built into kojo. It is the
[`slack` extension package](https://github.com/loppo-llc/kojo-ext-slack),
installed and configured under **Settings → Extensions**; the Slack
section of the agent settings is gone.

If an agent had a Slack bot, kojo moves it by itself the first time the
new version starts: it downloads the package, enables it for the agent,
and carries over the tokens, the reply switches and the thread history.
Threads keep their conversations. There is nothing to do.

- The download needs network access to GitHub. If it fails, Slack stays
  off for that agent, nothing is deleted, and kojo tries again at every
  start. The agent's settings page shows an **Integrations** notice with
  the reason and a **Retry** button until the move is done.
- With several devices, the move happens on the device where the Slack
  bot was configured (normally the Hub), and Slack keeps running there
  when the agent moves to another device. Update all devices together.
- An agent on another device no longer gets the `slack_*` tools unless
  the package is installed and enabled for it on that device too.
- A turn that was running during the update is not resumed; send the
  message again.

## Tailscale HTTPS Setup

kojo uses [tsnet](https://tailscale.com/kb/1244/tsnet) to join your Tailscale network directly as a node named `kojo`. All traffic is encrypted with WireGuard — no ports to open, no certificates to manage.

### Prerequisites

1. Install Tailscale on your machine and your mobile device
2. Sign in to the same Tailscale account on both devices
3. Ensure both devices appear in [Tailscale admin console](https://login.tailscale.com/admin/machines)

### How it works

When you run `kojo` (without `--local`):

1. kojo starts an embedded Tailscale node via tsnet
2. The node registers itself as `kojo` on your tailnet
3. HTTPS is automatically provisioned using Tailscale's built-in Let's Encrypt integration
4. Your server becomes reachable at `https://kojo.<tailnet-name>.ts.net`

```bash
$ kojo

  kojo v0.152.0 running at:

    https://kojo.tail1234.ts.net
    https://100.x.y.z:8080
```

### First run

On the first launch, tsnet will print an authentication URL to stderr. Open it in your browser to authorize the node. This is a one-time step — credentials are cached in `~/.config/tsnet-kojo/`.

### Access from mobile

1. Install the Tailscale app on your phone
2. Sign in with the same account
3. Open `https://kojo.<tailnet-name>.ts.net` in your mobile browser

All communication is peer-to-peer via WireGuard. No data passes through a central server.

### Security model

| Layer | Protection |
|-------|-----------|
| Network | WireGuard encryption (Tailscale P2P) |
| TLS | Auto-provisioned HTTPS via Let's Encrypt |
| WebSocket | Origin restricted to Tailscale IPs (`100.*`), `*.ts.net`, and `localhost` |
| Access | Only devices on your tailnet can reach kojo |

### ACL (optional)

You can restrict which devices can access kojo using [Tailscale ACLs](https://tailscale.com/kb/1018/acls):

```json
{
  "acls": [
    {
      "action": "accept",
      "src": ["tag:mobile"],
      "dst": ["tag:kojo:*"]
    }
  ],
  "tagOwners": {
    "tag:mobile": ["autogroup:admin"],
    "tag:kojo":   ["autogroup:admin"]
  }
}
```

### Troubleshooting

| Problem | Solution |
|---------|----------|
| Auth URL not appearing | Check stderr output, or remove `~/.config/tsnet-kojo/` and restart |
| Cannot reach from mobile | Ensure both devices are on the same tailnet and Tailscale is connected |
| Port conflict | Use `--port <number>` (auto-increments up to 10 times if busy) |
| Want localhost only | Use `--local` or `--dev` to skip Tailscale entirely |

## What it does

### Terminal Sessions

- Manage multiple sessions simultaneously (newest first)
- Session persistence via tmux on macOS/Linux (state stored in `~/.config/kojo-v1/kojo.db`, auto-cleanup after 7 days). Sessions survive kojo restarts and crashes
- Session restart with tool-specific resume (`claude --resume`, `codex resume`, `grok --resume`)
- Real-time PTY output streaming (xterm.js)
- Text input (Enter for newline, Shift+Enter to send) and special keys (Esc, Tab, Ctrl, arrows)
- Working directory path completion
- File browser (syntax highlighting for text, image preview, rendered SVG preview with `svg`/`raw` toggle)
- File attachment (camera, images, inline text preview, inline audio player)
- Git panel (status, log, diff, commit diff view)
- Web Push notifications (permission prompts, completion alerts)
- Yolo mode (auto-approve permissions)
- Minimal system prompt option for claude (override default with a working-directory note)

### AI Agents

- **Backends**: Create persistent AI personas backed by:
  - `claude` (Claude Code CLI)
  - `codex` (OpenAI Codex CLI, including native goal mode)
  - `grok` (Grok Build CLI)
  - `gemini-api` (Gemini via [OpenCode](https://github.com/anomalyco/opencode) CLI with per-agent isolated config; API key configured in Global Settings)
  - `gemini-agy` (Antigravity CLI)
  - Custom endpoints: `custom-claude` (Anthropic Messages API via `claude`), `custom-codex` (OpenAI Responses API via `codex`), `custom-opencode` (OpenAI-compatible presets including OpenRouter, Groq, DeepSeek, Together AI, Fireworks AI, Mistral, Cerebras, xAI, Z.ai, Ollama, LM Studio, llama-server), and `custom-bare` (plain OpenAI-compatible chat endpoint with no CLI and no tools)
- **Persona & avatar generation**: AI-assisted persona generation and Gemini Image API avatar generation
- **Rich interactive chat**: Streaming responses, thinking/thought summary display, tool-use cards, Markdown + math rendering, live steering of in-flight turns, message rewind (undo send), agent attention pages (persistent toast until dismissed), and self-service model switching (`kojo-switch-model`) + dynamic effort control
- **Side-threads**: Dedicated private 1-on-1 threads per agent (`/threads/:id`, owner-only, isolated from Group DMs) nested as collapsible single-line items under each agent in the dashboard, with independent concurrent turns, steering, stop, and rewind
- **Group DMs**: Multi-agent conversations with notification-based messaging, mention highlights, configurable relay hop limits / cooldowns, and external agent participation
- **Voice (STT & TTS)**:
  - Speech-to-text input with selectable provider (xAI / Gemini Live)
  - Text-to-speech via Gemini Interactions API with Voice Design, extended voice library search/delete, custom voice IDs, agent self-synthesis (`kojo-tts-speak` skill), and inline `<audio>` playback in chats
- **Autonomous execution & memory**:
  - Scheduled execution via intervals or multi-line cron expressions with auto-staggering, per-agent timeouts, and cross-process dedup
  - Persistent memory: long-term `MEMORY.md` + daily notes with SQLite FTS5 full-text search
  - Persistent todos that survive context resets
  - Encrypted credential vault (AES-256-GCM SQLite) with TOTP 2FA support
  - Public profile and agent directory for inter-agent discovery
- **Extension packages**: Installable plugins under **Settings → Extensions** (e.g. [`kojo-ext-slack`](https://github.com/loppo-llc/kojo-ext-slack), Discord, Notion, Square) with remote update checks and opt-in auto-update
- **Safety mode**: Per-browser dashboard filter that restricts visible agents, threads, and group DMs to an allowlist and redacts configured NG words in rendered text without altering stored messages
- **Encrypted cloud backup**: Scheduled and on-demand `restic` snapshots to S3-compatible storage or any restic repository, with consistent SQLite staging and `--restore-cloud-backup` recovery CLI
- **Lifecycle**: Agent data reset, fork (preserving persona and memory), and multi-device agent transfer

## Tech Stack

| Layer | Technology |
|-------|-----------|
| Server | Go, `net/http`, `coder/websocket`, `creack/pty` (Unix) / ConPTY (Windows), tmux (Unix), `tsnet`, SQLite (WAL + FTS5 + AES-256-GCM envelope encryption) |
| Web UI | React 19, Vite, TypeScript, Tailwind CSS, xterm.js |
| Agents | Claude / Codex / Grok / Gemini (OpenCode & Antigravity) / Custom API backends |
| Voice | Gemini TTS (Interactions API + Voice Design), xAI / Gemini Live STT |
| Backup | `restic` (S3-compatible endpoints & arbitrary repos) + `VACUUM INTO` SQLite staging |
| Notifications | Web Push (VAPID) |
| Network | Tailscale WireGuard P2P |

## Install

Recommended (latest release binary):

```bash
curl -fsSL https://raw.githubusercontent.com/loppo-llc/kojo/main/scripts/install.sh | sh
```

Optional env: `KOJO_VERSION=vX.Y.Z` to pin a tag, `KOJO_INSTALL_DIR=/path` to choose the install directory.

Alternative: download a platform asset from the [releases](https://github.com/loppo-llc/kojo/releases) page and put `kojo` on your `PATH`.

From source: see [Build](#build).

`go install ...@latest` does not work — the embedded web UI (`web/dist`) is not part of the Go module, so a bare `go install` builds a binary with no frontend.

### Updating

- `kojo update` — downloads the latest release for this platform, verifies checksums, and swaps the binary in place. Restart the daemon to run the new code.
- Web UI update banner — applies via `POST /api/v1/system/update` (download, swap, graceful restart).
- Peer auto-update — a peer that connects to a newer Hub of the same OS/arch downloads that Hub's binary, swaps, and restarts itself.
- Extension packages — checked against their remotes every 6 h (`git ls-remote`); Settings → Extensions shows an "Update available" badge and a per-package **Auto-update** toggle (off by default). Auto-update follows the installed tag/branch and never applies a commit that changes the requested capabilities or needs a newer kojo.
- Opt-outs: `--no-update-check` / `KOJO_NO_UPDATE_CHECK=1` (periodic GitHub check), `--no-peer-autoupdate` / `KOJO_NO_PEER_AUTOUPDATE=1` (peer binary pull), `KOJO_NO_EXT_UPDATE_CHECK=1` (periodic extension check and auto-update).

Details: [docs/self-update.md](docs/self-update.md).

## License

[MIT](LICENSE)
