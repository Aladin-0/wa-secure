<div align="center">

# wa-secure

**Give your AI your WhatsApp, without opening a door to it.**

A small WhatsApp MCP server for Claude Code, Antigravity, Cursor and any other MCP app.<br>
One program. No network port. All your AI sessions share one connection.

[![CI](https://github.com/Aladin-0/wa-secure/actions/workflows/ci.yml/badge.svg)](https://github.com/Aladin-0/wa-secure/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/Aladin-0/wa-secure)](https://github.com/Aladin-0/wa-secure/releases/latest)
[![License: GPL-3.0](https://img.shields.io/badge/license-GPL--3.0-blue)](LICENSE)

<img src="docs/demo.svg" width="820" alt="Example: you ask your AI to tell Maya you are ten minutes late. It finds the chat, sends the message through wa-secure, and shows her reply.">

</div>

## Why wa-secure

- **No network port.** Your AI app talks to it directly on your computer. Nothing listens on your network.
- **Your files stay yours.** The AI can only send files you put in one outbox folder.
- **Every session at once.** Use WhatsApp from several Claude sessions and other AI apps at the same time.
- **Hard to spam with.** 20 messages an hour and 100 a day by default, and every send is logged.
- **No wrong "Ravi".** Messages go to a number or an exact chat, never to a guessed name.
- **One program.** No Python, no Docker, no separate server to keep running.

## Set up in 3 steps

### 1. Install

Download it for Linux from the [latest release](https://github.com/Aladin-0/wa-secure/releases/latest), or use the terminal:

```sh
# Most PCs: linux-amd64. ARM computers: linux-arm64
NAME=linux-amd64

mkdir -p ~/.local/bin
curl -fsSL "https://github.com/Aladin-0/wa-secure/releases/latest/download/wa-secure-$NAME.tar.gz" | tar -xz -C ~/.local/bin wa-secure
```

<details>
<summary>On macOS, build it yourself. Or check the download</summary>

With [Go](https://go.dev/dl/) and a C compiler installed:

```sh
git clone https://github.com/Aladin-0/wa-secure && cd wa-secure
go build -trimpath -ldflags="-s -w" -o ~/.local/bin/wa-secure .
```

Releases are built by GitHub Actions from this source. To check a downloaded file:

```sh
gh attestation verify wa-secure-linux-amd64.tar.gz --repo Aladin-0/wa-secure
```

</details>

### 2. Link your WhatsApp

```sh
~/.local/bin/wa-secure login
```

On your phone, open **WhatsApp → Settings → Linked devices → Link a device** and scan the code.

Can't scan? Run `~/.local/bin/wa-secure login --phone 12025550123` with your own number and country code, and type the code it shows into your phone.

### 3. Connect your AI app

**Claude Code**

```sh
claude mcp add --scope user wa-secure -- ~/.local/bin/wa-secure serve
```

**Antigravity**, **Cursor** and **Claude Desktop**: add this to the app's MCP settings file, with your own full path.

```json
{
  "mcpServers": {
    "wa-secure": {
      "command": "/home/you/.local/bin/wa-secure",
      "args": ["serve"]
    }
  }
}
```

| App | Settings file |
|---|---|
| Antigravity | `~/.gemini/config/mcp_config.json` |
| Cursor | `~/.cursor/mcp.json` |
| Claude Desktop (macOS) | `~/Library/Application Support/Claude/claude_desktop_config.json` |

Any other app that runs MCP servers over stdio works the same way: the command is `wa-secure serve`.

Restart the app, then try: *"Show my latest WhatsApp chats."*

## What your AI can do

| Tool | What it does |
|---|---|
| `list_chats` | Find a chat by name or number |
| `list_messages` | Read or search messages |
| `send_message` | Send a text |
| `send_file` | Send a photo, video, audio file or document from the outbox |
| `download_media` | Save a photo, video, audio file or document from a chat |
| `whatsapp_status` | Check the connection |

## Compared with whatsapp-mcp

[lharries/whatsapp-mcp](https://github.com/lharries/whatsapp-mcp) is the best-known WhatsApp MCP server and made this idea popular. wa-secure is a new program with safer defaults. Checked against its code on 30 December 2026:

| | whatsapp-mcp | wa-secure |
|---|---|---|
| Network port | Port 8080 on all networks, no password | **None** |
| Files the AI can send | Any file your account can read | **Only files in the outbox** |
| Names of downloaded documents | Used as the sender wrote them | **Cleaned, and kept inside the media folder** |
| Saved media on a shared computer | Folders and files created readable by other users | **Only your account** |
| Send limits | None | **20 an hour, 100 a day (you can change them)** |
| Record of sent messages | None | **Every send is logged** |
| What you run | A Go program and a Python server | **One program** |
| WhatsApp library | March 2025 | **December 2026** |

## How it works

```mermaid
flowchart LR
  A[Claude Code session] --> H
  B[Another session] --> H
  C[Antigravity, Cursor, ...] --> H
  H["wa-secure<br>(one shared process)"] <--> W[WhatsApp]
  H <--> D[("Your computer<br>chats and login")]
```

The first session starts a shared background process, which holds the one WhatsApp connection. Sessions reach it through a private socket file that only your account can open. It starts again if it crashes, and stops about 45 seconds after your last session closes.

## Your data

- Everything stays in one folder on your computer: `~/.local/share/wa-secure` on Linux, `~/Library/Application Support/wa-secure` on macOS. There is no wa-secure server and no tracking.
- Chats are saved there as normal files that only your user account can open, so your AI can search them. Turn on disk encryption to protect them if your computer is lost.
- When your AI reads a chat, that text goes to the AI service you use. Keep your app's approval prompt on for sending.
- To stop, close your AI apps, wait a minute, run `wa-secure logout`, and delete the folder.

| Setting | Default | |
|---|---|---|
| `WA_DATA` | see above | Where the data is kept |
| `WA_SENDS_PER_HOUR` | `20` | Messages per hour |
| `WA_SENDS_PER_DAY` | `100` | Messages per day |

Put files you want to send in the `outbox` folder inside the data folder.

## Good to know

wa-secure is an independent, unofficial project, not connected with WhatsApp or Meta. It links the way WhatsApp Web does, using [whatsmeow](https://github.com/tulir/whatsmeow). It is made for personal use: WhatsApp can ban numbers that use unofficial apps or send in bulk.

It is built and tested on Linux. macOS should work when you build it yourself, but it has not been tested yet.

## Contributing

Ideas, bug reports and pull requests are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md), and report security problems [privately](SECURITY.md).

If wa-secure is useful to you, a ⭐ helps other people find it.

## License

[GPL-3.0](LICENSE)
