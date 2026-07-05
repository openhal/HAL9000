# HAL 9000 Daemon Architecture

## Overview

Split HAL 9000 from a single monolithic TUI binary into a daemon/client architecture. The daemon (`hal9000d`) runs persistently as a background service, owns all state, manages workers, and shows a macOS menu bar icon. The TUI client (`hal9000`) connects to the daemon over a unix socket and serves as a pure display/input layer. Multiple TUI clients can connect simultaneously.

## Goals

- Workers keep running when the terminal is closed
- HAL is always-on — starts on boot via launchd, lives in the menu bar
- macOS notifications for pending questions when no TUI is open
- Multiple TUI sessions can connect to the same daemon
- Clean code separation for future extensibility

## Binary Split

### `hal9000d` — Daemon

Persistent background process. Owns all state and logic:

- HAL conversation (Claude CLI interaction, session management)
- Orchestrator (worker lifecycle, Claude worker instances, manager question flow)
- Memory system (topic-based storage, RAG/TF-IDF vector search)
- Project specs (loading, saving, building master spec)
- Session persistence (periodic save to `session.json` for crash recovery)
- Voice synthesis (Piper TTS / macOS `say` fallback)
- Repo scanner
- Socket server (accepts TUI client connections)
- Menu bar icon via `systray` (macOS)
- macOS notifications via `osascript`
- Signal handling (SIGTERM/SIGINT for graceful shutdown)

### `hal9000` — TUI Client

Thin Bubble Tea rendering layer. No state of its own beyond rendering:

- Connects to daemon's unix socket on startup
- If daemon not running, auto-starts `hal9000d` as a subprocess
- Receives full state sync on connect, then incremental updates
- Parses user input into protocol messages sent to daemon
- Renders: 3D eye animation, chat messages, worker panel, picker UI, input area
- On quit (`Ctrl+Q`), disconnects cleanly — daemon keeps running

## Data Directory

The daemon uses a fixed data directory: `~/.config/hal9000/data/`. This replaces the current behavior of using `os.Getwd()` as `baseDir`, which is undefined when running as a launchd daemon.

```
~/.config/hal9000/
├── hal9000.sock           # unix socket
├── hal9000d.log           # daemon log output
├── voice/                 # Piper TTS downloads (existing)
└── data/
    ├── specs/             # project specifications
    ├── memory/            # per-project topic-based memory
    ├── vectors/           # TF-IDF index
    └── session.json       # session persistence
```

The `hal9000d` binary accepts `--data-dir` to override this default. The `hal9000d install` command bakes the data directory path into the launchd plist.

## Repository Structure

```
HAL-9000/
├── cmd/
│   ├── hal9000d/              # daemon entry point
│   │   └── main.go
│   └── hal9000/               # TUI client entry point
│       └── main.go
├── internal/
│   ├── daemon/                # socket server, client management, menu bar, notifications
│   │   ├── server.go          # unix socket listener, client broadcast
│   │   ├── menubar.go         # systray menu bar icon + dropdown
│   │   └── notify.go          # macOS notifications
│   ├── client/                # TUI client, socket connection, input parsing
│   │   ├── connection.go      # socket connect, auto-start daemon, read/write
│   │   ├── model.go           # Bubble Tea model (rendering state + daemon state mirror)
│   │   ├── view.go            # View rendering (moved from current view.go)
│   │   └── commands.go        # slash command parsing, translates input to protocol messages
│   ├── protocol/              # shared message types & JSON wire format
│   │   └── messages.go        # all message type definitions
│   ├── orchestrator/          # worker management
│   │   └── orchestrator.go    # from current orchestrator.go
│   ├── hal/                   # HAL conversation logic
│   │   └── conversation.go    # from current hal.go
│   ├── memory/                # memory + RAG
│   │   ├── memory.go          # from current memory.go
│   │   └── rag.go             # from current rag.go
│   ├── scanner/               # repo scanning
│   │   └── scanner.go         # from current scanner.go
│   ├── voice/                 # TTS
│   │   └── voice.go           # from current voice.go
│   ├── session/               # session persistence
│   │   └── session.go         # from current session.go
│   ├── renderer/              # 3D eye rendering
│   │   └── eye.go             # from current renderer.go
│   └── config/                # shared constants, paths, prompts
│       └── config.go          # from current config.go
├── assets/
│   └── hal9000taskbar.png     # menu bar icon (480x480 RGBA PNG)
├── docs/
└── go.mod
```

Existing code (~4500 lines) is reorganized into packages, not rewritten. Core logic stays the same. The main change is replacing in-process Bubble Tea channels with socket-based communication at the daemon/client boundary.

## Wire Protocol

Communication over `~/.config/hal9000/hal9000.sock` using newline-delimited JSON. Each message has a `type` field and an integer `protocol` version field for compatibility checks.

### Client → Daemon

```json
{"type": "subscribe", "protocol": 1}
{"type": "unsubscribe"}
{"type": "send_message", "text": "build a REST API for..."}
{"type": "command", "name": "<command>", "arg": "<argument>"}
{"type": "answer_question", "worker": "cool-api", "answer": "Option A"}
{"type": "start_build"}
{"type": "interrupt"}
{"type": "request_worker_log", "worker": "cool-api"}
```

The `command` message is a generic envelope for all slash commands. The daemon handles all command logic. Supported `name` values and their daemon-side behavior:

| Command | Daemon behavior |
|---|---|
| `scan` | Scans repo at `arg` path, sends analysis to HAL, saves memory |
| `discontinue` | Removes spec, workers, and memory for project `arg` |
| `inspect` | Daemon starts streaming `worker_output` for the named worker to this client |
| `inspect_stop` | Daemon stops streaming worker output to this client |
| `search` | Runs RAG search for `arg`, returns results via `system_message` |
| `memory` | Lists topics for project `arg`, returns via `system_message` |
| `forget` | Deletes memory for `arg` (with confirmation flow managed by daemon) |
| `model` | If `arg` is set, changes model directly. If empty, daemon sends `model_picker` message with current settings |
| `new` | Resets HAL conversation, clears chat, sends fresh `state_sync` |
| `clear` | Clears chat messages, sends fresh `state_sync` |
| `questions` | Daemon sends `pending_questions` message with full queue |
| `commands` | Client handles locally (just displays help text, no daemon round-trip needed) |

### Daemon → Client

```json
{"type": "state_sync", "protocol": 1, ...}
{"type": "hal_response", "text": "...", "spec_text": "...", "start_build": false}
{"type": "hal_thinking", "thinking": true}
{"type": "worker_status", "name": "cool-api", "status": "running", "activity": "Creating schema..."}
{"type": "worker_output", "name": "cool-api", "text": "..."}
{"type": "worker_question", "name": "cool-api", "text": "...", "options": [...]}
{"type": "question_resolved", "worker": "cool-api"}
{"type": "pending_questions", "current": {...}, "queued": [...], "total": 3}
{"type": "system_message", "text": "Saved spec: cool-api -> ..."}
{"type": "model_picker", "models": [...], "efforts": [...], "current_model": "...", "current_effort": "..."}
{"type": "confirm_prompt", "action": "forget:cool-api", "text": "Delete all memory for 'cool-api'? Type 'yes' to confirm."}
{"type": "error", "text": "claude: connection failed"}
```

### `state_sync` Payload

Sent on client `subscribe`. Contains full daemon state:

```json
{
  "type": "state_sync",
  "protocol": 1,
  "messages": [{"role": "hal", "name": "", "text": "...", "options": null}, ...],
  "workers": {
    "cool-api": {
      "status": "running",
      "activity": "Creating database schema...",
      "session_id": "...",
      "is_audit": false,
      "parent_name": "",
      "err_msg": ""
    }
  },
  "specs": [{"name": "cool-api", "description": "...", "repo_path": "/path/to/repo"}],
  "pending_questions": {
    "current": {"name": "cool-api", "text": "...", "options": [...]},
    "queued": [...]
  },
  "hal_thinking": false,
  "build_started": true,
  "model": "claude-opus-4-6",
  "effort": "high"
}
```

### Connection Flow

1. Client connects to unix socket
2. Client sends `{"type": "subscribe", "protocol": 1}`
3. Daemon checks protocol version — if incompatible, sends `{"type": "error", "text": "protocol version mismatch: daemon=1, client=2"}` and closes
4. Daemon responds with `{"type": "state_sync", ...}` containing full current state
5. Daemon pushes incremental updates as events occur
6. Client sends commands/messages as user interacts
7. On TUI quit: client sends `{"type": "unsubscribe"}`, closes socket

### Worker Output Streaming

Worker output is not broadcast to all clients by default (it would flood). Instead:

1. Client sends `{"type": "command", "name": "inspect", "arg": "cool-api"}`
2. Daemon starts streaming `worker_output` messages for that worker to this specific client
3. Client sends `{"type": "command", "name": "inspect_stop"}` or disconnects — streaming stops
4. Multiple clients can inspect different (or the same) workers independently

### HAL Response Processing

When the daemon receives a HAL response from the Claude CLI, it processes all side effects internally:

1. Extracts and strips voice tags → speaks via voice synthesis
2. Extracts memory tags → saves to memory files, sends `system_message` ("Saved cool-api/architecture to memory.")
3. Extracts portfolio tags → updates portfolio, sends `system_message`
4. Extracts search tags → runs RAG search, feeds results back to HAL conversation (search loop)
5. Extracts discontinue tags → removes project, sends `system_message`
6. Extracts spec → saves spec file, sends `system_message`
7. Cleans display text via `cleanDisplayText()`
8. Sends `hal_response` to all clients with the cleaned text, plus `spec_text` and `start_build` flags
9. Rebuilds RAG index async if memory changed

The client receives only the clean display text and metadata. All side-effect notifications arrive as separate `system_message` events.

## Daemon Internals

Three concurrent loops plus signal handling:

### 1. Socket Server

Listens on unix socket. Each client connection gets a goroutine for reading commands and writing updates. A `clients` map (protected by mutex) tracks all connected TUI sessions. Events are broadcast to all clients via a `broadcast(msg)` function that serializes JSON and writes to each client connection.

### 2. Orchestrator

Same worker management as today. Spawns Claude Code instances with `--permission-mode auto`. Handles the manager question flow (manager tries to answer, escalates to user if needed). Instead of sending to Bubble Tea channels, it calls `broadcast()` to push events to connected TUI clients.

The manager rewrites answers as clear, actionable directives before sending them back to workers (not raw discussion text).

### 3. Menu Bar (main goroutine)

macOS requires UI on the main thread, so `systray` runs on the main goroutine.

**Icon:** `hal9000taskbar.png` from assets, resized to 44x44 pixels (22pt retina) at startup.

**Dropdown menu:**
- Worker statuses — one item per worker: icon + name + status (e.g., "▶ cool-api — running"). Updated live.
- Separator
- "N questions pending" — shown only when questions exist. Informational (not clickable).
- Separator
- "Stop HAL" — graceful shutdown: saves session, cancels workers, exits.

**Badge dot:** When questions are pending and no TUI client is connected, the icon swaps to a variant with a colored dot overlay (composited in memory at startup). Swaps back when a TUI connects or questions are resolved.

### 4. Signal Handling

The daemon registers handlers for SIGTERM and SIGINT via `signal.Notify`. On receiving either signal (from `launchctl unload`, `hal9000d stop`, or Ctrl+C if running in foreground), it triggers the same graceful shutdown path as the "Stop HAL" menu action: save session, cancel all workers, remove socket file, exit.

## Voice Synthesis

The daemon owns voice synthesis. Behavior with multiple/zero TUI clients:

- **One or more TUI clients connected:** Daemon speaks at most once per event (HAL response, question arrival, etc.), regardless of how many clients are connected. Same as current behavior.
- **No TUI clients connected:** Daemon does NOT speak. Notifications are sent via macOS notification center instead. Speaking to an empty room is pointless — notifications are the appropriate channel when the user is away.

Voice is triggered by the daemon's event handlers, not by client requests. The client never sends "speak this" messages.

## Notifications

Sent via `osascript -e 'display notification "..." with title "HAL 9000"'`.

Triggered when:
- A worker question gets escalated to the user (manager couldn't answer)
- A worker completes or fails

Only sent when no TUI client is connected — no point notifying if the user is already looking at the terminal.

## TUI Client Model

The client's Bubble Tea `model` struct contains:

**Rendering state (client-only):**
- Terminal width/height
- Textarea (input)
- Chat scroll position
- Picker state (active, cursor, options)
- Thinking animation frame
- Eye animation start time, last HAL spoke time
- Confirmation/quit pending timers
- Currently inspecting worker name

**Mirrored daemon state (from `state_sync` + incremental updates):**
- Chat messages
- Worker statuses + last activity strings + audit/error metadata
- Project specs (name, description, repo path)
- Pending questions (current + queued)
- HAL thinking flag
- Build started flag
- Current model and effort settings

**Connection:**
- Socket connection to daemon
- Reader goroutine that receives daemon messages and converts to Bubble Tea `Msg` types

Input handling: the client parses slash commands locally (via `commands.go` in `internal/client/`) and translates them into protocol messages. `/commands` is handled purely client-side (just displays help text). All other commands are sent to the daemon as `{"type": "command", ...}` messages. Free-text input is sent as `{"type": "send_message", ...}`.

## Stale Socket Handling

On daemon startup:
1. Check if `~/.config/hal9000/hal9000.sock` already exists
2. Attempt to connect to it — if a daemon is already running, print an error and exit
3. If connection is refused (stale file from crash), remove the socket file and proceed

On TUI client startup:
1. Attempt to connect to the socket
2. If socket file doesn't exist or connection is refused, auto-start `hal9000d` as a subprocess
3. Wait up to 5 seconds for socket to appear, polling every 100ms
4. If socket still not available, print an error and exit

## Install / Uninstall (launchd)

### `hal9000d install`

Creates `~/Library/LaunchAgents/com.hal9000.daemon.plist`. All paths in the plist are resolved to absolute paths at install time (launchd does not expand `~`):

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://plist.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.hal9000.daemon</string>
    <key>ProgramArguments</key>
    <array>
        <string>/absolute/path/to/hal9000d</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardOutPath</key>
    <string>/Users/username/.config/hal9000/hal9000d.log</string>
    <key>StandardErrorPath</key>
    <string>/Users/username/.config/hal9000/hal9000d.log</string>
</dict>
</plist>
```

After writing the plist, runs `launchctl load` to start immediately.

### `hal9000d uninstall`

Runs `launchctl unload`, deletes the plist file. The daemon stops.

### `hal9000d stop`

Connects to the daemon's unix socket and sends a shutdown command. Alternatively, finds the daemon PID and sends SIGTERM. Graceful shutdown: save session, cancel workers, remove socket file, exit.

## Migration Path

The existing monolithic code maps cleanly to the new packages:

| Current file | New package | Notes |
|---|---|---|
| `config.go` | `internal/config/` | Shared constants, paths, prompts. `baseDir` replaced with fixed data dir. |
| `hal.go` | `internal/hal/` | HAL conversation + spec management |
| `orchestrator.go` | `internal/orchestrator/` | Worker lifecycle, manager flow. Channels replaced with broadcast callback. |
| `memory.go` | `internal/memory/` | Topic memory, tag extraction |
| `rag.go` | `internal/memory/` | TF-IDF vector search |
| `scanner.go` | `internal/scanner/` | Repo analysis |
| `voice.go` | `internal/voice/` | Piper TTS |
| `session.go` | `internal/session/` | Session persistence |
| `renderer.go` | `internal/renderer/` | 3D eye rendering (client only) |
| `model.go` | `internal/client/` | Bubble Tea model (slimmed down, state mirrored from daemon) |
| `view.go` | `internal/client/` | View rendering (client only) |
| `commands.go` | `internal/client/` | Slash command parsing, translates input to protocol messages |
| `main.go` | `cmd/hal9000/` + `cmd/hal9000d/` | Split into two entry points |

New code:
- `internal/daemon/` — socket server, client management, menu bar, notifications, command execution
- `internal/client/connection.go` — socket client, auto-start daemon, message reader goroutine
- `internal/protocol/messages.go` — wire format message type definitions (shared by daemon and client)

## Dependencies

Existing:
- `charm.land/bubbletea/v2` — TUI framework (client only)
- `charm.land/bubbles/v2` — UI components (client only)

New:
- `github.com/getlantern/systray` — macOS menu bar (daemon only)

No other new dependencies needed. Notifications use `osascript` (built into macOS). launchd management uses `launchctl` (built into macOS). Socket communication uses Go standard library (`net`).
