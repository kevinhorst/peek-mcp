[← peek-mcp](../README.md)

# Operations reference

Flags, environment variables, the control server, hot reload, the Claude Desktop bundle, and platform notes.

## Flags

```bash
peek-mcp start --port 4242 --depth 20
```

| Flag | Default | Description |
|------|---------|-------------|
| `--transport` | `http` | Transport: `http` or `stdio` |
| `--port` | `4242` | HTTP port (http transport only); also serves `GET /healthz` — a JSON identity probe (`version`, `claudeHome`, `codexHome`, `controlPort`, `ready`) for supervisors that need to tell instances apart; `ready` turns true once the initial session load completes |
| `--depth` | `20` | Turns kept in memory per session and per subagent. A request for more turns (`session_get` `n`, the API's `n`, the dashboard's "load older turns") re-reads that session's transcript — slower, but the memory stays bounded |
| `--claude-home` | `~/.claude` | Override Claude Code session root |
| `--codex-home` | `~/.codex` | Override Codex session root |
| `--cowork-home` | `~/Library/Application Support/Claude` (macOS), empty elsewhere | Claude Desktop Cowork data root; empty disables |
| `--log-level` | `info` | Log level: `debug`, `info`, `warn`, `error` |
| `--state-dir` | `~/.peek/state` | State directory for diff pins/snapshots and plan revisions (empty disables persistence) |
| `--state-retention-days` | `90` | Days to keep per-session state before GC removes it (0 disables) |
| `--watch-window-days` | `14` (http), `3` (stdio) | How far back peek ingests transcripts and watches directories for live activity (0 = everything). A stdio instance serves one session and defaults to 3 days unless the flag or `PEEK_WATCH_WINDOW_DAYS` is set. macOS holds one fd per watched directory and file, so cold projects outside the window are neither read nor watched; a cold project turning active is picked up within 5 minutes, and a directory that aged out of the window is unwatched at the same rescan. Directories named `tool-results` are never watched |
| `--cache-keepalive-sec` | `0` (http), `3600` (stdio) | Seconds an instance stays loaded after its last tool call. At zero it goes cold: it closes its file watchers, writes its session store to `instances/<id>.store` in the state dir and frees the memory; the next tool call loads the store back and reads only what changed. `0` keeps the instance loaded from start, as before. Only tool calls count — the dashboard of a cold instance lists no sessions |
| `--memory-limit-mb` | `0` | Memory peek may use, in MB. Above it peek drops buffered turns, the least recently active session's first, until it fits; a request for dropped turns re-reads the transcript. Titles, events, usage, plans and the turn in progress always stay, so a limit below what those need is not reached: peek logs one warning with the size it needs and goes on with no turns buffered. The initial load can pass the limit for a moment. `0` sets no limit |
| `--snapshot-retention-days` | `14` | Days to keep diff snapshots before GC removes them; session dirs and plans follow `--state-retention-days` (0 disables) |
| `--control-port` | `42442` | Control server start port (dashboard + JSON API + SSE); the default walks up to `42499` if taken, an explicitly set port (flag or `PEEK_CONTROL_PORT`) binds exactly or fails; `0` disables |
| `--control-token` | — | Optional bearer token protecting the control server |
| `--back-link` | — | URL of an external dashboard the control server nav links back to (empty hides the link) |

Diffs are computed only when asked for (`session_get` `diff`/`uncommitted_diff`, the diff API, the dashboard's diff panels). The only git peek runs on its own is pinning a session's diff base: once, at the first turn of a session active within the last hour, a few read-only calls (`symbolic-ref`, `reflog`, `merge-base`) fix the merge-base SHA, so a branch that lands before the first diff request still shows its committed work. Output is capped at 5 MB, and git runs with `diff.autoRefreshIndex=false` so peek never rewrites a repository's index or takes `index.lock`. The last non-empty merge-base diff is kept in the state dir and served once the working tree is gone.

The Go runtime runs with `GOGC=50`, so an instance's memory tracks its live heap; set `GOGC` in the environment to choose your own. To cap the memory use `--memory-limit-mb`, not Go's `GOMEMLIMIT`: peek answers its own cap by dropping turns it can re-read, while a `GOMEMLIMIT` below what is in use makes the garbage collector run nonstop.

## Environment variables

Every flag has a corresponding environment variable that is used when the flag is not explicitly set. This is useful for the Claude Desktop `.mcpb` bundle where flags cannot be changed at runtime.

| Variable | Flag |
|----------|------|
| `PEEK_TRANSPORT` | `--transport` |
| `PEEK_PORT` | `--port` |
| `PEEK_DEPTH` | `--depth` |
| `PEEK_CLAUDE_HOME` | `--claude-home` |
| `PEEK_CODEX_HOME` | `--codex-home` |
| `PEEK_COWORK_HOME` | `--cowork-home` |
| `PEEK_STATE_DIR` | `--state-dir` |
| `PEEK_STATE_RETENTION_DAYS` | `--state-retention-days` |
| `PEEK_WATCH_WINDOW_DAYS` | `--watch-window-days` |
| `PEEK_CACHE_KEEPALIVE_SEC` | `--cache-keepalive-sec` |
| `PEEK_MEMORY_LIMIT_MB` | `--memory-limit-mb` |
| `PEEK_SNAPSHOT_RETENTION_DAYS` | `--snapshot-retention-days` |
| `PEEK_CONTROL_PORT` | `--control-port` |
| `PEEK_CONTROL_TOKEN` | `--control-token` |
| `PEEK_BACK_LINK` | `--back-link` |
| `PEEK_LOG_LEVEL` | `--log-level` |

## Config file

A global config file at `~/.peek/config.json` is shared by every peek instance and read once at startup. Precedence: explicit flag > `PEEK_*` environment variable > config file > default. Only the safe tuning keys are persistable: `back_link`, `depth`, `state_retention_days`, `snapshot_retention_days`, `log_level`; keys from older versions (`poll_interval`, `poll_window`, `diff_cache_sessions`) are ignored. The file is written by the dashboard's config editor (`/stats` page, `POST /api/config/{key}`); edits apply on the next restart — http-transport instances can restart from the dashboard, stdio instances are restarted by their MCP client. Keys pinned by a flag or environment variable show an "overridden" badge in the editor and win over the file after restart.

## Control server (dashboard + JSON API)

```bash
peek-mcp start --control-port 42442
```

Serves a live dashboard on `http://127.0.0.1:42442/` in both transports — session list, turns (tabbed per subagent when a session spawned any, assistant thinking shown dimmed with an on/off toggle), plan, diffs, per-session usage (tokens, cost, session/idle time, skills, subagents, touched files) and events update as agents work; Claude sessions also show the project's auto-memory. A `/stats` page shows server uptime, config snapshot, state-directory size, and per-tool invocation counts. `/api/stats` lists every instance with its `state` (`cold`, `warming`, `warm`). If the default start port is taken (e.g. another harness already bound it), the server walks up to `42499` and binds the first free port, logging the chosen address; it fails only when the whole range is exhausted. An explicitly set `--control-port` (or `PEEK_CONTROL_PORT`) never walks — it binds exactly that port or exits with an error, so a multi-instance setup (e.g. one peek per macOS user profile) keeps deterministic per-instance ports. The same data is scriptable as JSON:

```bash
curl -s http://127.0.0.1:42442/api/sessions | jq
curl -s "http://127.0.0.1:42442/api/sessions/<id>/diff?size=0" | jq -r .diff
curl -s "http://127.0.0.1:42442/api/sessions/<id>/events" | jq
curl -s "http://127.0.0.1:42442/api/sessions/<id>/subagents" | jq
curl -s http://127.0.0.1:42442/api/stats | jq
curl -N http://127.0.0.1:42442/api/events
```

The server binds to loopback only, rejects non-local `Host` headers, and sends no CORS headers. With `--control-token <t>`, requests need `Authorization: Bearer <t>` — or open `http://127.0.0.1:42442/?token=<t>` once in the browser to set a session cookie. Everything is read-only except `POST /api/restart` (http transport only), which re-execs the server in place.

## Telemetry

peek-mcp can ingest Claude Code's OpenTelemetry export to enrich `session_events` with true active time, session cost, and permission decisions. The control server exposes an OTLP receiver at `POST /otlp/v1/metrics` and `POST /otlp/v1/logs` (protocol `http/json` only). Metrics: `claude_code.active_time.total` and `claude_code.cost.usage` are folded per `session.id`. Logs: `claude_code.tool_decision` events are folded into per-session permission stats. Telemetry attributes denials; the transcript is the denial ledger ([session_events](tools.md#session_events)): Claude Code emits no decision event for an approval prompt that is never answered, nor for file-path deny rules, so those appear as `unattributed` or are absent. The per-source counters are `config_denied` (settings deny rules, safety checks, the working-directory fence, `dontAsk` mode, the auto-mode classifier), `hook_denied` (PreToolUse hooks), `rejected` (the user at a prompt), `aborted`. Allows split the same way: `auto_allowed` (settings, including `bypassPermissions`), `hook_allowed`, `prompted_once`, `prompted_always`. `requests` lists every denial and every prompted decision with its tool — up to 2000 per session, the first ones kept; the counters stay exact beyond that. The matching `claude_code.tool_result` event supplies the command (requires `OTEL_LOG_TOOL_DETAILS=1`). Everything else is ignored. Folded stats are persisted per session to the state dir (`telemetry.json`) and restored when a session's next decision arrives after a peek restart; decisions exported while peek was down are lost.

`peek-mcp setup` (Claude Code choice) offers a telemetry step — one yes/no question — that writes the export config into `~/.claude/settings.json`:

```json
{
  "env": {
    "CLAUDE_CODE_ENABLE_TELEMETRY": "1",
    "OTEL_METRICS_EXPORTER": "otlp",
    "OTEL_LOGS_EXPORTER": "otlp",
    "OTEL_LOG_TOOL_DETAILS": "1",
    "OTEL_EXPORTER_OTLP_PROTOCOL": "http/json",
    "OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:42442/otlp",
    "OTEL_METRIC_EXPORT_INTERVAL": "10000",
    "OTEL_LOGS_EXPORT_INTERVAL": "5000"
  }
}
```

The endpoint base must match the control server port (`--control-port`, default 42442); `setup --control-port <p>` writes a different port into the endpoint for instances that run on a non-default control port. Claude Code appends `/v1/metrics` and `/v1/logs` per the OTLP spec. When the control server is disabled in setup, the step just reports that telemetry stays disabled.

peek detects whether this export is configured: at startup, on the `/stats` page, and in the `session_events` `time.telemetry` block, the status reads `receiving` (metrics arrived for the session), `configured` (settings.json points at the actually bound control port with `http/json`), `misconfigured` (enabled but wrong endpoint/protocol/port — the detail says what was expected), or `not_configured` (no telemetry env in settings.json — it may still be enabled via shell env, which peek cannot see). The check compares against the port the server actually bound after any port walk.

## Session index

Transcripts are parsed for the watch window only (`--watch-window-days`, 3 days for stdio). The session index answers further back without them: one summary per Claude session — title, cwd, times, the main agent's token usage, and every skill run with its main-agent and per-agent-type cost — in `<state dir>/claude/<session>/meta.json`, covering 14 days. `skill_runs` reads only these files.

- **Live sessions:** a warm instance writes the summary of every session it holds that changed, once its initial load completes, on each `skill_runs` call and when it goes cold.
- **Older sessions:** after the initial load, one instance per machine (lock file `<state dir>/index.lock`, taken over after 30 minutes) parses each transcript of the last 14 days that is outside the store and whose summary is missing or was built from a different file size or modification time — the parent transcript and everything under its `subagents/` dir, into a throwaway store — and writes its summary. A transcript is parsed once; an unchanged one is only stat-ed again.
- Summaries follow `--state-retention-days` like the rest of the state dir.

## Hot reload (live diff)

To keep Claude Code grounded in your current work as you edit — a "hot reload" — a `UserPromptSubmit` hook injects the repo's `git diff HEAD` into context on every prompt. The hook runs git itself, capped at 5 MB and without touching the index — no peek binary on `PATH`, no server call, no running instance — so it works under both the HTTP and `.mcpb` deployments. Earlier versions had peek write the diff to `<gitDir>/peek-diff` for a hook to `cat`; peek no longer writes that file, so replace the old hook.

Merge `hooks/settings.snippet.json` into your project `.claude/settings.json`:

```json
{
  "hooks": {
    "UserPromptSubmit": [
      { "hooks": [ { "type": "command", "command": "git -c diff.autoRefreshIndex=false diff --no-ext-diff HEAD 2>/dev/null | head -c 5242880" } ] }
    ]
  }
}
```

On Windows the hook works unchanged: Claude Code on Windows requires Git for Windows and runs hooks through its bash.

## Installing in Claude Desktop (.mcpb)

For one-click install on macOS — useful for distributing peek-mcp inside an organisation — peek-mcp ships as an [MCP Bundle](https://github.com/modelcontextprotocol/mcpb). The bundle is a self-contained `.mcpb` file with a universal (arm64 + amd64) macOS binary inside.

Build the bundle (requires macOS, since it uses `lipo` to fuse architectures):

```bash
make build-mcpb
# → dist/peek-mcp.mcpb
```

Install:

1. Open Claude Desktop → **Settings → Extensions**.
2. Click **Advanced settings**, find the **Extension Developer** section, click **Install Extension…**.
3. Pick `dist/peek-mcp.mcpb` and follow the prompts. The configuration UI exposes ring-buffer depth, the Claude / Codex session roots, and the diff target branch.

When launched this way, Claude Desktop runs `peek-mcp start --transport=stdio` directly — no HTTP server, no port to manage.

If macOS Gatekeeper quarantines the unsigned binary on first run:

```bash
xattr -dr com.apple.quarantine ~/Library/Application\ Support/Claude/Extensions/peek-mcp
```

## Windows

Download and run [peek-mcp-setup.exe](https://github.com/kevinhorst/peek-mcp/releases/latest)
— a wizard that installs the binary, configures Claude Code and/or Codex CLI, lets you
enable or disable the control server dashboard (default on), and optionally adds
peek-mcp to your PATH. The finish page starts peek-mcp (a console window stays open)
and opens the dashboard. Uninstalling removes the binary but leaves your agent
configs untouched.

For a manual install, download `peek-mcp-windows-amd64.exe` (or `-arm64.exe`) from the
[latest release](https://github.com/kevinhorst/peek-mcp/releases/latest),
rename it to `peek-mcp.exe`, and place it on your `PATH`.

The binary is unsigned; on first run SmartScreen may warn. Choose
**More info → Run anyway**, or unblock it in PowerShell:

```powershell
Unblock-File peek-mcp.exe
```

## Limitations

- The `diff` and `uncommitted_diff` sections of `session_get` require a local `git` binary (≥ 2.30, for `git diff --merge-base`) in `PATH` and run in the session's working directory. They produce no output if the directory is not a git repository.
- Codex CLI sessions do not currently expose token usage metadata.
- The stdio transport is intended for Claude Desktop use via `.mcpb`. Running it manually requires the client to manage the process lifecycle.

## Requirements

- Go 1.26+
- macOS, Linux, or Windows
- Claude Code and/or Codex CLI installed (peek-mcp reads their output; it does not depend on them at runtime)
