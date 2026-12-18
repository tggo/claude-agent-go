# CLAUDE.md — claude-agent-go

A Go SDK that drives the **Claude Code CLI** (`claude`) as a subprocess: a thin,
typed client around the binary, plus an interactive session client, in-process
Go tools, permission/hook callbacks, and inline subagents.

Module: `github.com/tggo/claude-agent-go` · Go 1.27.

## What this is (and isn't)

- It is a **client around the `claude` binary** — it builds CLI argv, streams the
  prompt over stdin, and parses `--output-format json`/`stream-json` back into
  typed Go structs. Same architecture as the Python `claude-agent-sdk`.
- It does **not** reimplement the agent loop, context management, or model
  calls — those live inside the CLI.
- It is **infrastructure-free**: no orchestration framework, no VCS auth, no
  third-party logger baked in. Those are the caller's job and attach via seams
  (a `ProgressFunc` callback, a stdlib `*slog.Logger`).

## Package map

| Package | Responsibility |
|---|---|
| `claudecli` | Output types + parsers: `ParseOutput`, `ParseStreamLine`, `ExtractTextFromStream`, typed content blocks, partial-stream deltas, `TaskEvent` (`StreamEvent.Task()`, `AgentID`: sub-agents and background tasks, `task.go`), `CheckInvariants` (tool_use/result pairing, one result, one session), `AuthFailure`/`AuthError` (401/403 `api_retry`). No deps. |
| `runner` | One-shot execution: `Run` (`--print`), `RunJSON`, `RunStream` (+ `ProgressFunc`), retries with `Resume`, plugins (`SpendCap`), `WithToolLockdown` (MCP-only tools: `--tools ""` + `--strict-mcp-config` + `mcp__<srv>__*`), `Effective(Input)`, `Preflight`/`WithPreflight`. Process-group teardown on cancel/timeout. A 401/403 `api_retry` ends `RunStream` (and `client.Query`) at once with `claudecli.AuthError`; `Run`/`RunJSON` get no such event, so cap the CLI's own retries with `WithAPIRetries(n)` (`CLAUDE_CODE_MAX_RETRIES`; 0 in tests/CI); `RunJSON` maps a 401/403 result to `AuthError`. `WithMinimal` (`--bare --strict-mcp-config --exclude-dynamic-system-prompt-sections`): ~1.8k-token prefix that the prompt cache reuses across launches; only Bash/Edit/Read, auth only by `ANTHROPIC_API_KEY`. |
| `client` | Interactive multi-turn session over bidirectional stream-json: `New`/`Query`/`Send`/`Interrupt`/`Close`, `SessionID`/`Resume`/`ForkSession`, plus the control protocol: `can_use_tool` callbacks, hooks, inline agents, skills allowlist, `OnAskUser`. `events.go`: `Config.OnEvent` gets every `Event` of the process's life (sent, stream lines, permission asked/settled, exited); `Send` is non-blocking; turn boundaries come from the CLI's echo of each message (`--replay-user-messages` → `EventAccepted`, `Steer` = folded into the running turn), and `Busy`/`Query` count by it (without echoes they fall back to write→result). `input.go`: `SendParts` (text, images, `@file` references; `MaxImageBytes`/`MaxImages`/`MaxMessageBytes`, `ImageTypes`; a refused part is an `*InputError`, nothing is sent). Sub-agents: `Tasks`/`Active`/`StopTask` (client.go `account` tracks `task_*` lines; `ownTurnDue` keeps `Busy` from a task's end to the CLI's own turn, not after an `Interrupt`); Session stop/idle use `Active`. `callbacks.go`: `ApprovalTimeout` (+`NoTimeout`) for CanUseTool/OnAskUser, a timeout is a deny, `PermissionContext.AgentID`; `control_cancel_request` cancels a callback. `session.go`: `Session` = a conversation across processes (start on demand, restart with `--resume` after a crash or `IdleTimeout`, `Release`/`Reacquire` hand-over, `History`); `lock.go`: per-session lock file next to the transcript (`LockSession`, `HeldError`, `ProjectDir`), flock on Unix. |
| `host` | Many long-lived sessions for a chat host, provider-neutral (AGENT-21, built in steps). `event.go`: the neutral `Event` (JSON round-trip; kinds sent/accepted/text/tool_use/tool_result/turn_end/approval/approval_done/started/stopped/exited/other, `Raw` = the provider's line). `eventlog.go`: `EventLog` numbers events (`Seq`), keeps the newest by count and size, `Since`/`Follow(ctx, afterSeq)` replay then stream live; a cursor older than the log is a `*GapError` (`ErrGap`); a follower that falls behind gets its channel closed; `ResumeAt` keeps seqs unique across a host restart. `host.go`: `Host` = many sessions by id from an `Opener(Spec)` (`Spec` is plain JSON: id, workdir, model, permission mode, transport, options), `MaxLive` cap (stops the least recently active non-busy session, else `ErrTooManyLive`), `IdleAfter` eviction, `Shutdown` stops every agent in parallel and keeps the sessions; with `Config.Registry` (`registry.go`: one `<id>.json` `Record` per session, temp+rename writes, `Load` reports a corrupt file and goes on) `New` reopens every recorded session (`Spec.Existing` → resume, event seqs continue via `ResumeAt`), `LoadErrors` lists what failed. A watcher per session saves the record when an approval opens/settles, a turn ends or the agent exits (so a crash keeps it); approvals pending at shutdown/crash are closed on the next start as `cancelled` with `RestartReason` (never allowed). Costs come from `Session.SpentUSD` (not from the lossy event log) plus what the registry kept (`Info.SpentUSD`, `Record.SpentUSD`) and feed `Config.Budget` (`budget.Tracker`); eviction never stops a session while an operation runs on it (per-entry `opMu`); `Spec.MaxCostUSD` / `SetMaxCost` and an exceeded Budget refuse new turns with `*SpendCapError` (`ErrSpendCap`), never stop a running one. `claudehost` turns the CLI's process-cumulative `total_cost_usd` into the turn's own cost and adds tokens. `worktree.go`: `Spec.Worktree` → Create checks out a git worktree on a new branch as the WorkDir (`Config.WorktreeDir`, default `<repo>-sessions`); Remove deletes it only when it holds no changes and no commits of its own, else `*WorktreeKeptError`. `ErrUnsupported`/`UnsupportedError`: a transport cannot do what the host needs; `claudehost.Open` refuses a transport without Resume (`AllowNoResume`) and locks next to the transcript by default (`NoLock`). `input.go`: `Part` (text, `Image`, file reference; JSON), `InputError`/`ErrInvalidInput`, `Host.SendParts`. `session.go`: the `Session` interface a host drives (Send, SendParts, Events, Interrupt, SetModel/SetPermissionMode/Compact, Tasks/StopTask, Approve/Pending, Stop, Release/Reacquire, State, Close); sub-agents: `EventTask` + `Task`, `Event.Agent`, `Approval.AgentID`, busy while a task runs (no eviction), `Host.StopTask`, `Info.Tasks`; `Host.SetModel`/`SetPermissionMode` also record the change in the Spec, `State` (idle/live/busy/released/held/failed/closed), `Decision`, `ErrUnknownApproval`, `ErrHeld`. `approvals.go`: `Approvals` (Wait with an `opened` hook that publishes the approval, Answer, List). `host/claudehost`: `Open(Config)` adapts `client.Session` (owns CanUseTool, ApprovalTimeout default NoTimeout, approval id = control request id; `Convert` maps client events). `host/hosttest`: in-memory fake `Session` and `Run(t, open)`, the conformance suite every provider must pass (claudehost runs it on the real claude + fakeapi). |
| `permissions` | Ordered Allow/Deny/Ask rule `Policy` for `can_use_tool` (`Policy.CanUseTool()`), Claude Code pattern syntax, shell-aware matching for `Bash` and `Monitor` (Allow/Ask: plain-word whitelist; Deny: normalized segments, wrappers stripped). Fuzzed. Known limit: Deny is lexical, it does not see `eval`/`sh -c "$x"`. |
| `tools` | Expose Go functions to the agent as MCP tools, in-process: `Serve`, `Register[In,Out]`, `Registry.ServeMCP`. The server requires a random bearer token. |
| `gateway` | The one way out of a sandbox network: CONNECT egress to a host:port allow-list (anchored, dot-boundary wildcards; fuzzed) + `/r/<name>/` reverse-proxy routes that inject a secret header, so keys never enter the sandbox. `forward.go`: plain TCP forwards (`Forward`, `ServeForwards`) to services the host names, e.g. test databases. Port of iamhero `cmd/egress-proxy`. |
| `mcp` | Writes `--mcp-config` files (`HTTPServer`/`StdioServer`/`WriteConfig`). |
| `transport` | How the binary is launched: `Local` (default), `DockerExec`, `DockerRun`, `SSH`, `Remote` (`remote.go`: a runserver over HTTP; Starter + Terminator). Builds the `*exec.Cmd`; runner/client own piping + teardown. `Terminator` (`teardown.go`) stops the remote claude via `CommandOpts.RunID`/`CAG_RUN_ID`; `Preflight` (`preflight.go`) checks binary, version, auth. `Sandbox` (`sandbox.go`): backend-neutral isolation spec (workspace bind/clone, ro/rw mounts, network none/allow/open, limits, secret names) with hardened defaults via `Normalize`. `Capabilities` (`capabilities.go`): per transport `Resume` (a later process finds the conversation) and `TranscriptDir` (where transcripts land on this machine, for the lock): Local/DockerExec/SSH resume, DockerRun not, Remote by `KeepsSessions`, Docker/Apple sandbox only with a writable `SessionMount` (its host dir), Sbx reports nothing. `Process`/`Starter` (`process.go`): runner/client start every transport through `transport.Start`. `Engine` (`engine.go`): stdlib Docker Engine API client over the unix socket (images, networks, container lifecycle, multiplexed attach). `DockerSandbox` (`sandbox_docker.go`): a fresh hardened container per run (ro root, tmpfs /tmp+$HOME, cap-drop ALL, no-new-privileges, init, caps, non-root); NetNone/NetOpen, or NetAllow/Routes via an internal network + `cmd/cag-gateway` container (`gateway/Dockerfile`); `Up`/`Down`. `MCPRoutes` (`mcp.go`): explicit HTTP MCP servers as gateway routes holding the token + an `--mcp-config` JSON pointing at them (Apple rewrites the gateway name to its IP in args); `SbxMCP`: the same for sbx via secret placeholders in `${CAG_MCP_<NAME>}` headers; sandboxes always add `--strict-mcp-config` for claude (MCP deny-by-default). `KnowledgeMounts`/`ProjectSlug` (`knowledge.go`): carry ~/.claude's CLAUDE.md, this project's memory, skills, agents and commands into a sandbox read-only (never credentials, settings, MCP or plugins); `SessionMount` mounts this workspace's `projects/<slug>` read-write from a caller's host dir so `Resume` survives a fresh box per run. `AppleSandbox` (`sandbox_apple.go`): the same over Apple `container` (`container run`; NetAllow = internal network + gateway by IP, and the agent starts as root only to keep a single /32 route to the gateway, then `setpriv` drops to the user with no caps; `Up` probes gateway egress; `Forwards` adds TCP pipes through the gateway, given to the agent as `SANDBOX_FWD_<NAME>`, `forward.go`). `SbxSandbox` (`sandbox_sbx.go`): an sbx microVM per sandbox name from a generated kit spec; network and secrets enforced by sbx itself (`--deny-network`, kit allow-list plus denies for every global allow not ours, `secret set-custom`); `Up` verifies verdicts with `sbx policy check`. Image: `sandbox/Dockerfile.sbx`. |
| `sessions` | Read-only view of local Claude Code transcripts (`~/.claude/projects/<slug>/*.jsonl`): `History`/`ReadHistory`/`TranscriptPath` (`history.go`: one session's conversation as typed `Message`s, fuzzed), `Reader.List(since, repo)` → `Session` (title, branches incl. ones created/pushed by Bash, first prompt, last words, `MidTool`, activity bursts, gates = commit/push/test tool_use→tool_result pairs); subagent transcripts folded in, `isSidechain` skipped in the main file, half-written last line tolerated; per-file cache by mtime+size. `RunningCommands`/`Scanner`/`CommandsIn`/`Busy`: agent commands running now by cwd (macOS lsof+ps, Linux /proc+ps, exec injectable). Fuzzed line parser. |
| `workspace` | Project/session dirs, `CLAUDE.md` placement, git worktrees, `RunGit`, `Status` (`status.go`: unpushed/uncommitted/behind + merge conflict paths via `git merge-tree --write-tree`, no checkout; `MergeChecked=false` on git < 2.38). |
| `signal` | Marker-agnostic outcome detection. |
| `graph` | Typed execution graphs (`Graph[S]`): nodes, conditional edges/loops, parallel fan-out, `Group` stages, `Interrupt`/`Resume`, `InterruptReview`, `EmitArtifact`, `Watch` (presentation-only observer links, not in the topo hash), `Agent` nodes over runner, per-node `Report`, `Mermaid()`, `Topology()`. Observers in `events.go` (optional interfaces by type assertion). **Durable runs:** `checkpoint.go` (`CheckpointStore`, `FileStore`, `MemStore`, `Record`), `durable.go` (`WithCheckpointStore`, `Recover`, `Fork`, `IdempotencyKey`, `AllowTopologyChange`), `group.go`, `artifact.go`, `review.go`. **Subgraphs:** `subgraph.go` (`AddSubgraph`: Compile inlines a `Graph[S]` as `name/node` nodes plus a group; edges to/from the name are rewired). **Pause between nodes:** `pause.go` (`PauseSignal`, `WithPauseSignal`, `FilePause`, `MemPause`, `ErrPaused`; Recover clears and continues, also with a rebuilt binary — `debugbin_test.go` builds `testdata/debugbin` buggy and `-tags fixed`). |
| `graphweb` | Live and replay web UI for graph runs: a `graph.Observer`+`Gate` server (`New`, `Start`, `RunInteractive`), journals (`WithJournal`, `NewReplay`), `NewReplayStore` for checkpoint stores, babysitter seam (`babysitter.go`: `Server.Babysitter` events in, `WithBabysitter(BabysitterControl)` + `POST /api/babysitter` out; the SDK never runs a babysitter, see `docs/babysitter.md`). Embedded `index.html`, styled by role tokens (`theme.go`: light/dark defaults; `options.go`: `WithTheme`/`WithFonts`/`WithStylesheet`/`WithThemeMode`/`WithEmbed`/`WithBasePath`; every page URL goes through `API()`), `Summarize` (`summary.go`) reads a journal into a `RunSummary`; per agent step a Tools tab (`agentTools`/`toolsView`: tools announced in `system/init`, allowlist/mode verdict per tool, Bash calls outside `Bash(prefix:*)`, `permission_denials`) and a run-wide tools table in the overview; a board view (`paintBoard`) of all runs by workflow group. **Freshness:** `/api/events` sends a named `heartbeat` event (`WithHeartbeat`, default 20s); the page goes stale (dimmed, `mode` text) after 2.5 silent beats or an EventSource error. **Need you** header counter (`needYou`, runs waiting/paused/failed). **Time split:** `split.go` (`TimeSplit`, `RunSummary.Split`, `GET /api/split?period=`), parts sum to the total by a sweep over span boundaries. **ETA:** `eta.go` (`Backtest`, `GET /api/eta`): median of what was left in past runs of the same graph from the same node visit, scaled by a leave-one-out backtest (25/50/75%) whose p90 error is the shown band; no ETA below 5 finished runs; live score of shown ETAs over 24h; node slower than 9 in 10 past visits gets `.slow` (amber). Demo: `examples/eta`. |
| `eval` | Agent evals: trajectory matching, ROUGE/judge (+`JudgeSamples`, rubrics), budgets, pass rate / `PassAtK`, user simulation, JSON eval sets, `RunT`. Metrics come from stream lines or recordings. |
| `recording` | JSONL run recordings (`runner.WithRecorder`) + `ReplayTransport` for offline replay. One file is replay fixture, eval golden and `cag trace` input. |
| `clitest` | Fake `claude` binaries for tests (`FakeCLI`, `FromRecording`, step builders, argv/stdin capture). |
| `fleet` / `budget` | Worker pool over worktrees; cross-run spend tracking. |
| `runserver` | Serve claude runs over HTTP for `transport.Remote`: `Handler(Config{Secret, Transport, MaxConcurrent})`; `POST /v1/run` (JSON header line, then raw stdin; stdout streamed back full duplex; exit code + stderr tail in trailers), `POST /v1/runs/{id}/stop`, bearer secret, a run-slot semaphore, a dropped connection stops the run. With a sandbox `Transport` every run gets its own box that cannot reach the server's port. Reference image `runserver/Dockerfile`. |
| `cmd/cag-runserver` | `runserver` over the local `claude`, configured by `RUNSERVER_ADDR`/`RUNSERVER_SECRET`/`RUNSERVER_CONCURRENCY`/`RUNSERVER_BINARY`. |
| `cmd/cag-gateway` | The gateway as a container entrypoint, configured by `GATEWAY_ADDR`/`GATEWAY_ALLOW`/`GATEWAY_ROUTES`. Image: `docker build -f gateway/Dockerfile -t claude-agent-go/gateway:dev .` |
| `cmd/cag` | The CLI: `run`, `fleet`, `trace`, `web --replay`, `runs`, `pause`, `sessions`, `attach` (takes a `client.Session` lock and runs `claude --resume`), `version`. |
| `otel/` (separate module) | OpenTelemetry adapters for `runner.Observer` and `graph.Observer`. |
| `temporal/` (separate module, Temporal SDK v1.50) | Graphs as Temporal workflows, one activity per node (`Register`, `Start`, `Wait`, `Answer`, `PendingQuestion`); built on `graph.Runnable.Step`. Integration tests need `temporal server start-dev`. |
| `examples/` | Runnable demos, incl. `pipeline`, `pizza` (durable `-store`/`-recover`), `artifacts`, `pgstore` (Postgres `CheckpointStore`), `babysitter` (graphweb babysitter panel with a scripted agent), `router` (classifier + workflow subgraphs + graphweb board), `session-host` (the `host` package over HTTP + SSE with a bearer secret: create/list/send/events from seq/approve/release/model/mode; try it with curl). |
| `internal/trace` | HTML rendering for `cag trace`. |
| `internal/procgroup` | Cross-platform process-group setup/kill. |
| `internal/fakeapi` | Fake Anthropic Messages API (streaming + not) for tests that run the real `claude` with no model: `Start(t, Script)`, `Server.Env(home)`, `Request.Last/Has`. |
| `internal/readmetest` | Parses every ```` ```go ```` fence of README.md; keep it green when editing the README. |

## Commands

```sh
go build ./...
go test ./...                      # unit tests — no claude needed (fake binaries)
go test ./... -cover               # per-package coverage
go vet ./... && gofmt -l .         # lint/format gate (gofmt must print nothing)

# Real integration tests — require `claude` on PATH + credentials. Cost money.
go test -tags integration ./...    # uses the cheap haiku model

scripts/fuzz.sh 10s                # every native Fuzz* target (CI runs it non-blocking)
go test ./internal/readmetest/     # README go snippets must parse

go run ./cmd/cag trace runs/ --open          # HTML trace of recordings
go run ./cmd/cag web --replay run.jsonl      # graph debugger on a journal or checkpoint dir
go run ./cmd/cag runs ./checkpoints [runID]  # durable graph runs / one run's log
go run ./cmd/cag pause ./checkpoints <runID> # pause a run before its next node
```

## Quality bar

- **Code coverage must stay > 90%** (statements, across the substantive
  packages; `internal/procgroup` syscall glue and `examples` main funcs are
  exempt). When a change drops it below 90%, add tests in the same change.
- Every behavioral claim about the CLI must have an **integration test that
  asserts the behavior** (the effect), not just that data was transmitted.

## Conventions

- **No external runtime deps** beyond the MCP go-sdk (used only by `tools`).
  testify is test-only.
- Unit tests must not require `claude`: they drive **fake binaries** (shell
  scripts emitting canned JSON / speaking stream-json). Anything needing the
  real binary goes behind `//go:build integration` and `t.Skip`s if `claude` is
  absent.
  Acceptance tests a task names by a plain `go test -run X ./pkg/` command
  (`client/*_acceptance_test.go`) run the **real claude binary against a fake
  Anthropic API** (`internal/fakeapi`: an httptest Messages API whose script
  plays the model, plus a fresh HOME). No build tag, no key, no request leaves
  the machine; they skip only if `claude` is not on PATH, and fail if claude
  never reached the fake (traffic went elsewhere). Gate the parent test, not
  only its subtests. Never pick a fixed port for a fake: this session's own
  API proxy may sit on it (`ANTHROPIC_BASE_URL`).
- Keep infrastructure out of the SDK. New infra hooks = new seams (callbacks,
  interfaces, config), never a hard dependency.
- Cost is read via `StreamEvent.Cost()` — current CLI emits `total_cost_usd`,
  older builds `cost_usd`. Never read the raw field directly.
- Functional options on `runner`; plain `Config` structs on `client`/`tools`.
- Graph observers extend `graph.Observer` through optional interfaces (type assertion), never by
  changing the base interface. Durable state `S` must round-trip through JSON.
- Fuzz every parser and every security-relevant matcher (`permissions`, `claudecli`, redaction).

## CLI-version caveats

- `can_use_tool` needs the CLI to emit `control_request{subtype:"can_use_tool"}`
  under `--permission-prompt-tool stdio`. Broken in CLI 2.1.6, fixed in 2.1.196
  (the version this SDK targets). On older CLIs the callback silently won't fire.
- Stream-json per-message `usage` is a mid-stream snapshot (output tokens are
  mostly absent); the `result` event's `usage` holds the run totals. Prefer it.
- A stream-json user message sent while a turn runs is folded into that turn
  at its next step (one result for both); a turn with no next step does not
  take it, and it starts a turn of its own. With `--replay-user-messages` the
  CLI echoes each message (`isReplay: true`) when it takes it (verified on
  2.1.352).
- The CLI waits for a `can_use_tool` answer without a limit; a control_response
  error becomes an error tool_result and the tool does not run; on interrupt it
  sends `control_cancel_request` for a pending approval (verified on 2.1.352).
- The CLI names a project folder after the real path (symlinks resolved).
- Control requests `set_model` {model} (aliases resolved) and
  `set_permission_mode` {mode} change a running process; an unknown mode is
  rejected with the valid list (acceptEdits, auto, bypassPermissions, default,
  dontAsk, plan). A user message `/compact` compacts (system status
  compacting → compact_boundary → a result with no text). Verified on 2.1.352.
- `@path` in a user message is expanded (the file goes to the model as a
  Read result) only in the message's last content block, and only if it is
  text: `client.SendParts` puts images first and all text in one last block
  (verified on 2.1.352).
- `total_cost_usd` on a result is the running total of the process, not the
  turn; the result's `usage` is the turn's (verified on 2.1.352).
- After an interrupted turn the CLI exits 1 on stdin EOF (an idle one exits
  0); `Session.stop` does not report that as an error (verified on 2.1.352).
- `AskUserQuestion` reaches the host as `can_use_tool` (with
  `requires_user_interaction: true`); answer with `updatedInput` = input +
  `answers` keyed by question text (verified on 2.1.318).
- A sub-agent (Agent tool) runs in the background by default: its turn's
  result comes while it works; its lines carry `parent_tool_use_id` and
  `agent_id`; `system` `task_started`/`task_progress`/`task_updated`/
  `task_notification` report it; when it ends the CLI takes a turn by itself
  (`system/init` → reply → result, no user message). A message sent between
  its end and that turn is folded into it. `can_use_tool` from it carries
  `agent_id`. A sub-agent's Bash is a task too (`parent_task_id`), reported
  only once done. `interrupt` kills running sub-agents (no own turn after);
  `stop_task {task_id}` kills one (an own turn follows); stdin EOF waits for
  them all (verified on 2.1.352).
- The `skills` allowlist filters skills out of the model's **context**, not the
  installed-skills list reported in `system/init`.
