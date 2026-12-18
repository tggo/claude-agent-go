# claude-agent-go

[![CI](https://github.com/tggo/claude-agent-go/actions/workflows/ci.yml/badge.svg)](https://github.com/tggo/claude-agent-go/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/tggo/claude-agent-go.svg)](https://pkg.go.dev/github.com/tggo/claude-agent-go)
[![Go Report Card](https://goreportcard.com/badge/github.com/tggo/claude-agent-go)](https://goreportcard.com/report/github.com/tggo/claude-agent-go)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](./LICENSE)

**Build, run, debug and test Claude Code agents from one typed Go API: locally,
in containers, or across a fleet of machines.**

`claude-agent-go` drives the `claude` binary as a subprocess. It does **not**
reimplement the agent loop, so you get the upstream models and tools for free. On
top of the CLI it adds:

- **Core client.** One-shot and interactive runs, in-process Go tools,
  permission and hook callbacks, inline subagents, streaming, retries with cost
  accounting.
- **Execution graphs.** Plan, code, review and fix loops, parallel fan-out, human
  review, and **durable runs** that survive a crash (`Recover`, `Fork`).
- **A debugger.** `graphweb`, a live and replay web UI for graph runs, plus
  recordings you can replay offline and free.
- **Evals and a test kit.** Trajectory matching, ROUGE, LLM judges, pass@k, user
  simulation, fake CLI binaries, stream invariants, golden replays.
- **Remote execution.** Local, `docker exec`, `docker run` and `ssh` transports
  that really stop the remote agent on cancel, with a preflight check.
- **Sandboxes.** Run each agent isolated in Docker, Apple `container` or an
  sbx microVM: only its workspace and listed folders, only allow-listed hosts,
  and the API key held outside the box. Agents on one machine stop fighting.
- **Safety.** A rule-based permission policy, a bearer-token MCP server, spend
  caps, fuzz-tested parsers.

```go
// one line moves the agent off your laptop:
r := runner.New(runner.WithTransport(transport.SSH{Host: "gpu-box"}))
res, _ := r.RunJSON(ctx, runner.Input{Prompt: "Run the test suite and summarize failures."})
```

- **Zero external runtime dependencies** beyond the official MCP Go SDK (used
  only by `tools`). testify is test-only. Heavy integrations live in separate
  modules (`otel/`, `temporal/`).
- **Behaviorally verified** against the real `claude` binary: integration tests
  assert effects (a denied tool that does not write, a subagent whose prompt
  reaches the answer, an ssh/docker run that actually reaches the binary).
- **>90% unit coverage** across every substantive package; 22 fuzz targets.

Contents: [Install](#install) · [Quick start](#quick-start) · [Core](#core) ·
[Graphs](#graphs) · [Debugging](#debugging) · [Evals](#evals) ·
[Testing your agents](#testing-your-agents) · [Transports](#transports) ·
[Sandboxes](#sandboxes) ·
[Observability](#observability) · [Examples](#examples)

## Install

As a library (Go 1.27+):

```sh
go get github.com/tggo/claude-agent-go@latest
```

Or the `cag` CLI, to run agents and inspect runs without writing Go:

```sh
go install github.com/tggo/claude-agent-go/cmd/cag@latest

cag run --transport ssh --host gpu-box "run the test suite and summarize failures"
cag fleet examples/cag/fleet.yaml        # a batch across a worker pool, from YAML
cag trace runs/ --open                   # HTML view of recorded runs
cag web --replay runs/journal.jsonl      # graph debugger on a recorded run
cag runs ./checkpoints                   # durable graph runs: running/crashed/paused/done
cag pause ./checkpoints <runID>          # stop a run before its next node (Recover continues it)
cag sessions .                           # Claude Code sessions of this repo: title, branches, busy/idle, gates
```

Both need the [`claude`](https://docs.claude.com/en/docs/claude-code) CLI on
`PATH` (2.1.196 or newer) and valid credentials.

## Quick start

```go
r := runner.New(runner.WithModel("sonnet"))
res, err := r.RunJSON(ctx, runner.Input{Prompt: "Summarize this repo in one line."})
if err != nil {
    log.Fatal(err)
}
fmt.Println(res.ResultText, res.TotalCostUSD, res.SessionID)
```

Try the examples: `go run ./examples/basic -prompt "Say hi"`.

| Package | What it does |
|---|---|
| `runner` | One-shot runs: `Run`, `RunJSON`, `RunStream` (+ `ProgressFunc`), retries, plugins, preflight. |
| `client` | Interactive multi-turn session and the control protocol (permissions, hooks, agents, skills). |
| `tools` | Expose Go functions to the agent as MCP tools, in-process; untyped or typed with schema inference. |
| `permissions` | Ordered allow/deny/ask rules for `can_use_tool`, in Claude Code's pattern syntax. |
| `graph` | Execution graphs: loops, fan-out, interrupt/resume, human review, durable runs, observers. |
| `graphweb` | Live and replay web UI for graph runs. |
| `eval` | Agent evals: trajectories, ROUGE, judges, pass@k, user simulation, `go test` integration. |
| `recording` | JSONL run recordings and `ReplayTransport` for offline replay. |
| `clitest` | Fake `claude` binaries for your own tests. |
| `claudecli` | Output types and parsers; `CheckInvariants` for stream sanity. |
| `transport` | How the binary is launched: local, `docker exec`, `docker run`, `ssh`; teardown and preflight. |
| `fleet`, `budget` | A worker pool over git worktrees; cross-run spend tracking. |
| `mcp`, `workspace`, `signal` | MCP config files, project/worktree dirs, marker-agnostic outcome detection. |
| `otel/` (own module) | OpenTelemetry adapters for runner and graph observers. |

## Core

### Runner: one-shot runs

`Run` returns text, `RunJSON` adds metadata (cost, tokens, session, turns), and
`RunStream` calls you back for every event. A stream that ends without a `result`
event comes back as `*runner.TruncatedStreamError` with the session ID and the
partial text, and `RunStreamWithRetry` with `RetryPolicy{Resume: true}` continues
that session via `--resume` instead of starting over.

Transient failures (rate limits, `overloaded`, 5xx, timeouts) are retried with
exponential backoff that honors `retry-after`. The cost of **every** attempt is
accumulated into `Result.TotalCostUSD`, and `MaxSpendUSD` stops retrying once the
cumulative spend hits the cap. Each attempt also runs with `--max-budget-usd`
lowered to what the cap has left, so one attempt cannot spend past it:

```go
res, err := r.RunJSONWithRetry(ctx, in, runner.RetryPolicy{
    MaxAttempts: 4,
    MaxSpendUSD: 0.50, // never spend more than $0.50 across retries
    OnRetry: func(ri runner.RetryInfo) {
        log.Printf("attempt %d failed; spent $%.4f so far", ri.Attempt, ri.SpentUSD)
    },
})
// res.Attempts, res.TotalCostUSD (cumulative across all attempts)
```

Every `claude -p` is a new session, and its first request carries everything
your `~/.claude` has: tools, MCP servers, plugins, hooks, skills. On CLI
2.1.332 that is ~38k tokens for "say ok", and some of it varies between
launches, so the prompt cache misses every time. `WithMinimal()` passes
`--bare --strict-mcp-config --exclude-dynamic-system-prompt-sections`. The
prefix drops to ~1.8k tokens and stays identical across launches, so the next
run within the cache's 5 minutes reads it from the cache, also from another
process or another workspace:

| `claude -p "say ok"`, haiku | prefix | 2nd launch | cost |
|---|---|---|---|
| default | 38 487 | written again | $0.0048 |
| `WithMinimal()` | 1 789 | read from cache | $0.00002 |

```go
r := runner.New(runner.WithMinimal(), runner.WithEnv("ANTHROPIC_API_KEY="+key))
```

It changes what the agent has: only Bash, Edit and Read, no CLAUDE.md, auto
memory, hooks, plugins or MCP unless you pass them (`Input.AddDirs`,
`SystemPrompt`, `MCPConfigPath`, `--tools` in `ExtraArgs`), and auth only by
`ANTHROPIC_API_KEY` (no OAuth login). graphweb shows the cache hit rate per
node and flags a `cache miss`, so you can see where the prefix changes.

### Client: interactive sessions

```go
c, _ := client.New(ctx, client.Config{Model: "sonnet"})
defer c.Close()

c.Query(ctx, "Remember the number 7.", nil)
t2, _ := c.Query(ctx, "What number did I say?", nil) // t2.Text recalls "7"
```

`client.Config.OnAskUser` answers the CLI's built-in `AskUserQuestion` tool from
your code (Slack, a web form, stdin via `client.AnswerFromStdin`).

#### Long-lived sessions a host keeps open

A chat server, a runner daemon or a bot keeps one conversation open for days:
`client.Session` starts `claude` on the first message and again with
`--resume <same id>` after the process died or was stopped for being idle.
Every line the CLI writes, every message sent, permission requests and process
starts and exits come in order on `OnEvent`, also between turns:

```go
dir, _ := client.ProjectDir(workDir) // the lock sits next to the transcript
s, _ := client.OpenSession(client.SessionConfig{
    ID:          sessionID, // a UUID you keep; client.NewSessionID() makes one
    Existing:    true,      // it has a transcript already: open it with --resume
    IdleTimeout: 10 * time.Minute,
    LockDir:     dir,
    Config: client.Config{
        WorkDir:         workDir,
        ApprovalTimeout: client.NoTimeout, // a person answers CanUseTool, maybe hours later
        CanUseTool:      askInTheWebUI,
        OnEvent:         func(e client.Event) { hub.Publish(sessionID, e) },
    },
})
defer s.Close()

_ = s.Send(ctx, "add a test for the parser") // returns at once; the reply comes on OnEvent
_ = s.Send(ctx, "and run it")                // sent while the turn runs: usually steers that turn
history, _ := s.History(sessions.HistoryOptions{}) // for a UI that connects late
_ = history
```

Facts this relies on, checked against CLI 2.1.352 by integration tests:

- A message sent while a turn runs is handed to the model at the turn's next
  step, and the turn ends with one result for both. If the turn has no next
  step (no tool call left), the message starts a turn of its own. The SDK runs
  the CLI with `--replay-user-messages`, whose echo of each message says which
  it was: `EventAccepted`, with `Steer` set for a folded message. `Query`
  answers with the result of the turn that holds its own message, never an
  earlier one.
- The CLI waits for a `can_use_tool` answer as long as it takes. When
  `ApprovalTimeout` runs out the SDK answers with a deny (`ApprovalTimeoutMessage`),
  never an allow, and the turn goes on. If the SDK answered with a protocol error
  instead, the CLI would turn it into an error tool result and not run the tool.
- Interrupting a turn while an approval is pending makes the CLI send
  `control_cancel_request`; the callback's context is then cancelled.

**Hand-over to a terminal.** `s.Release(ctx)` interrupts a running turn, closes the
process cleanly and drops the session's lock. `cag attach <id>` takes the lock and
runs `claude --resume <id>` on your terminal; while it runs, `s.Send` returns a
`*client.HeldError` (`errors.Is(err, client.ErrHeldElsewhere)`) and starts nothing.
When you exit, the next `Send` (or `s.Reacquire`) resumes the session with your
terminal turns in it. The lock is advisory: a plain `claude --resume` does not look
at it. Try it all from stdin with `go run ./examples/chat-host`.

**Sub-agents.** A sub-agent the agent starts with the Agent tool runs in the
background unless the call says `run_in_background: false`: the turn ends while it
works, its lines carry `StreamEvent.AgentID` (and `ParentToolUseID`), and when it
ends the CLI takes a turn by itself, with no message from you. `c.Tasks()` lists the
tasks running, `StreamEvent.Task()` decodes their `task_*` lines, `c.StopTask(ctx, id)`
stops one, and `Busy`/`Active` cover the CLI's own turn too. A `Session` is not
stopped for idleness while a task runs, and its Stop/Release interrupt first:
closing stdin alone would make the CLI wait for every sub-agent before it exits.

Inline subagents are defined from Go, no `.claude/agents` files:

```go
c, _ := client.New(ctx, client.Config{
    Agents: map[string]client.AgentDefinition{
        "security-reviewer": {
            Description: "Reviews diffs for vulnerabilities.",
            Prompt:      "You are a security auditor. Be terse.",
            Tools:       []string{"Read", "Grep"},
            Model:       "opus",
        },
    },
})
```

### Host: many sessions for a chat server

`host` keeps many long-lived sessions in one process behind a provider-neutral
`Session` interface (`host/claudehost` adapts `client.Session`; `host/hosttest` is
an in-memory fake plus the conformance suite a provider must pass). It caps live
processes, stops idle ones, keeps every session in a registry on disk so a host
restart resumes them, numbers each session's events so a reconnecting UI replays
what it missed, and refuses new turns past a spend cap.

```go
reg, _ := host.OpenRegistry("state/registry")
h, _ := host.New(host.Config{
    Registry: reg, MaxLive: 4, IdleAfter: 10 * time.Minute,
    Budget: budget.New(5), // USD for the whole host
    Open: func(spec host.Spec) (host.Session, error) {
        return claudehost.Open(claudehost.Config{SessionConfig: client.SessionConfig{
            ID: spec.ID, Existing: spec.Existing,
            Config: client.Config{Model: spec.Model, WorkDir: spec.WorkDir},
        }})
    },
})
s, _ := h.Create(host.Spec{ID: client.NewSessionID(), Model: "haiku",
    Worktree: &host.Worktree{Repo: "."}, MaxCostUSD: 0.50})
events, _ := s.Events(ctx, lastSeenSeq) // replay after lastSeenSeq, then live; *host.GapError if too old
_ = h.Send(ctx, s.ID(), "fix the failing test")
for e := range events {
    if e.Kind == host.EventApproval {
        _ = s.Approve(ctx, e.Approval.ID, host.Decision{Allow: true})
    }
}
_ = h.SetModel(ctx, s.ID(), "sonnet") // the next turn runs on sonnet, no restart
```

Sub-agents show up as `host.EventTask` events (started, progress, ended with a
status and a summary), their text and tool calls carry `Event.Agent`, and their
approvals `Approval.AgentID`. While one runs the session is busy, so eviction
leaves it alone; `h.StopTask(ctx, id, taskID)` stops one, `Stop` stops them all.

Approvals open when the host stops are closed as cancelled on the next start,
never allowed. `transport.CapabilitiesOf` tells whether a transport can resume a
conversation in a later process; `claudehost.Open` refuses one that cannot (a
Docker sandbox needs a `transport.SessionMount`). `go run ./examples/session-host`
serves it all over HTTP + SSE for curl.

### Tools: your Go functions as MCP tools

The agent calls your Go functions during a run, with no separate server to deploy.
The in-process MCP server requires a random bearer token (401 otherwise);
`Config()` carries it for you.

```go
reg := tools.NewRegistry("calc")
tools.Register(reg, "add", "Add two integers",
    func(ctx context.Context, in struct{ A, B int }) (struct{ Sum int }, error) {
        return struct{ Sum int }{in.A + in.B}, nil
    })
mcpPath, closeFn, _ := reg.ServeMCP(dir) // serves and writes the --mcp-config file
defer closeFn()

r := runner.New(runner.WithAllowedTools("mcp__calc__add"))
res, _ := r.RunJSON(ctx, runner.Input{Prompt: "What is 2+3?", MCPConfigPath: mcpPath})
```

The untyped form is `tools.Serve(name, tools.Tool{...})`; see
[`examples/tools`](./examples/tools).

### Permissions and hooks

Decide allow or deny for every tool call, in Go:

```go
c, _ := client.New(ctx, client.Config{
    Model: "sonnet",
    CanUseTool: func(ctx context.Context, tool string, input json.RawMessage, _ client.PermissionContext) (client.PermissionResult, error) {
        if tool == "Bash" {
            return client.Deny("no shell in this session"), nil
        }
        return client.Allow(), nil
    },
})
```

Or declare a policy. Rules are ordered, the first match wins, and anything
unmatched is denied:

```go
p := &permissions.Policy{
    Rules: []permissions.Rule{
        permissions.Deny("Bash(rm *)", "no deleting"),
        permissions.Allow("Bash(git status*)"),
        permissions.Allow("mcp__calc__*"),
        permissions.Ask("Write", askUser),
    },
    Remember: true,
    Audit:    func(d permissions.Decision) { log.Printf("%s %s: %s", d.Tool, d.Effect, d.Rule) },
}
c, _ := client.New(ctx, client.Config{CanUseTool: p.CanUseTool()})
```

Shell tools (`Bash` and `Monitor`) are matched with shell awareness. Allow and Ask
rules match only when every segment of a compound command matches and the command
is plain words: no `$`, backticks, backslashes, globs, braces, parentheses,
redirections or `~` outside single quotes. Anything else falls through to the next
rule, usually the default deny, so `ls *.go` needs an Ask. Deny rules also see
commands nested in `$()`, backticks, subshells and groups, and see each segment
normalized: quotes and escapes removed, tabs collapsed, and leading redirections,
`NAME=value` assignments, keywords (`time`, `!`, `if`/`then`) and wrappers (`sudo`,
`env`, `xargs`, `nohup`, `nice`, `timeout`, `command`, ...) dropped, with `/bin/rm`
read as `rm`. For file tools, Allow never matches a path containing `..`, and Deny
sees the cleaned path. **Known limit:** Deny is lexical. It does not see a command
built at run time (`eval`, `sh -c "$x"`, aliases, functions), so do not make Deny
your only barrier, and Allow rules are not an OS sandbox.

Hooks run Go logic before or after a tool and can block it:

```go
c, _ := client.New(ctx, client.Config{
    Hooks: map[string][]client.HookMatcher{
        "PreToolUse": {{
            Matcher: "Bash",
            Callbacks: []client.HookCallback{
                func(ctx context.Context, input json.RawMessage, _ string) (json.RawMessage, error) {
                    return json.RawMessage(`{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"blocked"}}`), nil
                },
            },
        }},
    },
})
```

### Fleet and worktrees

Submit a batch of tasks (optionally a dependency DAG); the fleet spreads them
across a pool of workers, each task in its own git worktree, aggregating cost with
a spend cap. Give each worker a different transport and the same batch runs across
containers or hosts:

```go
f, _ := fleet.New(fleet.Config{
    Workers: []fleet.Worker{
        {Name: "host-a", Runner: runner.New(runner.WithTransport(transport.SSH{Host: "a"}))},
        {Name: "host-b", Runner: runner.New(runner.WithTransport(transport.SSH{Host: "b"}))},
    },
    Workspace:   ws, Repo: repoDir,          // one isolated worktree per task
    MaxSpendUSD: 5.00,                        // fleet-wide cap; each task gets a reserved share
    Retry:       &runner.RetryPolicy{MaxAttempts: 3},
})
rep, _ := f.Run(ctx, []fleet.Task{
    {ID: "build",  Input: runner.Input{Prompt: "..."}},
    {ID: "review", Input: runner.Input{Prompt: "..."}, DependsOn: []string{"build"}},
})
// rep.TotalCostUSD, rep.Failed, rep.Skipped
```

The `workspace` package gives any run an isolated checkout:

```go
ws := workspace.New(baseDir, nil)
wt, branch, _ := ws.CreateWorktree(ctx, repoDir, runID) // git worktree add -b temp/wt-<id>
defer ws.RemoveWorktree(ctx, repoDir, wt)

r.Run(ctx, runner.Input{WorkDir: wt, Prompt: "implement the change and commit it"})

// Before opening a PR: how does the worktree relate to its upstream and to base?
// Nothing is checked out; conflicts come from `git merge-tree --write-tree`.
st, _ := workspace.Status(ctx, wt, "origin/main")
// st.Unpushed (*int, nil without origin/<branch>), st.Uncommitted, st.Behind,
// st.Conflicts ([]string paths), st.MergeChecked (false on git < 2.38, see st.MergeError)
```

See [`examples/fleet`](./examples/fleet), [`examples/worktree`](./examples/worktree),
[`examples/worktree-parallel`](./examples/worktree-parallel),
[`examples/worktree-client`](./examples/worktree-client) and
[`examples/worktree-pr`](./examples/worktree-pr).

## Graphs

`graph` composes runs and plain Go steps into any flow. Below: plan, code, review,
with a review/fix loop that exits when the reviewer approves or gives up after
three rounds. Full version: [`examples/pipeline`](./examples/pipeline).

```go
g := graph.New[State]("coding")
g.AddNode("plan", graph.Agent(planner, buildPlan, savePlan))
g.AddNode("code", graph.Agent(coder, buildCode, nil))
g.AddNode("review", graph.Agent(reviewer, buildReview, saveReview))
g.AddNode("fix", graph.Agent(coder, buildFix, countRound))
g.AddNode("docs", graph.Agent(writer, buildDocs, saveDocs))
g.AddEdge(graph.Start, "plan").AddEdge("plan", "code").AddEdge("code", "review").
    AddEdge("fix", "review").AddEdge("docs", graph.End)
g.AddConditionalEdge("review", func(s *State) string {
    switch {
    case s.Approved:
        return "docs"
    case s.Rounds >= 3:
        return graph.End
    }
    return "fix"
}, "docs", "fix", graph.End)

run, err := g.Compile(graph.WithMaxSteps(20)) // validates every edge up front
st, report, err := run.Run(ctx, State{Task: task})
```

`Compile` validates the graph (`ErrInvalidGraph`) and `MaxSteps` guards loops.
`report` holds per-node duration, cost and errors; `run.Mermaid()` draws the graph.
`WithClone` is required when the state holds reference types.

### Parallel fan-out and groups

`AddParallel` runs branches on copies of the state and merges them. `Group` labels
a set of nodes as a stage, which `graphweb` draws as a collapsible box and
`Mermaid()` as a subgraph:

```go
g.AddParallel("checks", []string{"lint", "unit", "vuln"}, mergeChecks)
g.Group("verify", "lint", "unit", "vuln", "checks")
g.GroupWith("ship", graph.GroupOpts{Label: "Ship it", Collapsed: true}, "docs", "publish")
```

### A router in front of workflows: subgraphs

Build each workflow as its own `Graph[S]` and embed it with `AddSubgraph`. The
name is used like a node name in edges: an edge to it enters the workflow, and
the route out of it is taken where the workflow reaches `End`. A classifier
node picks one with a conditional edge:

```go
coding := graph.New[Task]("Coding").AddNode("plan", plan).AddNode("impl", impl).
	AddEdge(graph.Start, "plan").AddEdge("plan", "impl").AddEdge("impl", graph.End)

g := graph.New[Task]("support").
	AddAgentNode("classify", classify). // sets s.Kind, s.Confidence
	AddSubgraph("coding", coding).
	AddSubgraph("research", research).
	AddNode("answer", answer).
	AddEdge(graph.Start, "classify").
	AddConditionalEdge("classify", func(s *Task) string { return s.Kind }, "coding", "research", "answer").
	AddEdge("coding", graph.End).AddEdge("research", graph.End).AddEdge("answer", graph.End)
```

`Compile` copies the workflow's nodes in as `coding/plan`, `coding/impl` and puts
them in a group named `coding`, labelled with the workflow's graph name. graphweb
draws it as one collapsible box, durable runs checkpoint, pause and `Recover`
inside it like anywhere else, and a workflow can be embedded more than once or
inside another one (inner groups fold into the outer box). Each workflow shares
the parent's state type.

graphweb's **board** (button or `b`) shows every run of the graph in the column
of the workflow it was routed to, with its status and where it is. A card's
title, `confidence` (0..1 or 0..100) and `tags` come from the run's state when
it has fields by those names (`title`, `task`, `subject`, `name`, `query`,
`prompt` or `input` for the title). `go run ./examples/router` shows both.

### Interrupt, resume and human review

A node can stop the graph to ask a question. `Run` returns `*graph.Interrupted[S]`
with a JSON-serializable checkpoint, and `Resume` continues from it:

```go
// in a node:
return graph.Interrupt("which output format?")

// in the caller:
var it *graph.Interrupted[State]
if errors.As(err, &it) {
    st, report, err = run.Resume(ctx, it.Checkpoint, "markdown") // graph.Answer(ctx) in the node
}
```

`graph.InterruptChoice(question, "coding", "research", "answer")` asks the same way
but names the answers it accepts: `Interrupted.Options` lists them, a durable log
keeps them for `Recover`, and graphweb shows a button per option instead of yes/no.
The answer is still a string, so the node checks it as before.

`graph.InterruptReview(question, items)` pauses on a list of items (files, images)
for a human to approve or comment on; the node reads the verdict with
`graph.ReviewAnswer(ctx)`. A node can also publish files it produced with
`graph.EmitArtifact(ctx, graph.Artifact{Name: "p03", Path: abs, Caption: "panel 3"})`;
`graphweb` shows images as thumbnails and a run-wide gallery. Runnable demo:
`go run ./examples/artifacts`.

### Durable runs: crash, recover, fork

Give the graph a checkpoint store and every node commit is appended to a log
before the run moves on. State must survive a JSON round trip.

```go
store, _ := graph.FileStore("./checkpoints") // or graph.MemStore(), or your own (examples/pgstore)
run, _ := g.Compile(graph.WithCheckpointStore(store))

st, report, err := run.Run(ctx, State{Task: task}) // report.RunID names the run
```

After a crash, **recover** by run ID, in a fresh process. The run restarts at the
node that was in flight. If that node was an agent, its CLI session is resumed with
`--resume` and a "continue where you left off" prompt (`graph.WithRecoverPrompt`
sets your own), so tokens already spent are not wasted:

```go
st, report, err := run.Recover(ctx, runID)
```

A node that was in flight runs again from its top, so nodes with side effects must
be idempotent. `graph.IdempotencyKey(ctx)` is the same on the first attempt and on
the re-run, and different on each loop iteration; pass it to the external system:

```go
func charge(ctx context.Context, s *State) error {
    return payments.Charge(ctx, s.Amount, graph.IdempotencyKey(ctx))
}
```

**Fork** copies a run's history up to a commit, optionally edits the state, and
continues under a new run ID. That is rollback and what-if in one call, and the
original run is never rewritten (find the `Seq` with `cag runs <dir> <runID>`):

```go
st, report, err := run.Fork(ctx, "run-1", 12, "run-1-retry", func(s *State) { s.Rounds = 0 })
```

Recover and Fork refuse a graph that changed since the run started
(`graph.ErrTopologyChanged`) unless you compile with `graph.AllowTopologyChange()`.
A parallel node commits as a whole, so a crash inside a fan-out re-runs every
branch. `cag runs <dir>` lists runs as running, crashed, paused or done.

**Pause** a run from outside, between two nodes, to debug it. The node that is
running finishes and commits, then the run stops with `graph.ErrPaused` and a
`pause` record instead of failing. Fix the code, rebuild, and `Recover` continues
the same run with the new binary. The nodes before the pause do not run again,
and the node after it runs with the fix (a change to the graph's shape still
needs `AllowTopologyChange`):

```go
run, _ := g.Compile(graph.WithCheckpointStore(store),
    graph.WithPauseSignal(graph.FilePause{Dir: "./checkpoints"}))
// elsewhere: `cag pause ./checkpoints <runID>`, or graph.FilePause{...}.Request(runID)
_, _, err := run.Run(ctx, State{Task: task})
if errors.Is(err, graph.ErrPaused) {
    // inspect `cag runs ./checkpoints <runID>`, fix, rebuild, then: run.Recover(ctx, runID)
}
```

`graph.FilePause` works across processes on one machine; `graph.MemPause` is
the in-process one (a UI handler or a supervisor goroutine calls
`Request(runID)`). `graph.PauseSignal` is a two-method interface, so a pause can
also come from a database or a queue. To have an agent look after runs (wake on a failure,
fix, recover, or hand over to a person), see [docs/babysitter.md](./docs/babysitter.md).
Examples: [`examples/pizza`](./examples/pizza) with `-store DIR` and
`-recover last`, and [`examples/pgstore`](./examples/pgstore), a Postgres
`CheckpointStore` over `database/sql`.

### Observers

`graph.WithObserver(obs)` takes a two-method `Observer`. It is probed with type
assertions for optional interfaces, so implement any subset: `RunObserver`,
`EdgeObserver`, `StateObserver` (state before/after each node), `ResumeObserver`,
`Gate` (block before a node: breakpoints), `AgentObserver`, `AgentInputObserver`
and `ArtifactObserver`. `StepInfo` carries `RunID` and `Attempt`, and
`run.Topology()` exposes the static graph for visualisers.

### Durable runs on Temporal

`temporal/` is a separate module (`go get github.com/tggo/claude-agent-go/temporal`),
so the core takes no Temporal dependency. Each node runs as a Temporal activity and
the control loop is a workflow. A worker crash re-runs only the node in flight, and
an agent node continues its Claude session (`--resume`) instead of starting over.
Interrupts are the `answer` signal plus a `pending` query.

```go
r, _ := g.Compile()
w := worker.New(c, temporal.TaskQueue(r), worker.Options{})
temporal.Register(w, r, temporal.WithHeartbeat(30*time.Second, 10*time.Second))

run, _ := temporal.Start(ctx, c, r, State{}, temporal.StartOptions{ID: "job-1"})
final, res, err := temporal.Wait[State](ctx, run)
// graph.Interrupt pauses the workflow; temporal.Answer(ctx, c, "job-1", "yes") resumes it.
```

State must be JSON-serializable. `graph.IdempotencyKey` is `workflowID:node:step`.
Verified by integration tests against `temporal server start-dev`, including a
worker SIGKILLed mid-activity. Limits: no continue-as-new yet, and the cost of a
failed attempt is not in the report. The engine hook is `Runnable.Step`, which
executes one node and its route so an external engine can own the loop.

## Debugging

### graphweb: live and replay web UI

![graphweb replaying a 16-node video pipeline with grouped stages and a revise loop](docs/img/graphweb.png)

`graphweb` shows a graph run as it happens, or replays a recorded one: the
topology with stages, a timeline of each node's agent events, state diffs, the
effective config of the runner (secret-free, from `runner.Effective`), costs, loop
counters and artifacts. Live runs also take breakpoints and answer interrupts and
reviews in the browser.

Above the graph, a strip shows the run's duration, cost, tokens, model calls, tool
calls and errors. Each agent node is a card with its model, a status pill, its
task, and one row per tool call. Every row has a small gantt bar on the node's
time axis, so you see both how long a call took and which calls overlapped. Click
a row to see the call's result and input in the card. A node that only observes
others (a budget guard, an inspector) can be declared with
`g.Watch("inspector", "orchestrator")`: the UI links the two with a dashed line,
and nothing changes for the run itself.

```go
srv, _ := graphweb.New(graphweb.WithJournal("run.jsonl")) // the journal makes it replayable
url, _ := srv.Start(ctx, "127.0.0.1:8799")
fmt.Println("open", url)

run, _ := g.Compile(graph.WithObserver(srv))
st, report, err := graphweb.RunInteractive(ctx, run, State{Task: task}, srv)
```

Replay later, offline, from a journal or from a durable checkpoint store:

```sh
cag web --replay run.jsonl --open
cag web --replay ./checkpoints --run <runID>
go run ./examples/pipeline -web 127.0.0.1:8799     # live, in the examples
```

The UI has snake, left-to-right and top-to-bottom layouts, automatic stages,
collapsible groups, a follow camera, a minimap and keyboard navigation. It binds to
loopback and checks the Host header; a random token guards the control endpoints.
From a store, `graphweb.NewReplayStore` rebuilds the run from state diffs, costs
and routing (the durable log carries no model messages).

#### Theme and embedding

The page is coloured by role tokens, in a light and a dark default that follow
`prefers-color-scheme` (force one with `WithThemeMode`, `?theme=dark` or a
`data-theme` attribute on `<html>`). A host sets only the roles it cares about, and
the edges, bars and tints derive from them. The page loads no web font and no
stylesheet from outside.

| Token | Colours |
|---|---|
| `bg` | page background |
| `surface` | header, side panel, node boxes |
| `raised` | buttons, inputs, chips (a step above `surface`) |
| `line` | borders, dividers, the dot grid |
| `text`, `muted`, `faint` | main, secondary and tertiary text |
| `accent` | selection, running, links, primary buttons |
| `ok`, `warn`, `bad`, `info` | done, waiting or paused, failed, web tools |
| `ui`, `mono` | font stacks of the interface and of code and numbers |

```go
srv, _ := graphweb.NewReplay("runs/x/journal.jsonl",
	graphweb.WithTheme(map[string]string{"bg": "#111", "accent": "#7c5cff"}), // both themes
	graphweb.WithFonts(`"Inter",system-ui,sans-serif`, ""),                  // "" keeps the default
	graphweb.WithStylesheet(`.pill{text-transform:none}`),                    // after the built-in CSS
	graphweb.WithEmbed(),                                                     // no brand, slim header
	graphweb.WithStatusPill(false),                                           // the host shows its own verdict
	graphweb.WithLogHeight(120),                                              // or WithLogCollapsed()
	graphweb.WithBasePath("/runs/x/graph/"),                                  // where Handler is mounted
	graphweb.WithAllowedHosts("10.0.0.5"),                              // a LAN name through the Host guard
)
mux := http.NewServeMux()
mux.Handle("/runs/x/graph/", srv.Handler())
```

`New`, `NewReplay` and `NewReplayStore` take the options and return an error for a
token value that is not plain CSS (`;`, braces, `<`, comments) so nothing can
leave its declaration; `WithStylesheet` escapes every `<`, so `</style>` cannot end
its element. Replay stays read-only under a prefix.

To list runs without the UI, `graphweb.Summarize` reads a journal into a plain
struct with JSON tags (`graphweb.RunSummary`): graph name, status, start, end,
duration, cost, tokens when the agents reported them, the error, and per node its
status, duration, cost, attempts and error. A journal of a run still going or
crashed gives status `running` (or `waiting` on an open interrupt) and
`last_event`, so the host can judge staleness; an empty or headless journal gives
`unknown`.

```go
sum, err := graphweb.Summarize("runs/x/journal.jsonl")
if err == nil {
	fmt.Println(sum.Graph, sum.Status, sum.DurationMS, sum.CostUSD)
	for _, n := range sum.Nodes {
		fmt.Println(" ", n.Name, n.Status, n.Attempts, n.Error)
	}
}
```

### Traces and recordings

Record every stream run to JSONL, then replay it offline and free:

```go
r := runner.New(runner.WithRecorder(recording.Dir("runs/"))) // one 0600 JSONL per run
// later, offline:
replay := runner.New(runner.WithTransport(recording.ReplayTransport{Path: "runs/x.jsonl"}))
```

`cag trace runs/ --open` renders a self-contained HTML page: the graph, a per-node
summary table, and a timeline of text, thinking, tool calls with inputs, results
and durations. One recording file is a replay fixture, an eval golden and a
`cag trace` input.

### Local Claude Code sessions

`sessions` reads the transcripts Claude Code keeps in `~/.claude/projects/<slug>/*.jsonl`
(read-only) and tells you what each session is doing: title, branches (the
`gitBranch` field plus branches a Bash command creates or pushes), the first
prompt, the agent's last words, activity bursts, and "gates" (git commit, git
push and test commands, each with duration and ok). Subagent transcripts
(`<session>/subagents/*.jsonl`) are folded into their parent. A `Reader` caches
parsed files by mtime and size, so polling re-reads only what grew.

```go
rd := &sessions.Reader{} // Root "" = ~/.claude/projects
list, err := rd.List(time.Now().Add(-24*time.Hour), "/code/myrepo") // since, repo (cwd under it)
if err != nil {
	log.Fatal(err)
}
running, _ := sessions.RunningCommands(ctx) // commands Claude Code started that run now, by cwd
busy := sessions.Busy(list, running, time.Now(), 2*time.Minute)
for _, s := range list {
	fmt.Println(s.Title, s.Branches, s.Last, busy[s.ID], len(s.Gates))
}
```

`sessions.History(path, opts)` returns one session's conversation in order as
typed messages (user prompts, assistant replies with their tool calls; tool output
only with `ToolOutput`); `sessions.TranscriptPath(root, workDir, id)` finds the file.

`RunningCommands` finds the shells Claude Code started for Bash calls (macOS:
`lsof` + `ps`; Linux: `/proc` + `ps`) and returns the agent's command per
working directory; `sessions.CommandsIn(worktree, running)` narrows it to one
worktree. `cag sessions [dir]` prints the table.

## Evals

`eval` scores agents the way you would test any other code:

```go
eval.RunT(t, set, eval.RunnerAgent(r, build), eval.Criteria{
    TrajectoryThreshold: eval.Threshold(1.0),   // expected tools: Exact / InOrder / AnyOrder
    ResponseMatch:       eval.Threshold(0.3),   // ROUGE-L against the reference
    Judge:               eval.ClaudeJudge(judgeRunner, eval.JudgeSamples(3)), // median of 3
    MaxCostUSD:          0.50,
})
```

- **Trajectory:** `Exact`, `InOrder`, `AnyOrder`, `IgnoreArgs`, `ArgsSubset`.
- **Response:** ROUGE-1 and ROUGE-L, `Contains` and regex checks.
- **Judge:** `ClaudeJudge` with `JudgeSamples(n)` for a median over n runs, and
  **rubrics** (`Case.Rubrics`), each graded yes/no with a per-rubric breakdown.
- **Flaky agents:** `WithRepeats(n)` with `PassRate(f)` / `Criteria.MinPassRate`
  for pass-rate verdicts (`4/5` in the report), and `PassAtK`.
- **User simulation:** `UserSim`, `ScriptedUser`, `LLMUser`, `Conversation`, and
  `Session` / `ClientSession` for multi-turn evals.
- **Budgets and metrics:** cost, tool calls, duration; tokens, inferences, model
  vs tool time. JSON eval sets, `RunT` for `go test`.
- **Goldens:** `CaseFromRecording` turns a real run into a case, and
  `FromRecordingDir` evaluates a whole graph run, one recording per node.

## Testing your agents

Unit tests must not need credentials. `clitest` writes fake `claude` binaries:

```go
bin := clitest.FakeCLI(t,
    clitest.Init("sess-1"),
    clitest.ToolUse("t1", "Read", `{"file_path":"a.txt"}`),
    clitest.ToolResult("t1", "hello"),
    clitest.Result("done", 0.01),
)
r := runner.New(runner.WithBinary(bin))
```

`clitest.FromRecording` turns a recorded run into a fake CLI, and `clitest.Args` /
`clitest.Stdin` assert what the SDK sent. `claudecli.CheckInvariants(events)` checks
a stream for tool_use/tool_result pairing, a single final `result` and a consistent
session ID. Replay a golden recording through `recording.ReplayTransport` to test a
whole graph offline ([`examples/pipeline`](./examples/pipeline) and
[`examples/pizza`](./examples/pizza) do this). Anything that needs the real binary
goes behind `//go:build integration`.

## Transports

By default the SDK runs `claude` locally. The `transport` package launches it
elsewhere without changing any other code:

```go
// inside a running container
r := runner.New(runner.WithTransport(transport.DockerExec{Container: "agent-box"}))

// an ephemeral container per run
r = runner.New(runner.WithTransport(transport.DockerRun{Image: "my-agent:latest"}))

// on a remote host
r = runner.New(runner.WithTransport(transport.SSH{Host: "user@server"}))

// on a runserver (cmd/cag-runserver), over HTTP
r = runner.New(runner.WithTransport(transport.Remote{URL: "http://127.0.0.1:8090", Secret: secret}))
```

**Runserver.** `cmd/cag-runserver` (image: `runserver/Dockerfile`) serves runs
over HTTP with a shared secret and a cap on concurrent runs. Stdin, stdout,
the exit code and cancel all cross the wire, so `runner` and `client` work
unchanged through `transport.Remote`. Build your own with
`runserver.Handler(runserver.Config{Secret: s, Transport: sandbox})` to put
every run in a sandbox whose network cannot reach the server's port.

**Teardown.** `SSH`, `DockerExec` and `DockerRun` implement `transport.Terminator`:
on cancel, timeout, plugin abort or `client.Close` the remote `claude` (and its
children) is stopped with SIGTERM then SIGKILL, not just the local proxy. Each run
gets a `CommandOpts.RunID`, exported as `CAG_RUN_ID` remotely; `DockerRun`
names its container `cag-<runid>`.

**Preflight.** Check the target before a run is paid for:

```go
r := runner.New(runner.WithTransport(t), runner.WithPreflight(true))
// or explicitly:
info, err := r.Preflight(ctx) // info.Version, info.AuthMethod
if errors.Is(err, runner.ErrClaudeNotFound) || errors.Is(err, runner.ErrCLITooOld) || errors.Is(err, runner.ErrNotAuthenticated) {
    log.Fatal(err)
}
```

`transport.Preflight(ctx, t, transport.PreflightOptions{CheckAuth: true})` is the
transport-level form. Credentials are checked locally and never against the API,
so no tokens are spent.

In-process `tools` serve on the host's localhost. Reach them from a remote agent
with `tools.Server.ConfigForHost` plus `tools.DockerHostGateway()` (docker) or
`tools.SSHReverseTunnel()` (ssh). The remote `claude` needs its own credentials.
See [`examples/transport`](./examples/transport).

## Sandboxes

Give each agent its own isolated box. It sees only its workspace and the
folders you list, reaches only the hosts you allow, and never holds your key:
a gateway (or sbx's proxy) adds it on the way out. Parallel agents on one
machine keep their own resources and dependencies.

```go
sb := transport.Sandbox{
	Name:      transport.NameFor("agent", repo),
	Image:     "claude-agent-go/agent:2.1.332",
	Workspace: transport.Workspace{HostPath: repo},
	Mounts:    []transport.Mount{{HostPath: docs}}, // read-only
	Network:   transport.Network{Mode: transport.NetAllow, Allow: transport.AnthropicHosts},
}
r := runner.New(runner.WithTransport(transport.DockerSandbox{
	Sandbox:      sb,
	Routes:       []transport.GatewayRoute{transport.AnthropicRoute(key)},
	GatewayImage: transport.DefaultGatewayImage,
}))
```

| Backend | Boundary | Allow-list and secrets |
|---|---|---|
| `DockerSandbox` | container (Docker Engine API) | internal network + `cmd/cag-gateway` |
| `AppleSandbox` | a VM per container (Apple `container`) | the same gateway, agent pinned to one route |
| `SbxSandbox` | a microVM per sandbox (sbx) | sbx's own policy and proxy |

Hardened by default: non-root user, read-only root, no capabilities, no
network, CPU/memory/pids caps. `transport.KnowledgeMounts(~/.claude, sandbox)`
carries your user CLAUDE.md, this project's memory and your skills in,
read-only, so the agent knows what it knows locally. Every claim is an integration test against
the real runtime. See [docs/sandboxes.md](docs/sandboxes.md) for the
differences and when to pick which.

## Observability

`WithObserver` emits a `RunRecord` after every run (cost, tokens, turns, transport,
duration, error), and is dependency-free. The `otel/` module bridges it to
OpenTelemetry without the core taking the dependency:

```go
// go get github.com/tggo/claude-agent-go/otel  (separate module)
r := runner.New(runner.WithObserver(otel.NewObserver(tracer)))   // one span per run
run, _ := g.Compile(graph.WithObserver(otel.NewGraphObserver(tracer))) // one span per node
```

**Plugins** hook the run lifecycle (`BeforeRun`, `EventPlugin`, `AfterRun`;
`runner.WithPlugins`). The built-in `runner.NewSpendCap(maxUSD)` refuses runs once
cumulative spend hits the cap; pair it with a per-run `WithMaxBudgetUSD`. For a
fleet-wide budget with warn/exceed callbacks, use `budget.Tracker`.

## Examples

See [`examples/`](./examples). Run one with `go run ./examples/basic -prompt "Say hi"`.

| Example | Shows |
|---|---|
| `basic` | one-shot `RunJSON` with cost/session metadata |
| `stream` | `RunStream` with a progress callback |
| `tools` | the agent calling an in-process Go tool |
| `interactive` | a multi-turn `client` session with memory |
| `chat-host` | a `client.Session` driven from stdin: async send and steering, approvals you answer, restart after a kill, idle stop, hand-over to `cag attach`, history |
| `session-host` | the `host` package over HTTP + SSE with a bearer secret: many sessions, replay from a seq, approvals by id, model/mode changes, sessions kept across a server restart |
| `permissions` | a `can_use_tool` allow/deny callback |
| `hooks` | a `PreToolUse` hook that blocks a command |
| `agents` | an inline subagent delegated to via Task |
| `worktree`, `worktree-parallel`, `worktree-client`, `worktree-pr` | isolated worktrees: one run, N concurrent agents, an interactive session, a pushed branch and PR |
| `transport` | the same agent locally, in a container, or on a remote host |
| `knowledge-transfer` | an eval of how much of your `~/.claude` (CLAUDE.md, memory, skills) an agent keeps in a sandbox, bare vs with `KnowledgeMounts` |
| `retry` | transient-failure retries with cost accumulation and a spend cap |
| `fleet` | tasks across workers, one worktree each, a dependency DAG and a spend cap |
| `pipeline` | a graph of real agents: plan, code, review/fix loop, docs; approval via a Go tool, pause for clarification, recordings, `cag trace`, an eval, `-web` |
| `pizza` | a human-in-the-loop order agent over mocked services; live view, `-replay`, `-web`, durable `-store` / `-recover`, a 4-scenario eval |
| `artifacts` | a graph whose nodes emit files, shown in graphweb |
| `pgstore` | a Postgres `graph.CheckpointStore` |

## Feature coverage vs the Python SDK

| Capability | Status |
|---|---|
| `query` / JSON / stream + cost/session/token metadata | yes |
| Interactive multi-turn client | yes |
| In-process tools (untyped + typed generics) | yes |
| `can_use_tool` permission callbacks | yes |
| Hook callbacks (PreToolUse decisions, blocking) | yes |
| Inline subagents + skills allowlist | yes |
| Partial / token streaming + interrupt with ack | yes |
| resume / continue / permission-mode / add-dir / settings | yes |
| External MCP servers | yes |

Every row has an integration test that asserts the behavior against the real
binary. **Go-native extras:** typed tools with schema inference, a single static
binary with no runtime, and `context.Context` cancellation throughout.

## Development

```sh
go test ./...                    # unit (fake CLI, no credentials)
go test -tags integration ./...  # real claude (needs PATH + credentials; costs money)
scripts/fuzz.sh 10s              # every native fuzz target, 10s each
```

## License

MIT
