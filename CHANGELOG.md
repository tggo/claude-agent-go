# Changelog

All notable changes to this project are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.13.0] - 2026-12-18

Long-lived sessions and a session host. Checked against Claude Code CLI 2.1.352.

### Added
- `client.Config`: `SessionID` (`--session-id`), `Resume` (`--resume`) and `ForkSession` (`--fork-session`). A host can start a session under an id it chose and reopen it after its own restart. `client.NewSessionID()` makes a UUID; `New` rejects a non-UUID id, `ForkSession` without `Resume`, and `SessionID` with `Resume` without a fork.
- `client.Client.Send`: writes a user message and returns at once. Sent while a turn runs, the CLI hands it to the model at the next step of that turn, which ends with one result for both; a turn with no step left does not take it, and it becomes a turn of its own (checked on CLI 2.1.352; see `EventAccepted`). `Busy()` says whether a turn is running or a message waits for one.
- `client.Config.OnEvent`: one ordered stream of `client.Event` for the whole life of the process (`EventSent`, `EventStream` for every CLI line, `EventExited`), also between turns.
- `client.Config.ApprovalTimeout` and `ApprovalTimeoutMessage`: how long `CanUseTool` / `OnAskUser` may take, e.g. while a person decides in a remote UI. `client.NoTimeout` waits without a bound (also for `CallbackTimeout`). The CLI itself waits for an approval as long as it takes (a 100 s wait was answered and the tool ran).
- `client.EventPermission` / `EventPermissionDone` with a `PermissionEvent` (tool, input, outcome `allow`/`deny`/`timeout`/`cancelled`/`error`), so a host can show a pending approval and take it away.
- A `control_cancel_request` from the CLI (sent when a turn is interrupted while an approval is pending) cancels that callback's context; no answer is written.
- `client.Session` (`OpenSession(SessionConfig)`): a conversation a host keeps open across turns and processes. It starts claude on the first `Send`/`Query`, and again with `--resume <same id>` after the process died (crash, OOM, kill) or was stopped by `IdleTimeout`. `Release` interrupts a running turn, closes the process cleanly and drops the session lock; while someone else holds the lock, `Send` and `Reacquire` return a `*client.HeldError` (`errors.Is(err, client.ErrHeldElsewhere)`) and start nothing. `EventStarted` (with `Resumed`) and `EventStopped` (`idle`/`release`/`close`) join the event stream.
- `client.LockSession(dir, id, holder)`, `client.LockPath`, `client.ProjectDir(workDir)`: the per-session lock file (`<id>.lock` next to the transcript; flock on Unix). It is advisory: a plain `claude --resume` does not look at it.
- `cag attach <session-id>`: takes the session's lock, runs `claude --resume <id>` on the terminal, and drops the lock when claude exits.
- `sessions.History(path, opts)` / `ReadHistory`: one session's conversation in order, as typed `sessions.Message`s (user prompts, assistant replies with their tool calls; tool output only with `ToolOutput`). Lines of one assistant reply are merged; thinking, meta lines and harness-injected text are left out. `sessions.TranscriptPath(root, workDir, id)` finds the file; `client.Session.History` reads its own (local transport). Fuzzed. Like the CLI, `TranscriptPath` and `client.ProjectDir` resolve symlinks in the work dir (`/var` is `/private/var` on macOS).
- `examples/chat-host`: a `client.Session` driven from stdin.
- `host` package (first step of the session host): a provider-neutral `host.Event` that round-trips through JSON, and `host.EventLog`, which numbers a session's events and keeps the newest (bounded by count and size). `Follow(ctx, afterSeq)` replays what a reconnecting UI missed, then streams live; a cursor older than the log returns `*host.GapError` (`errors.Is(err, host.ErrGap)`), so the UI reloads history instead.
- `host.Session`: the provider-neutral interface a host drives (`Send`, `Events(ctx, afterSeq)`, `Interrupt`, `Approve(id, Decision)`, `Pending`, `Release`/`Reacquire`, `State`, `Close`), with `host.Approvals` for approvals addressed by id. `host/claudehost.Open` puts a `client.Session` behind it: approvals wait for `Approve` (no time limit unless `ApprovalTimeout` is set; a timeout or a withdrawn request is a deny), events become `host.Event`s in the session's log. `host/hosttest` has an in-memory fake and `Run`, a conformance suite; the Claude adapter passes it against the real CLI.
- `host.Host`: many sessions in one process, by id, opened through a provider `Opener` from a JSON `host.Spec`. `MaxLive` caps running agents (a start stops the least recently active session that has no turn running; with all busy it fails with `ErrTooManyLive`), `IdleAfter` stops idle agents, and `Shutdown` stops all of them in parallel within a deadline while keeping the sessions. `host.Session.Stop` / `client.Session.Stop`: end the process now and keep the session; the next Send resumes it.
- `host.Registry` (`OpenRegistry(dir)`): one JSON record per session (spec, state, created, last active, next event seq), written atomically. With `host.Config.Registry` a new host reopens every recorded session after a restart; each resumes its conversation on the next Send, its event seqs go on from where they were, and a corrupt record is reported by `Host.LoadErrors` instead of stopping the host.
- Approvals survive a host restart as an explicit outcome: the registry records the approvals a session waits on (saved when one opens, so also on a crash), and the next host closes each as `cancelled` with `host.RestartReason`. The tool never runs from it; the old id is no longer accepted by `Approve`.
- `client.Session.stop` (Stop, Release, idle, Close) no longer reports the CLI's exit status 1 after an interrupted turn as an error.
- Mid-session control: `client.Client.SetModel`, `SetPermissionMode` (control requests `set_model`, `set_permission_mode`; no restart) and `Compact` (`/compact`); `client.Session` has the same and keeps the change for later processes. `host.Session` and `host.Host` expose them; the Host records the new model/mode in the session's Spec. `host.TurnResult.Model` is the model that wrote the turn's last reply.
- `examples/session-host`: many Claude sessions over HTTP with each session's events as SSE (`id:` = seq, so a reconnect with `Last-Event-ID` or `?after=` replays exactly what was missed; 409 when the log no longer has it), approvals answered by id, model/mode/compact/interrupt/release, a bearer secret, sessions kept across a server restart.
- Transports and worktrees for hosted sessions: `transport.Capabilities` / `CapabilitiesOf` (Resume, TranscriptDir; `Remote.KeepsSessions`); `claudehost.Open` refuses a transport that cannot resume (`host.ErrUnsupported`, override `AllowNoResume`) and by default locks the session next to its transcript (`NoLock`). `host.Spec.Worktree` gives a session its own git worktree; `Remove` deletes it only when it holds no work (`host.ErrWorktreeKept`). Checked in the Docker sandbox (`TestHost_DockerSandboxFlow`): kill the container, the next Send resumes in a new one; the lock refuses a second writer.
- Rich input: `client.Client.SendParts` / `Session.SendParts` send text, images (base64; type detected if not given; 5 MiB each, 20 per message, 30 MiB per message) and file references (`@path`, read by the CLI). A refused part returns `*client.InputError` (`ErrInvalidInput`) before anything is written or started. `host.Part` (JSON) and `host.Session.SendParts` / `Host.SendParts` carry the same to any provider.
- Costs and caps per session: `host.TurnResult` carries the turn's own cost (the CLI's `total_cost_usd` is per process; `claudehost` takes the difference) and tokens; the host sums them per session (`Info.SpentUSD`, kept in the registry) and adds them to an optional host-wide `budget.Tracker` (`Config.Budget`). `Spec.MaxCostUSD` (`Host.SetMaxCost`) and an exceeded budget refuse new turns with `*host.SpendCapError` (`ErrSpendCap`); a running turn is never stopped.
- `client.PermissionContext.RequestID`: the control request's id, so an approval can be answered by id.
- `client.EventAccepted`: the CLI took a sent message into a turn; `Steer` says whether it joined the running turn or started a new one. The client runs the CLI with `--replay-user-messages` and counts turns by these echoes, so `Busy` stays true while a sent message waits for its turn, and a `Query` never answers with the result of an earlier turn (before, `Send` then `Query` right after it returned the first message's answer). `claudecli.StreamEvent.IsReplay` marks the echo lines. A CLI that does not echo gets the old accounting (write → next result).
- Sub-agents in the stream and in the host. A sub-agent the agent starts with the Agent tool runs in the background by default: the turn ends while it works, and when it ends the CLI takes a turn by itself, with no user message (checked on CLI 2.1.352).
  - `claudecli.StreamEvent.AgentID` names the sub-agent a line came from (with `ParentToolUseID`); `StreamEvent.Task()` decodes `task_started` / `task_progress` / `task_updated` / `task_notification` into a `claudecli.TaskEvent` (fuzzed). A sub-agent's own Bash command is a task too, with `ParentTaskID`.
  - `client.Client.Tasks()` lists the background tasks running now; `Active()` is `Busy()` or a task running; `StopTask(ctx, id)` stops one (control request `stop_task`). `Busy` is also true for the turn the CLI takes by itself, from the task's end on. `PermissionContext.AgentID` / `PermissionEvent.AgentID` say which sub-agent asks for a tool. `Turn.Text` built from assistant lines leaves sub-agent text out.
  - `host.EventTask` with a `host.Task` (id, status `running`/`completed`/`stopped`/`failed`, summary), `host.Event.Agent` on a sub-agent's text and tool calls, `host.Approval.AgentID`, `host.Session.Tasks` / `StopTask`, `Host.StopTask`, `Info.Tasks`. A session with a task running is busy: idle eviction and `MaxLive` leave it alone. The conformance suite has a "background task" case; the fake starts one on a message with "background task". `examples/session-host`: `GET /sessions/{id}/tasks`, `POST /sessions/{id}/tasks/{tid}/stop`.

### Changed
- **Behavior change:** `client.Session` Stop / Release / idle stop / Close interrupt the process when a background task runs, not only when a turn runs. Closing stdin alone makes the CLI wait for every task (and the turn it takes after them) before it exits; interrupted, it stops them and exits at once (checked on CLI 2.1.352). The idle timer no longer stops a session whose agent has a task running.
- **Behavior change:** `client.Client.Query` is `Send` plus a wait for the result of the turn that holds its message. Lines that arrive between two `Query` calls no longer land in the next `Turn.Events`; they go to `OnEvent` only. With a CLI that echoes, `Turn.Events` start at the echo of the prompt (a later turn's `system/init` comes before it).
- `Event.Steer` on `EventSent` is only a hint (a turn was running when the message was written); `EventAccepted.Steer` is what the CLI did.
- **Behavior change:** a `CanUseTool` / `OnAskUser` callback that runs out of time is now answered with a deny (`ApprovalTimeoutMessage`) instead of a control-protocol error. The tool did not run before either (the CLI turns an error into an error tool_result), but the model now sees a plain deny reason. Callback contexts are cancelled when the session closes or the process ends.

## [0.12.0] - 2026-12-18

### Added
- `gateway.Config.PublicOnly` (env `GATEWAY_PUBLIC_ONLY=1` for `cag-gateway`, `DockerSandbox.GatewayPublicOnly`, `AppleSandbox.GatewayPublicOnly`): the gateway refuses to connect to an address that is not on the public internet (loopback, private, link-local, CGNAT, reserved, NAT64, 6to4). The check is the dialer's `Control`, on the address actually dialled, for route upstreams and CONNECT tunnels, so a host name that resolves to an internal address after it was configured (DNS rebinding) gets nowhere. TCP forwards are not affected. Off by default. Route upstreams now use the gateway's own transport, not `http.DefaultTransport`. With `PublicOnly` on, route upstreams are reached directly and never through `HTTP_PROXY`/`HTTPS_PROXY`: through a proxy the dial goes to the proxy, so the check would see the proxy's address and not the target's. CONNECT tunnels never used a proxy. Without `PublicOnly` the proxy environment is honoured as before. Rebuild the gateway image to use it.

## [0.11.1] - 2026-12-13

### Fixed
- `DockerSandbox`: `/tmp` allows exec. Docker mounts a tmpfs `noexec` by default, so `go test` could not run the test binary it builds there.

## [0.11.0] - 2026-12-13

### Added
- `DockerSandbox.Forwards []transport.TCPForward`: the same TCP forwards through the gateway as `AppleSandbox`. The agent gets `SANDBOX_FWD_<NAME>=gateway:<port>` and its network still has no other route.

### Fixed
- `DockerSandbox` no longer reuses a gateway started with another allow-list, route, forward or image: the gateway carries a config hash label (as on Apple) and a mismatch replaces it.

## [0.10.0] - 2026-11-30

### Added
- TCP forwards through the sandbox gateway: `AppleSandbox.Forwards []transport.TCPForward` (= `gateway.Forward{Name, Port, Target}`). The gateway listens on each port and pipes to the target the caller names, e.g. a test database on the host; the agent gets `SANDBOX_FWD_<NAME>=<gateway ip>:<port>` and still has only its one route, to the gateway. `gateway.ServeForwards`, `gateway.CheckForwards`; `cag-gateway` reads `GATEWAY_FORWARDS`. Rebuild the gateway image to use it.
- `runner.WithMinimal()`: `--bare --strict-mcp-config --exclude-dynamic-system-prompt-sections`. A plain `claude -p` sends ~38k tokens of tools, MCP, plugins and hooks from `~/.claude`, and the prompt cache misses between launches. With `WithMinimal` the prefix is ~1.8k tokens and a second launch, even from another workspace, reads it from the cache. The agent gets only Bash, Edit and Read, and auth is strictly `ANTHROPIC_API_KEY`. `Effective.Minimal` reports it.
- graphweb: prompt cache per agent node. The card footer shows `cache NN%` (read vs written), and `cache miss` in amber when most of a sizeable prompt was written instead of read. The metrics strip has a run-wide `Cache hit`. `RunSummary` and `NodeSummary` gain `CacheRead`/`CacheWrite`, and `NodeSummary.CacheMiss`.

## [0.9.0] - 2026-11-29

### Added
- `sessions`: a read-only view of local Claude Code transcripts (`~/.claude/projects/<slug>/*.jsonl`). `Reader.List(since, repo)` returns one `Session` per transcript: title, branches (including ones that Bash created or pushed), first prompt, last words, `MidTool`, activity bursts, and gates (commit, push and test calls, each paired with its result). Subagent transcripts are folded in, and a half-written last line is tolerated. `RunningCommands`, `CommandsIn` and `Busy` list the agent commands running right now, by working directory (macOS lsof+ps, Linux /proc+ps). `cag sessions` prints all of it.
- `workspace.Status(ctx, dir, base)`: unpushed, uncommitted and behind counts for a worktree, plus the paths that would conflict on merge, found with `git merge-tree --write-tree` and no checkout. `MergeChecked=false` on git < 2.38. `examples/worktree-pr` uses it.
- graphweb:
  - **Freshness.** `/api/events` sends a `heartbeat` event (`WithHeartbeat`, default 20s). The page dims and says it is stale after 2.5 silent beats or a connection error, so a dead page no longer looks live.
  - **Need you.** A header counter of runs that are waiting, paused or failed.
  - **Time split.** `TimeSplit`, `RunSummary.Split` and `GET /api/split?period=` show where a run's time went: working, waiting on a person, paused, failed. The parts add up to the total.
  - **ETA.** `Backtest` and `GET /api/eta` estimate when a run will finish: the median of what was left in past runs of the same graph from the same node visit, checked by a leave-one-out backtest. The band shown is the backtest's p90 error. No ETA is shown with fewer than 5 finished runs, and a live score tracks how the shown ETAs held up over 24h. A node slower than 9 in 10 past visits turns amber. Runs in progress get their own board lane. Demo: `examples/eta`.
- `transport.SessionMount(hostDir, sandbox)`: keeps the CLI's sessions across sandbox runs, so `runner` + `Input.Resume` works in `DockerSandbox` and `AppleSandbox`. Until now each fresh box lost the session with its tmpfs `$HOME`. Only this workspace's `projects/<slug>` folder is mounted, read-write. `docs/sandboxes.md` now explains how to pick a box lifetime: `client`, `runner` + `SessionMount`, or sbx.

## [0.8.0] - 2026-11-28

### Breaking
- `runner`: a rejected key is an error of its own. `RunJSON` returns `*claudecli.AuthError` (not `*ProcessError`) when the CLI's result carries `api_error_status` 401/403. `RunStream` stops at the CLI's first `api_retry` with status 401 and returns `AuthError`; a final 401/403 result comes back with its `Result` (cost included) and an `AuthError`. `DefaultRetryable` does not retry it. Code that matched `ProcessError` for a bad key must match `claudecli.IsAuthError`.
- `client`: `Query` ends the turn with `*claudecli.AuthError` at the CLI's first 401 retry instead of waiting out its backoff.

### Added
- **Sandboxes.** `transport.Sandbox` is a backend-neutral spec: a workspace (bind, or clone to a private copy), read-only or writable mounts at the host path, network `none`/`allow`/`open`, CPU/memory/pids caps, secret names. `Normalize` hardens the defaults: non-root, read-only root, tmpfs `/tmp` and `$HOME`, no capabilities, no network. There are three backends:
  - `DockerSandbox` talks to the Docker Engine API over the unix socket, with no docker CLI and no new dependency. It runs a fresh hardened container per run.
  - `AppleSandbox` uses Apple `container` (macOS 26+): one VM per run, with the agent pinned to a single route to the gateway.
  - `SbxSandbox` uses sbx microVMs, one per sandbox name. sbx's own policy and proxy enforce the allow-list and the secrets, and a looser global policy cannot widen the list.
- `gateway` and `cmd/cag-gateway` (image: `gateway/Dockerfile`): the only way out of a sandbox network. HTTP CONNECT goes only to a host:port allow-list (anchored, dot-boundary wildcards, fuzzed). `/r/<name>/` routes add a secret header on the way out, so API keys never enter the sandbox. `AnthropicRoute(key)` covers the model API.
- `transport.Process`/`Starter`/`Start`: runner and client launch every transport through one seam. A backend can return its own process (the Docker attach stream), and custom `Transport`s work unchanged.
- `runserver` and `cmd/cag-runserver` (image: `runserver/Dockerfile`): claude runs over HTTP behind a shared secret and a cap on concurrent runs. Stdin, stdout, the exit code and cancel all cross the wire. `transport.Remote{URL, Secret}` is the matching client, so `runner` and `client` work unchanged. With a sandbox as its transport, every run gets its own box, and that box cannot reach the server's port.
- `transport.KnowledgeMounts(~/.claude, sandbox)` carries your user `CLAUDE.md`, the project's auto memory, skills, agents and commands into a sandbox, read-only, never credentials, settings or plugins. `transport.ProjectSlug` is the CLI's project directory name. `examples/knowledge-transfer` measures it: bare sandbox 0/12, mounted 12/12, the same as local.
- MCP in sandboxes is deny-by-default: every backend runs claude with `--strict-mcp-config`, so a workspace `.mcp.json` is not loaded. `transport.MCPRoutes` passes explicit HTTP servers through the gateway, with tokens kept there. `transport.SbxMCP` does the same through sbx's secret placeholders. `mcp.ConfigJSON` gives the config as a string for `--mcp-config`.
- `runner.WithToolLockdown(servers...)`: only the named MCP servers' tools (`--tools "" --strict-mcp-config --allowedTools mcp__<srv>__*`).
- `runner.WithAPIRetries(n)` caps the CLI's own API retries (`CLAUDE_CODE_MAX_RETRIES`). `0` makes a bad key fail at once in tests and CI.
- `claudecli.AuthFailure`, `ResultAuthFailure`, `AuthStatus`, `AuthError`, `IsAuthError`.
- `sandbox/Dockerfile` and `sandbox/Dockerfile.sbx`: reference agent images (pinned CLI, uid 1000).
- Docs: `docs/sandboxes.md` (which backend when, the knowledge and MCP recipes, measured results) and a Sandboxes section on the site.

### Fixed
- `tools`: an in-process tool server is reachable from a container or an ssh tunnel. The MCP SDK's localhost-only Host check rejected `host.docker.internal`; the 256-bit bearer token it duplicated is still required. The old reachability test passed on any HTTP reply, a 403 included; a new test has a real claude in a container call the tool.

## [0.7.0] - 2026-11-21

### Breaking
- `graphweb`: the page's CSS tokens are role names now (`--bg`, `--surface`, `--raised`, `--line`, `--text`, `--muted`, `--faint`, `--accent`, `--ok`, `--warn`, `--bad`, `--info`, `--ui`, `--mono`). The palette names (`--ink`, `--ink-2`, `--ink-3`, `--cyan`, `--cyan-deep`, `--coral`, `--amber`, `--green`, `--disp`) are gone; a host stylesheet that used them must move to the roles.
- `graphweb`: the default theme follows `prefers-color-scheme`, so on a light system the page is light. The old look is the dark theme (`WithThemeMode("dark")`).
- `graphweb`: the page no longer loads IBM Plex Mono and Space Grotesk from Google Fonts. It uses system font stacks. Set `WithFonts`, or an `@font-face` in `WithStylesheet`, to bring fonts back.
- `graphweb`: `NewReplay` and `NewReplayStore` take `...Option` (callers that pass no option compile unchanged), and `New`, `NewReplay` and `NewReplayStore` return an error for an invalid theme option.
- `graphweb`: the page requests `api/...` relative to itself (or under `WithBasePath`), not `/api/...`.

### Added
- `graph`: `AddSubgraph(name, sub)` / `AddSubgraphWith(name, GroupOpts, sub)` embed a separate `Graph[S]` as one step, so workflows can be built apart and put behind a router. `Compile` inlines the nodes as `name/node`, wires edges to and from `name`, and makes a group of them (labelled with the subgraph's name). Nesting and embedding one graph several times work; durable runs pause and recover inside a subgraph.
- `graphweb`: a **board** view (`board` button, `b`): every run of the graph as a card in the column of the workflow (group) it was routed to, with status, current node, duration, cost and error; title, confidence and tags from the run state. Nodes of a subgraph show their short name inside its box.
- `graph`: `InterruptChoice(question, options...)`: an interrupt that names the answers it accepts. `Interrupted.Options`, `StepInfo.Options`, `StepResult.Options` and the log's interrupt record carry them; graphweb's question box shows a button per option instead of yes/no.
- `graphweb`: `AnswerRun(run, answer)`; `POST /api/answer` takes `"run"` and the page sends it.
- `examples/router`: a classifier in front of three workflow subgraphs and a direct answer, with a person routing the unsure task, on the board.
- `graphweb`: `WithTheme(map[string]string)`, `WithFonts(ui, mono)`, `WithStylesheet(css)`, `WithThemeMode("light"|"dark"|"auto")`. Token values are validated and the stylesheet escapes `<`, so nothing can close the `<style>` element. `?theme=` in the URL overrides per view.
- `graphweb`: `WithEmbed()` (or `?embed=1`) drops the brand and fits the host's frame.
- `graphweb`: `WithStatusPill(bool)` hides the header status pill, `WithStatusLabel(func(status) string)` renames it, `WithLogHeight(px)` sizes the event log and `WithLogCollapsed()` starts it folded (a `log` button toggles it), for a host that shows its own verdict and wants a short frame.
- `graphweb`: `WithBasePath(prefix)`: `Handler()` can be mounted under a prefix, with or without `http.StripPrefix`; every fetch, SSE and artifact URL respects it.
- `graphweb`: `WithAllowedHosts` ignores a port, brackets and case, so a LAN address or a name works through the Host guard.
- `graphweb`: `Summarize(path) (RunSummary, error)` summarizes a journal for a host that lists runs: graph, status, times, duration, cost, tokens, error and per node status, duration, cost, attempts, error. A partial journal is running, not an error.
- `graphweb`: `NewReplay` (and `WithHistory`) open a journal that is still being written, with the rules of `Summarize`: a half-written last line is ignored, an empty journal or one without `graph_start` is an empty replay, not an error. Garbage before the last line and a missing file are still errors. The page shows status running (last event time on hover) for a run with no end event, and "the run has not started yet" for an empty replay.

### Fixed
- `graphweb`: an answer goes to the run that asked. With several runs waiting at once an answer could reach whichever was waiting first, and `RunInteractive` without the server as observer did not show a second run's question while another was open. `Answer(a)` still works while one run waits and returns `ErrAmbiguousAnswer` when several do.

## [0.6.0] - 2026-11-17

### Added
- `graph`: pause a run from outside, between two nodes.
  - `WithPauseSignal(PauseSignal)` checks for a pause request before every top-level node. The node in flight finishes and commits first.
  - A paused run logs a `pause` record instead of `run_end`, returns `*PausedError` (`ErrPaused`), and is listed as `paused`.
  - `Recover` continues it, also from a rebuilt binary with a fixed node function. The nodes before the pause do not run again. `graph/debugbin_test.go` builds a test program twice (broken and `-tags fixed`) to prove it for a failed run and for a run paused from another process.
  - `FilePause` keeps a marker file next to a `FileStore`'s logs and works across processes. It never follows a symlink. `MemPause` is in-process.
  - `IsPauseOf(err, runID)` tells a run's own pause from a node that failed with a nested graph's pause.
- `cag pause <store dir> <runID>` asks a durable run to stop before its next node.
- `docs/babysitter.md`: how to build a babysitter, an agent that looks after durable runs, on the SDK. It covers which statuses to wake it for, the verbs it may use (`Recover`, `Fork`, pause, `Resume`, fix and rebuild), what to leave to a person, and how to show it in graphweb. The SDK does not run a babysitter itself.
- `graphweb`: a babysitter panel.
  - The harness reports what its babysitter does with `Server.Babysitter(runID, BabysitterEvent)`.
  - `WithBabysitter(BabysitterControl)` connects the panel's Pause run, Continue run, Take over and answer buttons through `POST /api/babysitter`. The endpoint needs the page token, accepts only runs the server has events of, and caps answers at 16 KiB.
  - The panel shows the babysitter's question with an answer box and a feed of what it did. A new question opens the panel.
- `examples/babysitter`: the whole loop in graphweb with a scripted stand-in for the agent and no model. The run fails, the babysitter asks in the panel, then patches and recovers the same run, or hands it over.
- `graphweb`: a Tools tab for every agent step, to review an agent's work.
  - It shows the permission mode and allowlist, and the tools that were called, failures first.
  - Each tool says why it was allowed: by the allowlist, only for a pattern, by the mode, or not at all.
  - Each call is marked failed, denied by the CLI (`permission_denials`) or, for `Bash`, outside its `Bash(prefix:*)` patterns. Its input and result are shown.
  - The tools announced but not used are folded by MCP server.
  - The run overview lists every tool any agent called, with links to the step.

### Changed
- `graph`: `Recover` withdraws any pause request made before it (`PauseSignal.ClearPause`), whatever state the run was in, since continuing answers it.
- `graphweb`: a paused segment emits no `graph_end`, the same as an interrupt, because `Recover` continues the run in the same journal.

### Fixed
- `graphweb`: the metrics row and the run overview printed `null` when a run had no agents or no error.

## [0.5.0] - 2026-11-09

### Security
- `permissions`: an Allow or Ask rule for a shell tool now matches only plain-word commands (a whitelist), so expansions that run code without `$(`, backticks or redirections, such as `$[x]` with an `$'\044(...)'` subscript, zsh glob qualifiers `*(e:'cmd':)` and zsh `=(cmd)`, fall through to the default deny. Commands with unquoted globs, `$`, `~`, braces or backslashes now need their own rule or an Ask.
- `permissions`: Deny rules see each segment normalized. Quotes and escapes are removed, tabs collapsed, and leading redirections, `NAME=value` assignments, keywords (`time`, `!`, `if`/`then`) and wrappers (`sudo`, `env`, `xargs`, `nohup`, `nice`, `timeout`, `command`, ...) dropped, with `/bin/rm` read as `rm`.
- `permissions`: the `Monitor` tool, which runs a shell command, gets the same shell-aware matching as `Bash`.
- `transport`: `DockerExec` and `DockerRun` no longer put env values on the `docker` argv, where any local user could read an API key in the process list. The argv carries `-e NAME`, and the value reaches the container through the docker CLI's environment.

### Fixed
- `client`: `Close` and `Wait` no longer hang after a `Query` was abandoned (context cancelled) while the CLI kept emitting more than 64 events. The stdout reader no longer blocks on an unread channel.
- `runner`: `RetryPolicy.MaxSpendUSD` bounds each attempt. Every attempt runs with `--max-budget-usd` lowered to what the cap has left, so a single attempt can no longer be billed the Runner's whole per-invocation budget against a smaller cap. A cap too small for any attempt returns an error.
- `fleet`: `MaxSpendUSD` is now a hard cap under concurrency. A worker reserves its task's share of what is left before running it, the task's budget is lowered to that share, and unspent budget is returned when it ends. In-flight tasks could previously overrun the cap by a wave of whole task budgets.

## [0.4.0] - 2026-11-09

### Added
- `graph.Watch(observer, targets...)` declares that a node only watches others, such as a budget guard or an inspector. Watch links show up in `Topology` as edges with `TopoEdge.Watch` set and in `Mermaid()` as `-. watches .-`. They change nothing about the run and are not part of the durable topology hash.
- `graphweb`, a run inspector view:
  - A metrics strip above the graph: duration, cost, tokens, model calls, tool calls, errors, and how many agents are running.
  - Agent cards with the model, a status pill, the agent's task, and one row per tool call. Each row has a small gantt bar on the node's time axis; the bar of a call still in progress is animated.
  - Click a row to see the call's result and input inside the card. One call per card is open at a time.
  - Edges are drawn as right angles with rounded corners, with a port circle at each end. Watch links are dashed.

### Fixed
- `graphweb`: the gantt bars in node cards render in place in Safari/WebKit, which draws positioned elements inside an SVG `foreignObject` from the corner of the page.

## [0.3.0] - 2026-11-06

### Added
- `graph`: typed execution graphs over runs and Go steps.
  - Static and conditional edges (loops), and parallel fan-out with merge (`WithClone` is required for reference-typed state).
  - `Compile`-time validation (`ErrInvalidGraph`) and a `MaxSteps` guard.
  - `Interrupt` → JSON checkpoint → `Resume(answer)`, with `AsInterrupt[S]` / `ErrInterrupt`. `Resume` returns a cumulative `Report` (via `Checkpoint.Prior`).
  - `Agent` nodes over `runner`, plus `RunAgent` for hand-written nodes (retry, progress and cost accounting).
  - A per-node cost/duration `Report`, `Observer` hooks and `Mermaid()` export.
- `eval`: agent evaluation.
  - Tool-trajectory matching (`Exact`/`InOrder`/`AnyOrder`, `IgnoreArgs`, `ArgsSubset`, `MCPNames`).
  - ROUGE-1/ROUGE-L, `Contains`/regex checks, a `ClaudeJudge` LLM judge, and `JudgeSamples(n)` for a median over n runs (ADK #3593).
  - Rubrics: `Case.Rubrics` / `Criteria.Rubrics`, each graded yes/no separately, with a per-rubric breakdown.
  - Repeats with pass-rate semantics: `PassRate(f)` / `Criteria.MinPassRate`, `PassAtK`, and `4/5` in the report.
  - Multi-turn user simulation: `UserSim`, `ScriptedUser`, `LLMUser`, `Session`, `ClientSession`, `Conversation`.
  - Cost/tool-call/duration budgets, JSON eval sets, `CaseFromRecording` golden cases and `RunT` for `go test`.
  - Metrics: tool calls, inferences, tokens, cost, model vs tool time. `Combine`/`FromRecordingDir` evaluate a multi-node run.
- `recording`: a JSONL format for stream runs (a header, then raw lines stamped with `_cag_t`). `Dir` writes one 0600 file per run, `ReplayTransport` and `ReplayLines` replay it.
- `runner`:
  - `WithRecorder` and `Input.Label`.
  - `RunStreamWithRetry` with `RetryPolicy.Resume` / `ResumePrompt` (continue a session via `--resume`) and `UnknownAttemptCostUSD`.
  - `Plugin` with optional `BeforeRun`, `EventPlugin` and `AfterRun` hooks, `WithPlugins`, `PluginAbortError`, and a built-in `SpendCap`.
  - `Result.Subtype` and `IsMaxTurns` (ADK #5054).
  - `TruncatedStreamError`, `LineTooLongError` and `SessionIDOf`.
- `client.Config.OnAskUser`: answer the CLI's `AskUserQuestion` tool from Go. Verified against CLI 2.1.318.
- `permissions`: ordered `Allow`/`Deny`/`Ask` rules with Claude Code-style patterns (`Bash(git status*)`), compound-safe Bash matching, `Remember` and an audit callback. `Policy.CanUseTool()` plugs into `client`.
- `otel`, a separate module: OpenTelemetry adapters for `runner.Observer` and `graph.Observer`. The core module gains no dependency.
- `clitest`: fake `claude` binaries for your own tests (`FakeCLI`, `FromRecording`, stream builders, argv/stdin capture).
- `claudecli`:
  - `CheckInvariants` checks tool_use/tool_result pairing, a single final result and a consistent session id, and is fuzzed.
  - `StreamEvent.ParentToolUseID` / `IsSubagent` (ADK #3984).
- `tools`: `(*Registry).ServeMCP(dir)` serves and writes the MCP config in one call.
- `cag trace <recording|dir>`: a self-contained HTML view of recorded runs.
- `graph`: durable runs.
  - `WithCheckpointStore` appends every run to a `CheckpointStore` (`FileStore` on disk, `MemStore` in memory; bring your own, see `examples/pgstore`). State must survive a JSON round trip.
  - `Recover(ctx, runID)` continues a crashed, failed or paused run from its last commit; a node that was in flight is re-run, with `IdempotencyKey(ctx)` for side effects. A recovered agent resumes its CLI session (`RecoveredSession`, `WithRecoverPrompt`).
  - `Fork` copies a run's history up to a commit, optionally edits the state, and continues under a new id (rollback and what-if).
  - A changed graph is refused with `ErrTopologyChanged` unless compiled with `AllowTopologyChange`. `Report.RunID`, `ErrRunNotFound`, `ErrCheckpoint`.
  - `examples/pgstore` (Postgres store over `database/sql`); `examples/pizza -store/-recover`.
- `graph`: `EmitArtifact` / `ArtifactObserver` for files a node produces, and `InterruptReview` / `ReviewAnswer` for human review of a list of items.
- `graph`: stage groups (`Graph.Group`, `GroupWith`, `Topology.Groups`, Mermaid subgraphs) and `Topology()` for visualisers, plus `AddAgentNode`, `MarkAgent`, `AgentRunner` and `LabelEdge`.
- `graph`: optional observer interfaces, detected by type assertion: `RunObserver`, `EdgeObserver`, `StateObserver`, `ResumeObserver`, `Gate`, `AgentObserver`, `AgentInputObserver`. `StepInfo` gains `RunID` and `Attempt`.
- `graphweb`: a live and replay web UI for graph runs (topology, per-node state diffs, agent event stream, breakpoints, answering interrupts and reviews in the browser, artifacts gallery, Config tab). Snake/LR/TB layouts, automatic stages, collapsible groups, follow camera, minimap and keyboard navigation. `NewReplay` / `NewReplayStore` replay a journal or a checkpoint store. `-web` flag in `examples/pipeline` and `examples/pizza`.
- `runner.Effective(Input)`: the secret-free effective configuration of a run, shown in the graphweb Config tab.
- `cag web --replay <journal|dir>` serves a recorded run in the web UI; `cag runs <store> [runID]` lists durable runs (running/crashed/paused/done) or prints one run's log.
- `transport.Terminator` and `CommandOpts.RunID` (`CAG_RUN_ID` in the remote env): `SSH`, `DockerExec` and `DockerRun` stop the remote `claude` on cancel, timeout, abort and `client.Close`, instead of only killing the local proxy. `DockerRun` names its container `cag-<runid>`.
- `transport.Preflight`, `runner.Preflight` and `runner.WithPreflight` check the target before a run is paid for, failing with `ErrClaudeNotFound`, `ErrCLITooOld` or `ErrNotAuthenticated`.
- Fuzzing: 22 native fuzz targets and `scripts/fuzz.sh`, run by a non-blocking CI job.
- `graph`: `Runnable.Step` / `StepOptions` / `StepResult` / `StepHooks` execute one node and its route, so external engines can own the control loop.
- New module `github.com/tggo/claude-agent-go/temporal`: graphs as Temporal workflows, one activity per node (`Register`, `Start`, `Wait`, `Answer`, `PendingQuestion`). Interrupts are the `answer` signal and the `pending` query; a retried agent node resumes its CLI session via heartbeat details; `IdempotencyKey` is `workflowID:node:step`. The core gains no Temporal dependency. Limits: no continue-as-new yet, failed-attempt cost is not in the report.
- Examples:
  - `examples/pipeline`: plan → code → review/fix → docs.
  - `examples/pizza`: an order-taking agent over mocked services, with a human-confirmed draft bound by hash, a live view, `-replay`, and a 4-scenario eval.
  - Both have golden replay tests built from real recorded runs.

### Changed
- Minimum Go version is now 1.27 (was 1.25). CI and release build on 1.27.
- **Behavior change:** `RunStream` returns the partial `Result` *and* a `*TruncatedStreamError` when the stream ends without a `result` event. It used to return an empty success.
- **Behavior change (security):** the in-process MCP server from `tools` now requires a random 256-bit bearer token (401 otherwise). `Config()` carries it as a header, so callers using `Config()` are unaffected.
- **Behavior change (security):** with `OnAskUser` set and no `CanUseTool`, other tools are now denied unless `PermissionMode` is `bypassPermissions` or `SkipPermissions` is set. They used to be allowed when the mode was unset.
- `RetryPolicy.MaxSpendUSD` takes effect with `Resume`: a truncated attempt, whose cost the CLI never reports, is charged an estimate for the guard.
- `cag trace` writes HTML with mode 0600.

### Fixed
- Cancel/timeout no longer hangs on a CLI that traps SIGTERM: the process group gets SIGTERM, then SIGKILL after 2s. `RunStream` returns the partial result together with the error, and `TimeoutError` matches `context.DeadlineExceeded` (ADK #2425).
- A stream line over `MaxBufferSize` kills the CLI at once and returns the partial result with `LineTooLongError`. Before, the SDK drained stdout while the agent kept spending.
- `DefaultRetryable` retries a transient (429/529/overloaded) error result that the CLI reports only on stdout (ADK #1214).
- `Result.Attempts` is the real attempt count when retries stop early.
- `client`: a panicking `OnAskUser`/`CanUseTool`/hook callback is answered instead of crashing the host (ADK #3645).
- Sub-agent text no longer leaks into the final answer in `ExtractTextFromStream` and `eval` (ADK #3984).
- Huge `Retry-After` and `_cag_t` values no longer overflow; `ProcessError` output is truncated on rune boundaries.

### Security
Found by fuzzing:
- `permissions`: Allow/Ask rules for file tools never match a path containing `..`, and Deny rules match the cleaned path.
- `permissions`: Bash Deny rules see commands inside `$()`, backticks, subshells and groups.
- `permissions`: `Remember` keys can no longer collide.
- `RedactTokens` masks every occurrence of a token, not only the first.
- Known limit: a Bash Deny rule does not see through wrappers such as `sudo`, `env` or `xargs`. Deny the wrapper too, or do not rely on Deny alone.

Found in the release review:
- `transport.SSH` drops env keys that are not plain shell identifiers (the key was spliced into the remote command unquoted).
- `graph.FileStore`: a final record missing only its newline is kept and terminated instead of being cut on the next append.
- Known limit: `cag web --replay` serves artifact paths straight from the journal; replay only journals you trust, and keep the default loopback bind.

## [0.2.1] - 2026-07-16

### Added
- `client.Config.StderrFunc` — capture the CLI's stderr line-by-line from an
  interactive session, instead of it going only to the parent's `os.Stderr`
  where a caller with a structured logger never sees it (#2). Unset keeps the
  `os.Stderr` passthrough, so existing callers are unaffected.

### Fixed
- A `client` session that exits non-zero now reports the tail of the CLI's
  stderr in its `Close`/`Wait` error, rather than a bare "exit status 1" (#2) —
  the interactive counterpart to the `runner` fix in 0.2.0.
- `cag version` reported "dev" for `go install`-built binaries, which stamp no
  ldflags — it now falls back to the module version recorded in build info.

### Removed
- The Homebrew tap. Publishing the formula needed a PAT that was never
  configured, so goreleaser 401'd and failed every release *after* the binaries
  had published. `go install` and the release binaries cover installation.

## [0.2.0] - 2026-07-16

### Added
- `runner.ProcessError.Stdout` / `.ProcessState` / `.MaxRSSBytes()` — a CLI that
  exits non-zero without writing to stderr now still yields a diagnosable error:
  the tail of stdout, the exit reason (a signal, where the OS reports one), and
  peak memory, so an OOM kill is distinguishable from a crash (#1).
- `runner.WithObserver` / `RunRecord` — a dependency-free tracing/metrics seam
  emitting cost/tokens/turns/transport/duration per run (bridge to OpenTelemetry
  or Prometheus in ~10 lines; core stays dep-free).
- Remote reachability for in-process tools: `tools.Server.Port` / `ConfigForHost`
  plus `tools.DockerHostGateway()` and `tools.SSHReverseTunnel()` so a container
  or ssh agent can reach the host tools server (docker path verified live).
- `cag` CLI (`cmd/cag`) — run agents without writing Go: `cag run` (with
  --transport local/ssh/docker/docker-run) and `cag fleet <config.yaml>` (a worker
  pool from YAML, with dependencies, worktrees, retry, and a spend cap).
- goreleaser config + release workflow — cross-platform `cag` binaries on tagged
  releases.
- `budget.Tracker` — thread-safe cross-run/fleet spend tracker with a hard cap,
  warn/exceed callbacks, per-session totals, and a CanSpend gate.
- Fuzz targets for the `claudecli` parsers (ParseOutput, ParseStreamLine, JSON extractors).
- `transport.DockerRun` — run claude in a fresh, throwaway container (`docker run
  --rm --init`), created for the run and removed on exit; closes the remote-teardown
  gap for docker. Verified live against the docker daemon.
- `fleet` package — fan a batch of tasks (with a dependency DAG) across a pool of
  workers, each task in its own git worktree, aggregating cost with a soft spend cap.
- `runner.RunJSONWithRetry` + `RetryPolicy` — retry transient failures with
  backoff (honoring server retry-after); accumulates the cost of every attempt
  into `Result.TotalCostUSD` and stops at `MaxSpendUSD` so retries can’t multiply spend.
- Typed errors: `runner.CLINotFoundError`, `ProcessError` (exit code + stderr),
  `TimeoutError`, with `IsCLINotFound` / `IsProcessError` / `IsTimeout` helpers.
- `runner.WithMaxBufferSize` (configurable stream scan buffer, guards against a
  non-positive size) and `runner.WithStderrCallback` (live stderr line capture).

### Changed
- `runner.WithStderrCallback` now streams stderr in every run mode (`Run`,
  `RunJSON`, `RunStream`), not just `RunStream`, so a run that dies mid-flight has
  already delivered its logs instead of depending on the final buffer.

### Fixed
- `runner.Run` filed stdout under `ProcessError.Stderr`, discarding the real
  stderr entirely. Both streams now land in their own field. **Callers that
  string-match `ProcessError.Stderr` after `Run` will find that content under
  `.Stdout` now**; `RunJSON`/`RunStream` are unaffected.
- `runner.Input.ForkSession` (`--fork-session`).
- `mcp.ServerConfig.AlwaysLoad` (Claude Code 2.1.121+).
- `client.Config.CallbackTimeout` — bounds `CanUseTool`/hook callbacks so a hung
  callback can't stall the agent's turn.
- `client.NewHooks()` fluent hook builder.
- `claudecli`: structured-output capture (`ExecutionMetadata.StructuredOutput`),
  `StreamEvent.Raw`, and `StreamEvent.IsRateLimit()`.

### Notes
- Improvements informed by a scan of the leading Go Claude SDKs; see `todo.md`
  for the remaining roadmap (retry/backoff, budget tracker, fleet, Docker run,
  Kubernetes transport).

## [0.1.0] - 2026-06-30

First public release. A Go SDK for building agents on top of the Claude Code CLI.

### Added
- `runner` — one-shot execution: `Run` (plain), `RunJSON` (cost/session/token
  metadata), `RunStream` (live events + `ProgressFunc`, token-level deltas).
- `client` — interactive multi-turn sessions over the bidirectional stream-json
  protocol, with the control protocol: `can_use_tool` permission callbacks,
  hook callbacks, inline subagents, skills allowlist, and interrupt-with-ack.
- `tools` — expose Go functions as in-process MCP tools: untyped `Serve` and
  typed `Register[In,Out]` with JSON Schema inferred from a struct.
- `transport` — launch the binary locally (`Local`), in a container
  (`DockerExec`), or on a remote host (`SSH`).
- `workspace` — project/session directories, `CLAUDE.md` placement, and git
  worktrees for running agents in isolation/parallel.
- `mcp` — write `--mcp-config` files for external MCP servers.
- `claudecli` — output types and parsers (sessions, cost, tokens, typed content
  blocks, partial-stream deltas).
- `signal` — marker-agnostic outcome detection.
- `Input` flags: resume, continue, permission-mode, add-dir, settings,
  partial-messages, hook-events, and verbatim passthrough.
- Examples: basic, stream, tools, interactive, permissions, hooks, agents,
  worktree (+ parallel / client / pr), transport.

### Notes
- Targets Claude CLI `2.1.196`. The `can_use_tool` control path requires the CLI
  to emit `control_request{subtype:"can_use_tool"}` under
  `--permission-prompt-tool stdio`, which was fixed in `2.1.196`.
- Zero external runtime dependencies beyond the official MCP Go SDK (used only by
  `tools`). >90% unit coverage on every substantive package; 18 integration tests
  assert behavior against the real binary.

[Unreleased]: https://github.com/tggo/claude-agent-go/compare/v0.13.0...HEAD
[0.13.0]: https://github.com/tggo/claude-agent-go/compare/v0.12.0...v0.13.0
[0.12.0]: https://github.com/tggo/claude-agent-go/compare/v0.11.1...v0.12.0
[0.11.1]: https://github.com/tggo/claude-agent-go/compare/v0.11.0...v0.11.1
[0.11.0]: https://github.com/tggo/claude-agent-go/compare/v0.10.0...v0.11.0
[0.10.0]: https://github.com/tggo/claude-agent-go/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/tggo/claude-agent-go/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/tggo/claude-agent-go/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/tggo/claude-agent-go/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/tggo/claude-agent-go/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/tggo/claude-agent-go/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/tggo/claude-agent-go/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/tggo/claude-agent-go/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/tggo/claude-agent-go/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/tggo/claude-agent-go/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/tggo/claude-agent-go/releases/tag/v0.1.0
