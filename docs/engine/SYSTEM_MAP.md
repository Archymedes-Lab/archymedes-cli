# System map

How Friday works, end to end: every program in the repository, how a request travels through
them, what is kept on disk, and where the tokens, the money and the time go. Each part names the
file to open. The deeper documents are linked where they exist; this one is the whole picture.

- [The programs](#the-programs)
- [Which engine runs a session](#which-engine-runs-a-session)
- [Starting up](#starting-up)
- [One turn on the Go engine](#one-turn-on-the-go-engine)
- [One step of the loop](#one-step-of-the-loop)
- [Tools](#tools)
- [Approvals and safety](#approvals-and-safety)
- [Sub-agents](#sub-agents)
- [Context: what the model is sent](#context-what-the-model-is-sent)
- [Prompt caching](#prompt-caching)
- [What is kept on disk](#what-is-kept-on-disk)
- [The TypeScript engine](#the-typescript-engine)
- [Claude Code and Codex as engines](#claude-code-and-codex-as-engines)
- [The other programs](#the-other-programs)
- [Where the cost goes](#where-the-cost-goes)
- [Known costs not yet removed](#known-costs-not-yet-removed)

## The programs

```
friday (one Go binary, cmd/friday)
│
├─ internal/tui ............ the interface: chat, apps, dialogs, approvals, wallpapers
│     │  internal/acp ...... the ACP client the interface talks through (one client, any engine)
│     ▼  two io.Pipes in-process, or stdin/stdout for `friday acp`
├─ internal/core/server .... ACP methods and `_archymedes/*` events
│     └─ internal/core/agents ... one Session per conversation: turns in order, sub-agents
│           ├─ core/loop ........ one run: model call, tools, inbox, retries, compaction
│           ├─ core/llm ......... provider and model; native Anthropic, Fantasy for the rest
│           ├─ core/tools ....... the built-in tools on the local workspace
│           ├─ core/tool ........ what a tool is; the catalog and tool_search
│           ├─ core/policy ...... modes, the approval ledger, the safety screen, command rules
│           ├─ core/gate ........ proof before done; tests first
│           ├─ core/thread ...... the session on disk
│           ├─ core/checkpoint .. a git snapshot per turn, for /undo
│           ├─ core/mcp, hooks, skills, lsp, roles, advise, settings
│           └─ core/claude, core/codex ... sessions run by Claude Code or Codex
├─ internal/phone .......... the sealed link to the Friday page on a phone
└─ internal/project, gallery, render, theme, i18n, config, cli, conform

TypeScript agent (packages/friday-cli + packages/core, run by Node as `friday acp`)
   the earlier engine: Archymedes Cloud, keyless free mode, sandboxes, --json, doctor

packages/archymedes-state .. Rust sidecar: rebuildable SQLite/FTS index of history; Defender corpus
packages/free-gateway ...... the hosted side of free mode: one OpenRouter key, limits, policy
tooling/ ................... build, release, the `recheck` guards
```

| Part | Language | Lines (no tests) | Read first |
| --- | --- | ---: | --- |
| Interface | Go | 24,700 | `internal/tui`, [CODEBASE.md](../continuation/CODEBASE.md) |
| Go engine | Go | 24,000 | `internal/core`, [ARCHITECTURE.md](ARCHITECTURE.md) |
| TypeScript core | TypeScript | 33,600 | `packages/core/src/agent-runtime.ts`, `cli/agent.ts` |
| TypeScript CLI and server | TypeScript | 21,200 | `packages/friday-cli/src`, [MODULE_MAP.md](../continuation/MODULE_MAP.md) |
| State index | Rust | 2,400 | `packages/archymedes-state/README.md` |
| Free gateway | TypeScript | 1,200 | `packages/free-gateway/README.md` |

## Which engine runs a session

`chooseEngine` in `cmd/friday/engine.go` is a pure function over facts gathered at start.

1. An explicit choice wins: `--engine`, `ARCHYMEDES_ENGINE`, or the Engine setting.
2. Without the TypeScript agent installed, the Go engine.
3. The TypeScript engine for: Archymedes Cloud, keyless free mode (through the gateway), flags
   the Go engine does not read, and sessions the TypeScript engine wrote.
4. Otherwise the Go engine.

Inside the Go engine, the provider decides who runs the model loop (`llm.Provider.Kind`):

| Provider | Loop | Reached by |
| --- | --- | --- |
| `anthropic` | Friday's (`core/loop`) | `llm/anthropic.go`, plain HTTP to the Messages API |
| `openai` | Friday's | Fantasy's OpenAI provider |
| `openrouter`, `free` (own key) | Friday's | Fantasy's OpenAI-compatible provider |
| `google`, `xai`, `deepseek`, `mistral`, `groq`, `ollama`, `openai-compatible` | Friday's | Fantasy's OpenAI-compatible provider at the vendor's base URL |
| `claude` (your subscription) | Claude Code's own | `core/claude`, its stream-JSON protocol |
| `codex` (your ChatGPT plan) | Codex's own | `core/codex`, its app-server RPC |

The Go engine never starts the TypeScript agent on its own: `lazyAgent.forward` starts it only for
a forwarded method, and the forwarded list is empty.

## Starting up

1. `cmd/friday/main.go:run` parses flags (`internal/cli`), reads `settings.json` and the active
   profile under the environment (`llm.LoadEnv`), and chooses the engine.
2. `tui.New` is given `startGoEngine`. `Model.Init` calls it: two `io.Pipe`s, `server.New`,
   `go srv.Serve`, `acp.Connect`, then `initialize` with events and questions on.
3. `server.setupStatus` says whether a provider can run. It is local unless the provider is
   Claude Code or Codex.
4. `session/new` → `server.newSession`: `llm.Resolve` picks provider and models, `llm.NewModels`
   opens the main model, `agents.Create` makes the session folder and the root thread.
5. `agents.newSession` loads, in order: command rules, sub-agent roles, the MCP manager (cached
   tool lists are read; servers never seen are listed in the background), the checkpoint store
   (one `git rev-parse`), the language-server manager (nothing started), hooks (`SessionStart`
   runs now, and what it prints joins the system prompt), a sweep of offloaded results older than
   a day, and the work-time book.

## One turn on the Go engine

`session/prompt` arrives on the server's reading goroutine.

1. **Accept.** `Session.Accept()` gives the prompt a numbered slot. A prompt that arrives while a
   turn runs waits its turn; a cancel covers every slot accepted before it and none after.
2. **Wait.** `Session.inTurn` waits until no turn runs and its number is next.
3. **Set up** (`Session.runRoot`, `agents/session.go`):
   - a title is asked of the small model in the background, on the first turn;
   - `UserPromptSubmit` hooks may refuse the prompt or add context to it;
   - `captureTurn` snapshots the workspace into a private git index and a ref;
   - a never-listed MCP server is given a moment (ten seconds on the session's first turn, two
     afterwards);
   - `rootTools` builds the catalog for the mode, with the deferred tools earlier turns loaded
     already loaded;
   - `rootSystemPrompt` assembles the system prompt (see [Context](#context-what-the-model-is-sent));
   - a fresh verification gate, unless the mode is plan.
4. **Run.** `loop.Run` (next section) until the model is done, the budget is spent, the person
   stops it, or it is stuck.
5. **Finish.** `Stop` hooks ran inside the loop. The conversation and the standing approvals are
   saved, unread steering is handed back, loaded tools are remembered, and suggested next steps
   are worked out in the background.
6. **Reply.** `{"stopReason": …}` is written after every event of the turn.

## One step of the loop

`loop.Run` in `internal/core/loop/loop.go`. One step is one model call and the tools it asked for.

```
fold the inbox (steering, sub-agent reports) into the conversation
budget left?  (100 steps, 500 tool calls)            ── no ──► wrap up, stop
estimated over 80% of the window?                    ── yes ─► compact (small model)
stream one model call ──► retry before any output: 4 tries, 8 for a rate limit
        │                 cut and retried if silent for 3 minutes
        │                 "too long" from the provider: compact once, retry
        ▼
   no tool calls ──► cut off by the output limit? continue (twice)
        │            something arrived in the inbox? go round again
        │            the gate wants proof? one nudge per missing proof
        │            a Stop hook wants more? up to three times
        │            otherwise: save, done
        ▼
   tool calls ──► prepare each: decode, look up (aliases resolved), judge the effect
                  consecutive read-only, parallel-safe calls run together
                  the rest run one at a time: hook, approval, run, hook
                  each result: gate, loop detector, bounded, emitted
                  the step's results together are held to a budget, shared fairly
                  save; stop if stuck; compact if the provider's own count is over 80%
```

| Measure | Value | Where |
| --- | --- | --- |
| Steps per turn | 100 | `loop.DefaultBudgets` |
| Tool calls per turn, per step | 500, 16 | same |
| One result | 40,000 characters, then head and tail kept and the whole saved under `.archymedes/results` | `loop/tools.go:boundResult` |
| One step's results together | window × 4 / 8 characters (64,000 on a 128K window) | `loop.StepResultCharsFor` |
| Compaction trips | 80% of the window | `Budgets.CompactAt` |
| Compaction keeps word for word | the last quarter of the window | `agents/compact.go:keepVerbatimTokens` |
| Output per call | 16,384 tokens, or what fits under the window | `loop.OutputHeadroom` |
| Same call, nothing changed | a note at 3 repeats in 10 calls, stop at 5 | `loop/detector.go` |

## Tools

`internal/core/tools` holds the built-ins; `internal/core/tool` holds what a tool is. Every tool
declares a capability (which modes have it), an effect (`none`, `workspace`, `external`; some
judge it per call, so `run_command` with `git status` is a read), and whether it is safe to run
beside others.

| Group | Tools |
| --- | --- |
| Files | `read_file`, `write_file`, `edit_file`, `list_files`, `glob_files`, `grep_files` |
| Commands | `run_command` (foreground or background), `command_output`, `stop_command`, `list_commands` |
| Git | `git_status`, `git_diff`, `git_log`*, `git_show`* |
| Planning | `todo_write`, `todo_read`*, `ask_user`, `tool_search` |
| Delegation | `delegate_task`, `delegate_readonly_task`, `wait_agents`, `send_agent`, `close_agent`* |
| Defender | `read_playbook`, `scan_secrets`* (sent from the start in defender mode) |
| Outside | `load_skill`, every MCP tool* |

\* Deferred: not sent with each request. The model finds one with `tool_search` (BM25 over names
and descriptions) or by calling it by name; from then on it is sent, for the rest of the session.

A default build-mode session sends 19 tools: 8,700 characters of names, descriptions and schemas
(about 9,500 as Anthropic `tools` JSON). Plan mode sends 12.

## Approvals and safety

`policy.Ledger.Decide` is asked about every call that changes something. In order: command rules
(`forbid`, `allow`, `ask`), the read-only command check, auto mode's safety screen (local pattern
and token checks; no model call), standing approvals and patterns, then the person.

| Mode | Reads | Edits and commands | Risky actions |
| --- | --- | --- | --- |
| plan | run | not available | not available |
| build | run | ask | ask |
| auto | run | run | ask (deleting work, pushing, publishing, credentials, privileged commands) |
| defender | run | ask | ask |

A command that can destroy work irrecoverably is refused in every mode (`policy.IsRefusedCommand`).
Approval digests are byte-identical to the TypeScript engine's, so a standing approval made on one
engine holds on the other.

The verification gate (`core/gate`) holds the end of a run: workspace changes need passing
evidence (`check` < `tests` < `smoke` < `behavior`), and with test-first on, tests must be written,
seen failing, then seen passing, then statically checked.

## Sub-agents

A sub-agent is a child thread that runs the same `loop.Run` with its role's tools (never
delegation), its own inbox, its own model and budget, and a wrap-up request when the budget ends.
Up to four run at once. See [SUBAGENTS.md](SUBAGENTS.md).

- **Foreground** children live under the turn's context: stopping the turn stops them.
- **Background** children live under the session: they keep working after the turn ends, and
  their report arrives in the root inbox as a notice, read by the running turn or the next one.
- A background child that edits works in its own **git worktree** on its own branch.
- A child is written to `threads.jsonl` before it starts, so a crash or a quit finds it again and
  resumes it.

## Context: what the model is sent

Every request is: tools, then the system prompt, then the conversation.

**The system prompt** (`agents/prompt.go:rootSystemPrompt`), in this order: identity; the mode's
rules; how to work (or the test-first loop); choosing tools; delegation guidance; defender
playbook index (defender only); environment (root, platform, today's date, model, git branch);
the project's instruction file (`AGENTS.md` or `CLAUDE.md`); the skills list; one line per MCP
server; what `SessionStart` hooks printed. About 2,900 characters before project instructions and
skills; a machine with many skills adds their descriptions (6,300 characters for 66 skills).

**The conversation** grows by one assistant message and one tool message per step. Three things
keep it inside the window:

1. Each result is bounded as it arrives (the table above), with the whole saved to a file.
2. `read_file` stops on a line boundary under 36,000 characters and says where to continue.
3. Compaction: past 80% of the window, everything before the last quarter is summarized by the
   small model and replaced with the summary.

A subdirectory's own `AGENTS.md` arrives with the first file tool result under it, once.

## Prompt caching

A run resends the whole conversation on every step, so the provider's cache of the unchanged
prefix decides most of what a run costs. The prefix is tools, then system, then messages; anything
that changes early in it makes the provider bill everything after it again.

| Provider | How Friday caches |
| --- | --- |
| Anthropic | Four breakpoints: the last tool, the system prompt, the last message, and the message two before it (where the previous request wrote). `llm/anthropic.go:anthropicRequest`, `anthropic-agent.ts:withCacheBreakpoints` |
| Claude through OpenRouter | A top-level `cache_control` on every request. `llm/promptcache.go`, `openai-agent.ts` |
| OpenAI | Automatic; the TypeScript engine also sends a stable `prompt_cache_key` |
| DeepSeek, Grok, Moonshot, Gemini 2.5+ | Automatic at the provider |

What keeps the prefix still:

- The tool list is the same from turn to turn: a deferred tool, once loaded, stays loaded
  (`Session.loadedTools`); on the TypeScript engine a session's tool profile only widens
  (`tool-profile.ts:sessionToolProfile`).
- The system prompt changes only when the date, the branch, the model, the instruction file, the
  skills or the MCP servers do.
- Compaction rewrites the start of the conversation, so it costs one full uncached request. It
  happens once per 80% of a window, and a failed attempt is not repeated until the conversation
  has grown by six messages.

## What is kept on disk

In the project, under `.archymedes/`:

| Path | Holds | Written |
| --- | --- | --- |
| `go-sessions/<id>/session.json` | id, title, provider, model, mode, standing approvals, usage | on every change, replaced whole |
| `go-sessions/<id>/threads.jsonl` | one line per thread created or changed | appended, synced |
| `go-sessions/<id>/root.json`, `<thread>.json` | a conversation, as messages | after every step, replaced whole |
| `results/<thread>/<call>.txt` | tool results too large for the conversation | when one is offloaded; swept after a day |
| `sessions/`, event journals | the TypeScript engine's sessions | per step (journal), per turn (snapshot) |
| `state/index-v1.sqlite3` | the Rust index of history; disposable | by `archymedes-state` |
| `memory.md` | durable memory (TypeScript engine) | by the memory tool |

In git: `refs/friday/checkpoints/<session>/<n>`, one per turn, for `/undo`, `/rewind`, `/diff`.

In the config directory (`~/.config/archymedes` or the platform's): `settings.json`,
`profiles/<name>.json`, `mcp-cache/`, `phone.json`, command rules, role files, skills.

## The TypeScript engine

It runs under Node as `friday acp`, speaking the same ACP messages, for sessions the Go engine
cannot take yet. One turn:

1. `friday-cli/src/run/turn-runner.ts` (or `server/session.ts` for the interface) runs a
   preflight estimate, then `ArchymedesAgent.send` in `packages/core/src/cli/agent.ts`.
2. The agent takes ownership of the session (journal, lease), runs the turn gate hooks, and
   assembles the turn: project context, roles, external tooling (MCP, plugins, skills), command
   rules, tools, memory, shared context, mentioned images, a note of files changed since read.
3. Tools are scoped by mode, then by the session's tool profile (`chat`, `read`, `full`), then
   trimmed for token saver sessions (free mode).
4. `BoundedAgentRuntime.execute` (`packages/core/src/agent-runtime.ts`) is the loop: effort
   policy, an output allowance the budget can afford, the provider call with retries by failure
   class, tool-name aliases, approvals, parallel groups of read-only calls, results bounded and
   deduplicated, oversized ones evicted to files, older ones stubbed when the turn's result
   budget is spent, the verification gate at the end.
5. Providers (`packages/core/src/providers`): Anthropic, OpenAI, OpenAI-compatible, OpenRouter,
   free (catalog, pacer, gateway), Archymedes Cloud (reservation, routing receipt).
6. Each step appends to the event journal and the step journal; the turn end writes a full
   snapshot.

## Claude Code and Codex as engines

With the `claude` or `codex` provider, Friday is the interface and the other program is the
agent: it owns the model and the tool loop. `core/claude` drives the person's own installed Claude
Code over its stream-JSON protocol and translates its events to Friday's; `core/codex` does the
same over Codex's app-server RPC. Friday never handles their credentials. Friday's own model work
(titles, compaction, sub-agents) needs another provider.

## The other programs

- **State index** (`packages/archymedes-state`): a Rust sidecar speaking JSON lines on stdio. It
  verifies session snapshots and hash-chained journals and projects them into SQLite WAL + FTS5
  for history search. It also serves the Defensive Brain, a separate read model over the reviewed
  corpus in `defender-knowledge/`. Everything it writes can be deleted and rebuilt.
- **Free gateway** (`packages/free-gateway`): holds one OpenRouter key so free mode works without
  a key. It rebuilds every request from an allowlist, pins `max_price: 0`, and meters each install
  (100,000 tokens a day, 300 requests a day, 20 a minute).
- **Phone link** (`internal/phone`, [PHONE_PROTOCOL.md](PHONE_PROTOCOL.md)): `/phone` pairs a
  phone by QR code; the session is mirrored and driven through a relay that sees only sealed
  frames (AES-256-GCM, keys derived from the pairing secret).
- **Shared context** (`packages/core/src/cli/shared-context.ts`): the ctx-engine MCP server, a
  default server that gives every tool the same project goal, priorities and decisions.

## Where the cost goes

What a turn spends, largest first, and what holds each down.

| Cost | What decides it | Held down by |
| --- | --- | --- |
| Input tokens resent every step | conversation size × steps | prompt caching (above); result bounds; compaction |
| Tool results | what tools return | 40,000 per result, a per-step budget, offload to files, `read_file` stopping on a line |
| Fixed header | tools (8,700 characters) and system prompt (2,900 and up) | deferred tools; cached after the first request |
| Extra model calls | title (once), compaction, next-step suggestions (opt-in model), Jev (with a key) | all on the small model or in the background; none blocks a reply |
| Steps | one per round of tool calls | parallel read-only calls; the loop detector; the gate's one nudge per proof |
| Waiting | provider latency; approvals; hooks; the language server after an edit | retries only before output; the idle watchdog |

Changes made on 2026-12-02, each with a test beside it:

| Change | Before | After |
| --- | --- | --- |
| Anthropic breakpoints (both engines) | the newest message was outside the cache: each step's tool results were billed whole, then again as a cache write a step later | written once, read by the next step; an exact hit even after a step of 16 calls |
| Claude through OpenRouter, Go engine | no caching at all: every step billed the whole conversation | cached |
| Claude through OpenRouter, TypeScript engine | cached only up to the turn's first message | the whole request cached |
| Deferred tools across turns | reloaded tools were forgotten each turn: a different tool list, so the whole conversation billed uncached, and the model searched again | remembered for the session |
| TypeScript tool profile | re-chosen from each turn's wording, changing tools and system prompt | only widens within a session |
| Following a tool call as it streams | searched whole on every piece: 210 s of CPU for a 400,000-character call in single-character pieces | 0.4 s |
| Failed compaction | attempted again around every step (a model call over most of the window each time) | not again until six more messages |
| `read_file` on a long file | cut in the middle at 40,000 characters, then a second read for the hole | stops on a line and says the offset to continue from |
| `run_command` output over 200,000 bytes | the end was dropped, where a failing build says why | the beginning and the end are kept |
| `grep_files` with ripgrep | all output buffered; "1 more lines" whatever the real count | read as it comes, stopped at 20,000 lines, the real count reported |
| A slow MCP server | held every turn for ten seconds | ten seconds once, two afterwards |

## Known costs not yet removed

Each is real and was left because the fix changes behaviour that should be decided, or is larger
than a fix.

- **The TypeScript budget prices cached tokens at the full rate** (`agent-runtime.ts`,
  `priceActualModelUsage`). A well-cached turn is charged several times its cost against
  `maxRwf`, and can stop early. The cached rate was left out on purpose
  (`ModelPriceCatalog.cachedInputRatePerMillion`); wiring it in is a decision about the guard.
- **TypeScript compaction between turns** sends the transcript with no tools, so it reads nothing
  from the cache and writes a prefix nothing reads again.
- **A checkpoint blocks each turn's first model call** (`git add --all` into a private index):
  about 0.1 s here, seconds on a large tree. Its refs and each session's index copy are never
  pruned.
- **The language-server check after every edit** waits at least 0.7 s, and edits run one at a time.
- **Every tool event is sent to the interface twice** (the standard ACP update and the richer
  extension event); the interface discards the first. `run_command` results also carry raw
  stdout and stderr beside the bounded content.
- **Without ripgrep, `grep_files` searches in Go**: no `.gitignore`, no context lines, no cap on
  line length. This machine has no `rg`.
- **`glob_files` and `list_files` walk the tree in Go** and do not read `.gitignore`.
- **Skills** are discovered twice a turn, and each listed skill's description (up to 1,024
  characters) is in every system prompt.
- **`root.json` is rewritten whole after every step.** Small beside a model call; it grows with
  attached images.
- **The TypeScript turn start** awaits independent loads one after another, and re-reads and
  hashes every file the session has read.
