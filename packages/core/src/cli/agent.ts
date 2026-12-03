import { attachMentionedImages, objectiveWithImageProblems, withoutImageData } from "./image-attachments";
import { HostedRecoveryStore } from "./hosted-recovery";
import { mergeRoutingReceipts } from "../providers/routing-receipt";
import type { RoutingPlan } from "../providers/routing-plan";
import { randomUUID } from "node:crypto";
import path from "node:path";
import { access } from "node:fs/promises";
import { agentMessagePromptParts, BoundedAgentRuntime, type SteeringChannel, type AgentMessage, type AgentRuntimeEvent, type AgentRuntimeResult, type AgentTool, type AgentTurnProvider, type ThinkingEffort } from "../agent-runtime";
import { affordableOutputTokens, approximateInputTokens, priceActualModelUsage, type ModelPriceCatalog } from "../model-cost";
import { addModelUsage, emptyModelUsage, type ModelUsage } from "../providers/model";
import type { ExaSearchClient } from "../providers/exa";
import type { WebSearchBackend } from "../providers/web-search";
import { CheckpointStore, type Checkpoint, type GitRunner } from "./checkpoints";
import { capabilitiesForMode, PermissionLedger, type ApprovalPrompt, type ArchymedesMode } from "./permissions";
import { archymedesConfigDirectory, loadMemories, memoryPromptBlock, recallMemories, recalledMemoryKey } from "./memory";
import { probeEnvironment, type EnvironmentReport } from "./environment";
import { buildArchymedesSystemPrompt, collectProjectContext, type ProjectContext } from "./prompt";
import { assertTurnTransition, EventJournal, readEventJournal, runtimeEventForJournal, type TurnStatus } from "./protocol";
import {
  atSafeBoundary,
  buildCompactedMessages,
  compactionInstruction,
  compactionUrgency,
  estimateMessageTokens,
  newSessionId,
  planCompaction,
  saveSession,
  appendSessionStep,
  loadSession,
  STANDING_CONSTRAINTS_HEADING,
  titleFromObjective,
  type CompactionBoundary,
  type CompactionUrgency,
  type SessionRecord,
  type StandingConstraints,
} from "./session";
import { loadLocalExternalTooling, type LocalExternalTooling } from "./external-tools";
import { loadSharedContextConfig, SharedContextSync, sharedContextCarriedKey } from "./shared-context";
import { loadCommandRules } from "./command-rules";
import { commandSandboxFor } from "./os-sandbox";
import { goalJudgePrompt, parseGoalVerdict, type GoalVerdict } from "./goal";
import { describeReviewTarget, parseReview, parseReviewTarget, reviewPatch, reviewPrompt, reviewTranscript, type ReviewResult } from "./review";
import type { HookGateOutcome } from "../hooks";
import { NestedInstructionTracker } from "./nested-instructions";
import { createArchymedesTools, scanWorkspaceForSecrets, TodoList, type PlacedSecretFinding, type TodoItem, type AskUser } from "./tools";
import { DELEGATION_TOOLS, loadSubagentProfiles, Subagents, type SubagentEvent } from "./subagents";
import type { Expense } from "./cost";
import { predictAgentUsage, type AgentCostPrediction } from "./cost";
import { LocalWorkspace, type ArchymedesWorkspace } from "./backends";
import { WorkspaceArtifactStore } from "./artifacts";
import { fileReadTrackerFor, type ReadResult, type WorkspaceLimits } from "./workspace";
import { DEFAULT_OUTPUT_CEILING } from "../providers/model-capabilities";
import { DefenderBrain } from "./defender-brain";
import { sessionToolProfile, toolProfileForObjective, toolsForProfile, type ToolProfile } from "./tool-profile";
import { leanToolset, restoreFullHistory, stubEarlierToolResults, tokenSaverBudgets } from "./token-saver";
import { predictEffort, type Difficulty } from "../effort-policy";
import { createJevJudge, DIFFICULTY_QUESTIONS, difficultyFromResponse, requestJevVerdict, turnVerdictState, verdictFromResponse, type JevFetch, type JevTurnVerdict, type TurnEvidence } from "./jev";

/**
 * Archymedes CLI's agent: the hosted `BoundedAgentRuntime`, hosted locally instead.
 *
 * This is the whole architectural bet of the CLI. The runtime that drives the hosted product —
 * with its capability scoping, approval gate, budget ceiling, parallel-safe tool execution and
 * context accounting — is not reimplemented here. It is given local tools, a local approval
 * prompt, and git checkpoints instead of a disposable container. Everything the hosted worker
 * proves about safety and cost applies unchanged, and a fix to either host benefits both.
 */

export type ArchymedesAgentOptions = {
  /** Local project directory: where sessions and checkpoints live, whatever the backend is. */
  root: string;
  model: AgentTurnProvider;
  prices: ModelPriceCatalog;
  mode: ArchymedesMode;
  approve: ApprovalPrompt;
  /**
   * Where files are read and written. Defaults to the local project; pass an `E2BWorkspace` to
   * keep the work off this machine entirely.
   */
  workspace?: ArchymedesWorkspace;
  search?: ExaSearchClient;
  /** Search without Exa: offered as `web_search` when `search` is absent (providers/web-search.ts). */
  webSearch?: WebSearchBackend;
  /** Questions to the person, when a client can show them: offered as `ask_user`. */
  ask?: AskUser;
  git?: GitRunner;
  limits?: WorkspaceLimits;
  /** Reported as the session unfolds: tool calls, model turns, checkpoints. */
  onEvent?: (event: ArchymedesEvent) => void;
  /** Reported when a tool spends money outside the model, so the ledger sees the whole bill. */
  onExpense?: (expense: Expense) => void;
  budgets?: Partial<ArchymedesBudgets>;
  /**
   * Jev (TypeSafe System One) second opinion, consulted after each turn and before each
   * effectful tool call. Absent means off: no key, no calls, no behavior change. A blank
   * key is treated the same as absent, so half-configuration degrades to off rather than
   * to a failure on every turn.
   */
  jev?: { apiKey: string; model?: string; timeoutMs?: number; fetchImpl?: JevFetch; /** Auto-correct on a bad verdict (default true; `ARCHYMEDES_JEV_REVIEW=off` disables). */ review?: boolean };
  /**
   * How hard the model is asked to think. `auto` decides per call from how the run is going (see
   * `effort-policy.ts`, with Jev's read of the task when a key is configured); a fixed level applies
   * to every call; unset leaves each provider at its own default.
   */
  reasoning?: "auto" | ThinkingEffort;
  /**
   * Build test first: tests that define done, then the code, then light static analysis, in the
   * prompt and held by the runtime's gate (verification-gate.ts). Applies in build and auto mode;
   * on unless false (`ARCHYMEDES_TEST_FIRST=off`).
   */
  testFirst?: boolean;
  /**
   * Called after a successful `edit_file`/`write_file` with the edited path; whatever it returns
   * is appended to that tool result as "Diagnostics after edit:", so the model sees an error it
   * just introduced. Bounded by `EDIT_DIAGNOSTICS_TIMEOUT_MS` and fail-open: a hook that throws,
   * stalls or returns nothing leaves the result unchanged. Absent means off. The CLI wires
   * `createLspEditDiagnostics` (cli/edit-diagnostics.ts) here for a local workspace.
   */
  afterEdit?: (path: string) => Promise<string | undefined>;
};

const EDIT_DIAGNOSTIC_TOOLS = new Set(["edit_file", "write_file"]);
export const EDIT_DIAGNOSTICS_TIMEOUT_MS = 3_000;
const EDIT_DIAGNOSTICS_MAX_LINES = 20;

/**
 * Wraps the built-in edit tools so a successful edit's result carries the file's diagnostics.
 *
 * Done here rather than in `tools.ts` because what reports diagnostics depends on where the
 * workspace is (a language server on this machine cannot see an E2B sandbox), which only the
 * front end constructing the agent knows.
 */
export function withEditDiagnostics(tools: AgentTool[], afterEdit: ((path: string) => Promise<string | undefined>) | undefined): AgentTool[] {
  if (!afterEdit) return tools;
  return tools.map((tool) => {
    if (!EDIT_DIAGNOSTIC_TOOLS.has(tool.name) || (tool.provenance && tool.provenance.kind !== "built-in")) return tool;
    return {
      ...tool,
      async execute(args, context) {
        const result = await tool.execute(args, context);
        if (result.isError) return result;
        const data = result.data as { path?: unknown } | undefined;
        const edited = typeof data?.path === "string" ? data.path : typeof args.path === "string" ? args.path : undefined;
        if (!edited) return result;
        let timer: ReturnType<typeof setTimeout> | undefined;
        const report = await Promise.race([
          afterEdit(edited).catch(() => undefined),
          new Promise<undefined>((resolve) => { timer = setTimeout(() => resolve(undefined), EDIT_DIAGNOSTICS_TIMEOUT_MS); }),
        ]).finally(() => clearTimeout(timer));
        const lines = (report ?? "").split(/\r?\n/).filter((line) => line.trim());
        if (lines.length === 0) return result;
        const shown = lines.slice(0, EDIT_DIAGNOSTICS_MAX_LINES);
        if (lines.length > EDIT_DIAGNOSTICS_MAX_LINES) shown.push(`… ${lines.length - EDIT_DIAGNOSTICS_MAX_LINES} more`);
        return { ...result, content: `${result.content}\n\nDiagnostics after edit:\n${shown.join("\n")}` };
      },
    };
  });
}

export type ArchymedesEvent =
  | { type: "runtime"; event: AgentRuntimeEvent }
  | { type: "checkpoint"; checkpoint: Checkpoint }
  /** Command rules that are malformed or fail their own examples, left out and named. */
  | { type: "rules_problems"; problems: string[] }
  /** Messages `steer` accepted that the turn ended before reading; the client sends them next. */
  | { type: "steering_unread"; messages: string[] }
  // `urgency` and `boundary` say *why* the transcript was compacted here rather than later, which
  // is the only interesting thing about a compaction from outside: at 70% because the work reached
  // a clean stopping point, or at 90% because it had to be.
  | { type: "compaction"; tokensBefore: number; messagesBefore: number; messagesAfter: number; urgency?: CompactionUrgency; boundary?: CompactionBoundary }
  /**
   * Jev's post-turn verdict: where the turn landed, with probabilities.
   *
   * Advisory by design — displayed, never enforced — and fail-open: when Jev is
   * unreachable the event still fires as `unavailable`, so the transcript says so
   * instead of silently skipping the check it promised.
   */
  | { type: "jev-verdict"; verdict: JevTurnVerdict }
  /**
   * The judge's verdict disagreed with the turn's status, so the agent is
   * re-invoked once with the evidence attached. Bounded by one correction
   * per turn, so a judge that always says blocked cannot loop.
   */
  | { type: "jev-review"; outcome: string; probability: number; reason: string }
  /** A delegated sub-agent's own calls and usage, under the delegation call that started it. */
  | SubagentEvent;

export type ArchymedesBudgets = {
  maxIterations: number;
  maxToolCalls: number;
  maxToolCallsPerTurn: number;
  maxToolResultChars: number;
  maxTotalToolResultChars: number;
  maxOutputTokens: number;
  /** RWF ceiling for one turn of work, mirroring the hosted product's reservation model. */
  maxRwf: number;
  contextLimit: number;
};

export const DEFAULT_ARCHYMEDES_BUDGETS: ArchymedesBudgets = {
  // Long repository tasks routinely need more than the old 200-call ceiling. These remain hard
  // bounded at the runtime validator's limits and the monetary reservation still caps every model
  // turn, so increasing capacity does not grant unbounded execution or spending.
  maxIterations: 100,
  maxToolCalls: 500,
  maxToolCallsPerTurn: 16,
  maxToolResultChars: 40_000,
  maxTotalToolResultChars: 400_000,
  // Raised from 8,000 because that ceiling was being hit in ordinary work — a long file written in
  // one go, a full plan, or a thinking model whose hidden reasoning shares this same budget. Hitting
  // it is now recoverable (the runtime resumes a `length` turn rather than failing it), but each
  // resumption costs a round trip and re-sends the whole transcript, so the cheaper fix is to let
  // the common case finish in one reply. Well inside every current model's own output limit, and
  // costed only when actually used: the runtime clamps each call to what the remaining budget can
  // afford, so a higher ceiling spends nothing on a short answer.
  maxOutputTokens: 16_000,
  maxRwf: 20_000,
  // The floor, not the answer. A session whose provider reports what its model can hold replaces
  // both this and `maxOutputTokens` with the model's own figures (see the constructor): 200,000 is
  // a fifth of a current Opus or Sonnet window, and compacting at 70% of it threw away a
  // transcript that had not come close to filling anything.
  contextLimit: 200_000,
};

export type ArchymedesTurnResult = AgentRuntimeResult & { checkpoint?: Checkpoint };

/** `/context`: the window, the room kept for the answer, and what fills the rest. */
export type ContextUsage = { window: number; reservedForAnswer: number; parts: Array<{ label: string; tokens: number }> };

/** Which half of a checkpoint to restore. "both" is the historical, sole behaviour of `/undo`. */
export type RestoreScope = "code" | "conversation" | "both";

/** Closes a turn that was saved mid-way and never finished, so the next request is well formed. */
export const INTERRUPTED_TURN_NOTE = "(This turn was interrupted before I replied. The tool results above were recorded; anything after them did not happen. I will check the current state before relying on it.)";

export class ArchymedesAgent {
  private readonly todoList = new TodoList();
  /**
   * A directory's own AGENTS.md, surfaced the first time a tool reaches it. Reads through
   * `this.workspace`, so it works on every backend — the files the agent is working on are the ones
   * whose rules should reach it, whether they live on this machine or in a sandbox.
   */
  private readonly nestedInstructions: NestedInstructionTracker | undefined;
  /**
   * Skills, hooks, plugins and MCP servers discovered from `.archymedes/`, also through `this.workspace`
   * and so also backend-independent. Lazily loaded and memoized on first turn rather than in the
   * constructor — construction stays synchronous, and a session that never sends a turn never pays
   * for discovery or spawns an MCP server it will never use.
   */
  private externalTooling: Promise<LocalExternalTooling | undefined> | null = null;
  private readonly workspace: ArchymedesWorkspace;
  private readonly permissions: PermissionLedger;
  private readonly checkpoints: CheckpointStore;
  private recovery: HostedRecoveryStore;
  private ownershipReady: Promise<void> | undefined;
  /**
   * Where tool results too large for the transcript are written.
   *
   * Through the workspace, so a sandboxed session's artifacts land in the sandbox where the
   * agent's own `read_file` can reach them — an artifact on a host the agent cannot see is a
   * handle to nothing.
   */
  private readonly artifacts: WorkspaceArtifactStore;
  private readonly budgets: ArchymedesBudgets;
  private messages: AgentMessage[] = [];
  /** Memory already carried by this transcript; incremental recall prevents quadratic repetition. */
  private readonly recalledMemoryKeys = new Set<string>();
  /**
   * The shared context layer (ctx-engine), refreshed in the background. `undefined` until first
   * looked up, `null` when it is not configured. Its attached versions are recorded in
   * `recalledMemoryKeys` too: both sets mean "context this transcript already carries".
   */
  private sharedContext: Promise<SharedContextSync | null> | undefined;
  /**
   * The request that opened this session, kept whole.
   *
   * Not read back off `messages` on demand, because compaction rewrites the front of the
   * transcript: after one summary the first user message is the constraints block, and after two
   * the original wording is gone entirely. It is the thing every later turn is still in service
   * of, so it is held here and restated at every compaction.
   */
  private openingObjective: string | null = null;
  private context: ProjectContext | null = null;
  /**
   * What is actually installed where commands run, probed once and reused.
   *
   * Per session rather than per turn, unlike `context`: an AGENTS.md can change between turns and
   * must be re-read, but a toolchain does not appear mid-session, and re-probing it would spend a
   * dozen process launches on every message the user sends.
   */
  private environment: Promise<EnvironmentReport> | null = null;
  private cancelled = false;
  /** The active exchange's cancellation reaches provider I/O and local process trees immediately. */
  private turnAbort: AbortController | null = null;
  /**
   * Whether the session's pre-session hook has already run.
   *
   * Fired once per session rather than once per turn: it gates the session itself, so a second
   * firing would re-run a script whose whole purpose was to run before the first turn.
   */
  private sessionHookFired = false;
  private session: SessionRecord;
  private journal: EventJournal;
  private activeTurnId: string | null = null;
  private activeTransition: ((to: TurnStatus, durable?: boolean) => Promise<void>) | null = null;
  /** The delegation tools' sub-agents: their roles, and what they spent this turn. See subagents.ts. */
  private readonly subagents: Subagents;
  /** The widest tool profile a turn of this session has run with; later turns are never narrower. */
  private widestToolProfile: ToolProfile | undefined;
  private readonly defenderBrain: DefenderBrain;
  /** Jev second-opinion configuration, normalized: undefined means the judge is off. Never persisted — the key lives in memory alone. */
  private readonly jev: NonNullable<ArchymedesAgentOptions["jev"]> | undefined;

  /**
   * The budgets the model itself implies, before anything the caller set.
   *
   * A method rather than a constructor-time constant because a provider can learn its model's real
   * limits after the session starts — free mode reads a concrete model's context only with the
   * live catalog, on its first request — so it is re-read at every turn (`refreshModelBudgets`).
   */
  private modelBudgets(): Partial<ArchymedesBudgets> {
    const capabilities = this.options.model.capabilities;
    if (!capabilities) return {};
    // A rationed provider (free mode) asks for lean budgets; see `token-saver.ts`.
    if (this.options.model.tokenSaver) return tokenSaverBudgets(capabilities);
    return {
      contextLimit: capabilities.contextWindow,
      maxOutputTokens: Math.min(capabilities.maxOutputTokens, DEFAULT_OUTPUT_CEILING),
      // Tool-result allowances scale with the window for the same reason the window does: 40,000
      // characters is a sixteenth of a 200K context and a sixtieth of a 1M one, and a fixed
      // number means a bigger model reads *less* of a large file than a smaller one. The shares
      // are chosen to reproduce today's 40,000 / 400,000 exactly at a 200K window, so nothing
      // changes for a model that really is that size.
      maxToolResultChars: Math.round(capabilities.contextWindow * 0.2),
      maxTotalToolResultChars: capabilities.contextWindow * 2,
    };
  }

  /**
   * Re-derives the model's budgets at a turn boundary, keeping the caller's explicit limits and the
   * spend ceiling `setModelSpendLimit` may have moved since the session started.
   */
  private refreshModelBudgets(): void {
    const { maxRwf: _maxRwf, ...callerLimits } = this.options.budgets ?? {};
    Object.assign(this.budgets, this.modelBudgets(), callerLimits);
  }

  /** The environment report for this session, probed on first use and cached. Never throws: a session that cannot describe its environment still runs, just without the section. */
  /**
   * Starts the environment probe now instead of on the first turn.
   *
   * The probe runs `<program> --version` for about ten tools (~240 ms), and until now the first
   * turn waited for it before its first model call. A front end that opens the session well before
   * the person has finished typing can call this, and the first turn finds the answer ready.
   */
  warmUp(): void {
    void this.loadEnvironment();
  }

  /** Whether a run in `mode` builds test first: only where code is written, and unless switched off. */
  private testFirst(mode: ArchymedesMode): boolean {
    return this.options.testFirst !== false && (mode === "build" || mode === "auto");
  }

  private loadEnvironment(): Promise<EnvironmentReport | undefined> {
    this.environment ??= probeEnvironment(this.workspace);
    return this.environment.catch(() => undefined);
  }

  constructor(private readonly options: ArchymedesAgentOptions) {
    // Model-derived first, caller-supplied last: a session runs against what its model can really
    // do, while an explicit budget from the caller still overrides everything — that is the whole
    // reason `--budget` and the embedder's own options exist.
    this.budgets = { ...DEFAULT_ARCHYMEDES_BUDGETS, ...this.modelBudgets(), ...options.budgets };
    this.workspace = options.workspace ?? new LocalWorkspace(options.root, options.limits);
    // The OS sandbox for local commands, when the environment asks for it (os-sandbox.ts).
    if (this.workspace instanceof LocalWorkspace && this.workspace.commandSandbox.state === "off") {
      this.workspace.setCommandSandbox(commandSandboxFor(options.root, process.env));
    }
    this.nestedInstructions = new NestedInstructionTracker(this.workspace);
    this.artifacts = new WorkspaceArtifactStore(this.workspace);
    this.defenderBrain = new DefenderBrain(path.join(options.root, ".archymedes", "security-brain"));
    this.checkpoints = new CheckpointStore(options.root, path.join(options.root, ".archymedes", `checkpoint-index-${randomUUID()}`), options.git, () => this.session.id);
    this.session = {
      schemaVersion: 2,
      revision: 0,
      id: newSessionId(),
      createdAt: Date.now(),
      updatedAt: Date.now(),
      root: options.root,
      title: "Untitled session",
      messages: [],
      mode: options.mode,
      modelSelection: options.model.selection,
      recalledMemoryKeys: [],
      approvals: {},
      totalRwf: 0,
    };
    this.journal = new EventJournal(options.root, this.session.id);
    this.recovery = new HostedRecoveryStore(options.root, this.session.id);
    this.subagents = new Subagents({
      mode: () => this.options.mode,
      model: (label) => this.recovery.wrap(this.options.model, () => this.session, this.options.prices, label),
      prices: options.prices,
      artifacts: this.artifacts,
      systemPrompt: async (mode, toolNames) => buildArchymedesSystemPrompt(this.context ?? await collectProjectContext(this.options.root), mode, toolNames, this.workspace, await this.loadEnvironment(), { lean: this.options.model.tokenSaver === true, testFirst: this.testFirst(mode) }),
      testFirst: (mode) => this.testFirst(mode),
      budgets: () => this.budgets,
      isCancelled: () => this.cancelled,
      approve: (call, tool) => this.permissions.decide(call, tool),
      signal: () => this.turnAbort?.signal,
      sessionId: () => this.session.id,
      emit: (event) => this.options.onEvent?.(event),
    });
    // A blank key counts as absent: half-configuration degrades to off, not to a failure.
    this.jev = options.jev && options.jev.apiKey.trim() ? options.jev : undefined;
    this.permissions = new PermissionLedger(options.mode, async (request) => {
      const turnId = this.activeTurnId ?? "turn_unbound";
      await this.activeTransition?.("waiting_approval", true);
      await this.journal.append({
        type: "approval_requested",
        turnId,
        request: {
          toolCallId: request.call.id,
          toolName: request.tool.name,
          summary: request.summary,
          actionDigest: request.actionDigest,
          scopeKey: request.scopeKey,
          policyVersion: request.policyVersion,
          effect: request.tool.effect,
          capabilityId: request.tool.capabilityId,
        },
      }, { durable: true });
      const decision = await options.approve(request);
      await this.journal.append({ type: "approval_decided", turnId, actionDigest: request.actionDigest, decision }, { durable: true });
      if (decision === "allow" || decision === "allow_always" || decision === "allow_pattern") await this.activeTransition?.("running", true);
      return decision;
    }, this.jev ? createJevJudge(this.jev) : undefined);
  }

  get sessionId(): string {
    return this.session.id;
  }

  /** A detached view of this session's completed hosted calls. */
  get routingReceipts() { return mergeRoutingReceipts(this.session.routingReceipts); }

  /**
   * A self-contained handoff record for rebuilding this session around another model or mode.
   *
   * Handoffs used to close the agent and then re-read this record from disk. That made a transient
   * read/integrity failure indistinguishable from an empty conversation: the replacement agent
   * silently started a new thread. The live agent is the authority for its current transcript, so
   * capture it before retirement and pass it directly to the replacement.
   */
  snapshot(): SessionRecord {
    return structuredClone(this.session);
  }

  /**
   * A transcript that ends in tool results had its turn cut off before the model replied: a process
   * that died after a mid-turn save, or a turn that failed after one. The note keeps roles
   * alternating for providers that require it and tells the model what happened. Returns whether
   * anything changed.
   */
  private closeInterruptedTurn(): boolean {
    if (this.messages.at(-1)?.role !== "tool") return false;
    this.messages = [...this.messages, { role: "assistant", content: INTERRUPTED_TURN_NOTE, internal: true }];
    this.session = { ...this.session, messages: this.messages };
    return true;
  }

  /** Restores a previous session's transcript and standing approvals. */
  resume(record: SessionRecord): void {
    if (this.ownershipReady) throw new Error("Relinquish the current agent before resuming another session");
    this.session = { ...record, routingReceipts: mergeRoutingReceipts(record.routingReceipts), mode: this.options.mode, modelSelection: this.options.model.selection };
    this.messages = [...record.messages];
    this.closeInterruptedTurn();
    this.pendingCheckpoint = this.checkpoints.load(record.checkpoints ?? []);
    this.recalledMemoryKeys.clear();
    for (const key of record.recalledMemoryKeys ?? []) this.recalledMemoryKeys.add(key);
    // A resumed session may already have been compacted, in which case the earliest surviving user
    // message is Archymedes's own constraints block or summary rather than anything the user typed.
    // Those are skipped by their headings; if nothing is left, the session title is the best
    // remaining record of what was asked.
    this.openingObjective =
      record.messages.find(
        (message) =>
          message.role === "user" &&
          !message.internal &&
          !message.content.startsWith(STANDING_CONSTRAINTS_HEADING) &&
          !message.content.startsWith("[Earlier conversation, summarized]"),
      )?.content ?? (record.title === "Untitled session" ? null : record.title);
    this.permissions.restore(record.approvals ?? {});
    this.journal = new EventJournal(this.options.root, record.id);
    this.recovery = new HostedRecoveryStore(this.options.root, record.id);
  }

  /** Own the journal before any model call, tool effect or session mutation. */
  async acquireOwnership(): Promise<void> {
    this.ownershipReady ??= (async () => {
      await this.journal.open();
      const current = await loadSession(this.options.root, this.session.id);
      const exists = current || await access(path.join(this.options.root, ".archymedes", "sessions", `${this.session.id}.json`)).then(() => true).catch((error: NodeJS.ErrnoException) => { if (error.code === "ENOENT") return false; throw error; });
      if (!current && (exists || this.session.revision > 0)) {
        await this.journal.close();
        throw new Error("Session snapshot is missing, corrupt or incompatible; refusing to start work.");
      }
      if (current && current.revision !== this.session.revision) {
        await this.journal.close();
        throw new Error("Session changed since it was loaded; resume it again before writing.");
      }
    })();
    await this.ownershipReady;
  }

  private async recordHostedUsage(): Promise<void> {
    const responses = this.recovery.responses();
    if (!responses.length) return;
    const events = await readEventJournal(this.options.root, this.session.id);
    const recorded = new Set(events.flatMap(({ payload }) => payload.type === "runtime" && payload.event.type === "model_turn" && payload.event.requestId ? [payload.event.requestId] : []));
    for (const { requestId, turn } of responses) {
      if (recorded.has(requestId)) continue;
      await this.journal.append({ type: "runtime", turnId: `recovered_${requestId}`, event: {
        type: "model_turn", requestId, iteration: 0, responseId: turn.responseId,
        model: turn.model, toolCallCount: turn.toolCalls.length, usage: turn.usage,
      } }, { durable: true });
      recorded.add(requestId);
    }
  }

  /** Reconcile old identities before allowing any replacement hosted work. Never replay tools. */
  async recoverPending(signal?: AbortSignal): Promise<boolean> {
    if (this.turnAbort && signal !== this.turnAbort.signal) throw new Error("Cannot recover while a turn is running");
    await this.acquireOwnership();
    const recovered = await this.recovery.recover(this.options.model, this.session, signal);
    if (!recovered) return false;
    await this.recordHostedUsage();
    await saveSession(recovered);
    this.session = recovered;
    this.messages = [...recovered.messages];
    await this.recovery.cleanup(recovered.hostedRecoveryBatchId);
    return true;
  }

  cancel(): void {
    this.cancelled = true;
    this.turnAbort?.abort();
  }

  /** Updates the amount this next exchange may spend; used by the CLI's session-wide cap. */
  setModelSpendLimit(remaining: number): void {
    if (!Number.isSafeInteger(remaining) || remaining < 0) throw new Error("remaining model spend must be a non-negative integer");
    this.budgets.maxRwf = remaining;
  }

  /** Where this agent is reading and writing — a directory, or a sandbox id. */
  /**
   * The limits this session is actually running under.
   *
   * Worth exposing rather than keeping private: they are no longer constants a reader can look up
   * in this file — they depend on which model the session opened with — and both the CLI's own
   * reporting and any embedder deciding how much to send need the same answer the runtime uses.
   */
  get budgetSnapshot(): Readonly<ArchymedesBudgets> {
    return this.budgets;
  }

  get workspaceLabel(): string {
    return this.workspace.label;
  }

  get workspaceKind(): ArchymedesWorkspace["kind"] {
    return this.workspace.kind;
  }

  /** The agent's current plan, for `/todos` — a read-only snapshot, empty before the first turn. */
  get todos(): TodoItem[] {
    return this.todoList.list();
  }

  /** What changed since the last checkpoint, for `/diff`. */
  async diffPatch(): Promise<string> {
    await this.pendingCheckpoint;
    return this.checkpoints.diffPatch();
  }

  async diffStat(): Promise<string> {
    await this.pendingCheckpoint;
    return this.checkpoints.diffStat();
  }

  /**
   * The project's files, root-relative — for a file browser, on whichever backend is in use.
   *
   * Goes through `this.workspace`, so a sandboxed session lists the sandbox's files rather than the
   * host's. Read-only and free: no model turn and no approval, the same as `scanSecrets`.
   */
  listFiles(pattern = "**/*"): Promise<string[]> {
    return this.workspace.glob(pattern);
  }

  /**
   * One file's contents, for looking at rather than for changing.
   *
   * The same guarantees as `listFiles`, and for the same reason: through `this.workspace`, so a
   * sandboxed session shows the sandbox's copy and not the host's — reading the local disk here
   * would show a file the agent is not working on, which is worse than showing nothing. Read-only,
   * no model turn, no approval, and the workspace's own root confinement and size limits apply, so
   * this cannot be pointed outside the project.
   */
  readFile(path: string, options: { offset?: number; limit?: number } = {}): Promise<ReadResult> {
    return this.workspace.readFile(path, options);
  }

  /** The deterministic secret scan, run directly against the workspace — for `/scan`. No model turn, no approval: same read-only guarantee as the `scan_secrets` tool it shares its logic with. */
  scanSecrets(include?: string): Promise<PlacedSecretFinding[]> {
    return scanWorkspaceForSecrets(this.workspace, include);
  }

  /** Releases the backend. For E2B that stops the sandbox; locally it does nothing. */
  async dispose(): Promise<void> {
    await this.relinquish();
    // The session's closing hook runs before anything is torn down: it is the last chance a project
    // has to observe the session, and a hook that cannot run because disposal already happened is
    // a hook that never ran. Never throws — disposal must complete regardless of what a hook does.
    const tooling = await this.externalTooling;
    if (tooling && this.sessionHookFired) {
      await tooling.hooks.runPostSession(this.session.id).catch(() => undefined);
    }
    await this.workspace.dispose();
    // Kills any MCP server process this session actually started. A tooling load that never
    // happened (no turn was ever sent) is `null`, and disposing nothing is correct.
    await tooling?.dispose();
    (await this.sharedContext)?.stop();
    await this.defenderBrain.close();
    // Clean up orphaned recovery files from crashed processes that never resumed.
    // Best-effort: a failure here must not prevent disposal from completing.
    await this.recovery.cleanupOrphaned(this.options.root).catch(() => undefined);
  }

  private loadSharedContext(): Promise<SharedContextSync | null> {
    this.sharedContext ??= loadSharedContextConfig(process.env, undefined, this.options.root).then((config) => {
      if (!config) return null;
      const sync = new SharedContextSync(config);
      sync.start();
      return sync;
    }).catch(() => null);
    return this.sharedContext;
  }

  private loadExternalTooling(): Promise<LocalExternalTooling | undefined> {
    // Every backend, not only local: discovery reads through the workspace, so a `.archymedes` directory
    // committed to a repository is found in an E2B or Docker session exactly as it is on this
    // machine. (`nestedInstructions` above is still local-only — it reads `node:fs` directly.)
    this.externalTooling ??= loadLocalExternalTooling(this.workspace);
    return this.externalTooling;
  }

  /**
   * Closes this front end's journal before a mode/model/settings handoff without destroying the
   * shared workspace. This prevents abandoned file handles while keeping an E2B sandbox alive.
   */
  async relinquish(): Promise<void> {
    await this.journal.close();
  }

  listCheckpoints(): Checkpoint[] {
    return this.checkpoints.list();
  }

  /**
   * What this session can actually call, and which hook scripts would run — for `/tools`.
   *
   * Built by the same `createArchymedesTools` call a real turn uses, rather than a second list assembled
   * for display: a "what is loaded" answer that is computed differently from what actually loads is
   * the one kind of answer that is worse than none. Scoped to the mode's capabilities for the same
   * reason — plan mode genuinely cannot call the write tools, so listing them would be a lie.
   */
  async inspectTools(): Promise<{ tools: AgentTool[]; hooks: { preToolUse: string[]; postToolUse: string[] }; providerIds: string[] }> {
    const context = await collectProjectContext(this.options.root);
    const externalTooling = await this.loadExternalTooling();
    const delegate = this.subagents.runner(() => this.budgets.maxRwf);
    const tools = await createArchymedesTools({
      workspace: this.workspace,
      todos: this.todoList,
      search: this.options.search,
      webSearch: this.options.webSearch,
      ask: this.options.ask,
      onExpense: this.options.onExpense,
      instructions: this.nestedInstructions,
      externalToolProviders: externalTooling?.providers,
      hooks: externalTooling?.hooks,
      delegate: delegate.runner,
      // The *local* root, never the workspace: a fact learned during a remote sandbox session must
      // outlive that container, and `.archymedes/memory.md` inside a disposable sandbox does not.
      memoryRoot: this.options.root,
      defenderBrain: this.defenderBrain,
    });
    const capabilities = capabilitiesForMode(this.options.mode);
    const hookScripts = await externalTooling?.hooks.list();
    return {
      tools: tools.filter((tool) => capabilities.includes(tool.capabilityId)),
      hooks: { preToolUse: hookScripts?.["pre-tool-use"] ?? [], postToolUse: hookScripts?.["post-tool-use"] ?? [] },
      providerIds: externalTooling?.providers.map((provider) => `${provider.kind}:${provider.id}`) ?? [],
    };
  }

  /** Token-based preflight using the actual system prompt, history and tool schemas for this mode. */
  async estimateNextTurn(objective: string): Promise<AgentCostPrediction> {
    const { initialInputTokens } = await this.prospectiveRequest(objective);
    return predictAgentUsage({ initialInputTokens, objective, mode: this.options.mode });
  }

  /**
   * Asks the provider where the next turn would be routed, without running it.
   *
   * Only the hosted exchange can answer this, so a direct-provider session returns null rather than
   * inventing a local ranking. The size it plans against is the same figure `estimateNextTurn`
   * predicts cost from — one assembly, so the preflight and the turn cannot drift apart — and the
   * conversation itself never leaves the machine for a question this cheap.
   */
  async planNextTurn(objective: string, signal?: AbortSignal): Promise<RoutingPlan | null> {
    const provider = this.options.model as AgentTurnProvider & {
      plan?: (input: { estimatedInputTokens: number; maxOutputTokens: number; usesTools?: boolean; signal?: AbortSignal }) => Promise<RoutingPlan | null>;
    };
    if (typeof provider.plan !== "function") return null;
    const { initialInputTokens, toolCount } = await this.prospectiveRequest(objective);
    return await provider.plan({
      estimatedInputTokens: Math.max(1, initialInputTokens),
      maxOutputTokens: this.budgets.maxOutputTokens,
      usesTools: toolCount > 0,
      ...(signal ? { signal } : {}),
    });
  }

  /**
   * `/context`: what the next request would fill the model's window with, by kind, against the
   * window and the room kept for the answer. Estimates, assembled exactly as a turn assembles them.
   */
  async contextUsage(): Promise<ContextUsage> {
    const { systemPrompt, toolSchemas, toolCount, history } = await this.prospectiveParts("");
    const tokens = (parts: string[]) => (parts.length === 0 ? 0 : approximateInputTokens(parts).expectedInputTokens);
    const summaries: AgentMessage[] = [];
    const results: AgentMessage[] = [];
    const rest: AgentMessage[] = [];
    for (const message of history) {
      if (message.role === "tool") results.push(message);
      else if (message.role === "user" && (message.content.startsWith("[Earlier conversation, summarized]") || message.content.startsWith(STANDING_CONSTRAINTS_HEADING))) summaries.push(message);
      else rest.push(message);
    }
    const parts = [
      { label: "system prompt and project instructions", tokens: tokens([systemPrompt]) },
      { label: `tool definitions (${toolCount})`, tokens: tokens([toolSchemas]) },
      { label: "summary of earlier conversation", tokens: tokens(summaries.flatMap(agentMessagePromptParts)) },
      { label: "conversation", tokens: tokens(rest.flatMap(agentMessagePromptParts)) },
      { label: `tool results (${results.length})`, tokens: tokens(results.flatMap(agentMessagePromptParts)) },
    ];
    return { window: this.budgets.contextLimit, reservedForAnswer: this.budgets.maxOutputTokens, parts };
  }

  /** What the next turn would send: its assembled size and how many tools it would carry. */
  private async prospectiveRequest(objective: string): Promise<{ initialInputTokens: number; toolCount: number }> {
    const { systemPrompt, toolSchemas, toolCount, history } = await this.prospectiveParts(objective);
    const initialInputTokens = approximateInputTokens([systemPrompt, ...history.flatMap(agentMessagePromptParts), objective, toolSchemas]).expectedInputTokens;
    return { initialInputTokens, toolCount };
  }

  private async prospectiveParts(objective: string): Promise<{ systemPrompt: string; toolSchemas: string; toolCount: number; history: AgentMessage[] }> {
    const context = await collectProjectContext(this.options.root);
    const externalTooling = await this.loadExternalTooling();
    const delegate = this.subagents.runner(() => this.budgets.maxRwf);
    const tools = await createArchymedesTools({
      workspace: this.workspace,
      todos: this.todoList,
      search: this.options.search,
      webSearch: this.options.webSearch,
      ask: this.options.ask,
      onExpense: this.options.onExpense,
      instructions: this.nestedInstructions,
      externalToolProviders: externalTooling?.providers,
      hooks: externalTooling?.hooks,
      delegate: delegate.runner,
      // The *local* root, never the workspace: a fact learned during a remote sandbox session must
      // outlive that container, and `.archymedes/memory.md` inside a disposable sandbox does not.
      memoryRoot: this.options.root,
      defenderBrain: this.defenderBrain,
    });
    const capabilities = capabilitiesForMode(this.options.mode);
    // Assembled exactly as `send` will, token saver included, so the estimate is of the real request.
    const tokenSaver = this.options.model.tokenSaver === true;
    const profiled = toolsForProfile(
      tools.filter((tool) => capabilities.includes(tool.capabilityId)),
      sessionToolProfile(toolProfileForObjective(objective, this.options.mode), this.widestToolProfile, tokenSaver),
    );
    const scoped = tokenSaver ? leanToolset(profiled, this.options.mode, objective) : profiled;
    delegate.setTools(scoped.filter((tool) => !DELEGATION_TOOLS.has(tool.name)));
    const systemPrompt = buildArchymedesSystemPrompt(context, this.options.mode, scoped.map((tool) => tool.name), this.workspace, await this.loadEnvironment(), { lean: tokenSaver, testFirst: this.testFirst(this.options.mode) });
    const toolSchemas = JSON.stringify(scoped.map((tool) => ({ name: tool.name, description: tool.description, inputSchema: tool.inputSchema })));
    const history = (tokenSaver ? stubEarlierToolResults(this.messages) : this.messages).filter((message) => message.role !== "system");
    return { systemPrompt, toolSchemas, toolCount: scoped.length, history };
  }

  /**
   * Restores the last checkpoint — code, conversation, or both — and steps back one turn: a second
   * `/undo` restores the turn before.
   *
   * The three scopes answer three different regrets: "the edit was wrong but the plan we discussed
   * to get there was fine" (code), "the model went down a conversational dead end but the files
   * are untouched or already fixed by hand" (conversation), and "start this turn over completely"
   * (both, the default and the only thing `/undo` did before this).
   */
  async undo(scope: RestoreScope = "both"): Promise<Checkpoint | undefined> {
    if (this.turnAbort) throw new Error("Cannot undo while a turn is running");
    await this.pendingCheckpoint; // a turn stopped in its first moments may still be storing its snapshot
    const count = this.checkpoints.list().length;
    return count === 0 ? undefined : this.rewind(count - 1, scope);
  }

  /**
   * Returns the session to the moment before turn `index` (0 is the first): its files, its
   * conversation, or both. That checkpoint and every later one are dropped, since they record a
   * future that no longer happens.
   *
   * A conversation restore is written back to the session file immediately, not left to catch up
   * on the next `send()` — someone who rewinds and then closes Archymedes without sending another
   * turn must not find the untruncated transcript still on disk.
   */
  async rewind(index: number, scope: RestoreScope = "both"): Promise<Checkpoint | undefined> {
    if (this.turnAbort) throw new Error("Cannot rewind while a turn is running");
    await this.acquireOwnership();
    await this.pendingCheckpoint;
    const checkpoint = this.checkpoints.at(index);
    if (!checkpoint) return undefined;
    const summarized = checkpoint.messageCount < 0;
    if (summarized && scope === "conversation") throw new Error("That turn is inside the summary of the earlier conversation: only its files can be restored (/rewind <n> code).");
    if (scope === "code" || scope === "both") {
      if (!(await this.checkpoints.restore(checkpoint.tree))) return undefined;
    }
    if ((scope === "conversation" || scope === "both") && !summarized) {
      this.messages = this.messages.slice(0, checkpoint.messageCount);
    }
    await this.checkpoints.dropFrom(index);
    this.session = { ...this.session, messages: this.messages, checkpoints: this.checkpoints.list(), updatedAt: Date.now() };
    await saveSession(this.session);
    return checkpoint;
  }

  /** What turn `index` changed (its checkpoint against the next, or the workspace for the last). */
  async turnPatch(index: number): Promise<string> {
    await this.pendingCheckpoint;
    return this.checkpoints.turnPatch(index);
  }

  /**
   * Runs one turn: the user says something, the agent works until it has an answer.
   *
   * The transcript persists across turns, which is what makes a follow-up like "now do the same
   * for the other module" mean anything.
   */
  async send(objective: string): Promise<ArchymedesTurnResult> {
    if (!objective.trim()) throw new Error("A request is required");
    if (this.turnAbort) throw new Error("A turn is already running in this session");
    this.cancelled = false;
    const turnAbort = new AbortController();
    this.turnAbort = turnAbort;
    const steering = new SteeringQueue();
    this.steering = steering;
    // What actually ran this turn, for the judge to read afterwards. Reset every turn:
    // the verdict after turn two must not contain turn one's history. Declared outside
    // the try, which the post-turn verdict is: it reads what the turn ran, after
    // the fact, once the workspace is already disarmed.
    const turnEvidence: TurnEvidence[] = [];
    try {
      await this.recoverPending(turnAbort.signal);
      turnAbort.signal.throwIfAborted();
    } catch (error) {
      this.turnAbort = null;
      steering.close();
      throw error;
    }
    const turnId = `turn_${randomUUID()}`;
    this.activeTurnId = turnId;
    let turnStatus: TurnStatus = "queued";
    const transition = async (to: TurnStatus, durable = false) => {
      assertTurnTransition(turnStatus, to);
      await this.journal.append({ type: "turn_status", turnId, from: turnStatus, to }, { durable });
      turnStatus = to;
    };
    this.activeTransition = transition;
    let turnResult: ArchymedesTurnResult;
    let priorCount = 0;
    try {
      // Recording start is ordered but not fsynced: no side effect has happened yet, so forcing a
      // disk barrier here would add latency without improving recovery. Tool calls and approvals
      // do use durable barriers before they can affect the world.
      if (this.options.model.recoveryScope) {
        this.session.title = this.session.title === "Untitled session" ? titleFromObjective(objective) : this.session.title;
        await saveSession(this.session);
      }
      await transition("running");

      this.openingObjective ??= objective;

      // The session's own hooks gate the turn before any model call, tool or checkpoint: a
      // pre-session hook fires once (it gates the session itself), then a pre-turn hook fires
      // every turn. A block refuses the turn outright — the same contract a pre-tool-use hook
      // applies to a tool call, one level up.
      const gate = await this.runTurnGate(objective);
      if (gate.blocked) {
        await transition("blocked", true);
        return this.blockedTurnResult(gate.reason);
      }

      // Repository instructions and cheap world-state signals are refreshed at every user turn.
      // A long-lived session must not keep following an AGENTS.md that changed three turns ago.
      this.context = await collectProjectContext(this.options.root);

      // `delegate_task` reserves against what is left of *this turn's* budget once compaction (below)
      // has taken its share — known only after this point, so the callback reads it through a
      // variable set once it is, rather than the closure capturing today's zero forever.
      this.subagents.startTurn();
      let compactionActualRwf = 0;
      const delegate = this.subagents.runner(() => Math.max(0, this.budgets.maxRwf - compactionActualRwf - this.subagents.spent.rwf));
      // Read every turn, like the command rules below: a role added between turns is there for the next.
      const roles = await loadSubagentProfiles(this.workspace, archymedesConfigDirectory(process.env));
      this.subagents.profiles = roles.profiles;

      const externalTooling = await this.loadExternalTooling();
      // Read every turn: a rule written between turns applies to the next one.
      const commandRules = await loadCommandRules(this.options.root, process.env);
      this.permissions.setCommandRules(commandRules.rules);
      const ruleProblems = [...commandRules.problems, ...roles.problems];
      const problems = ruleProblems.join("\n");
      if (problems && problems !== this.reportedRuleProblems) this.options.onEvent?.({ type: "rules_problems", problems: ruleProblems });
      this.reportedRuleProblems = problems;
      const tools = await createArchymedesTools({
        workspace: this.workspace,
        todos: this.todoList,
        search: this.options.search,
        webSearch: this.options.webSearch,
        ask: this.options.ask,
        onExpense: this.options.onExpense,
        instructions: this.nestedInstructions,
        externalToolProviders: externalTooling?.providers,
        hooks: externalTooling?.hooks,
        delegate: delegate.runner,
        subagentProfiles: roles.profiles,
        memoryRoot: this.options.root,
        defenderBrain: this.defenderBrain,
        commandRules: commandRules.rules,
      });
      const capabilities = capabilitiesForMode(this.options.mode);
      // Token saver (free mode): leaner budgets, prompt, tool set and history; see `token-saver.ts`.
      const tokenSaver = this.options.model.tokenSaver === true;
      this.refreshModelBudgets();
      // Never narrower than an earlier turn's, so the tool list at the head of the prompt (and the
      // provider's cache of everything after it) survives a change of wording; see `sessionToolProfile`.
      const toolProfile = sessionToolProfile(toolProfileForObjective(objective, this.options.mode), this.widestToolProfile, tokenSaver);
      this.widestToolProfile = toolProfile;
      const profiled = toolsForProfile(tools.filter((tool) => capabilities.includes(tool.capabilityId)), toolProfile);
      const scoped = withEditDiagnostics(tokenSaver ? leanToolset(profiled, this.options.mode, objective) : profiled, this.options.afterEdit);
      delegate.setTools(scoped.filter((tool) => !DELEGATION_TOOLS.has(tool.name)));
      /**
       * Durable memory, recalled against this turn's objective and prepended to the prompt.
       *
       * Done here rather than in each front end, which is the whole point of the move: the CLI had
       * its own recall wiring and the desktop had none, so the same agent knew the user's
       * conventions in a terminal and had never heard of them in a window. One agent, one memory.
       *
       * Recall is lexical and bounded — it selects a few kilobytes at most — so a memory file that
       * grows for a year does not quietly become the largest thing in every request.
       */
      const memories = await loadMemories(this.options.root, process.env).catch(() => []);
      const recalled = memories.length > 0
        ? recallMemories(memories, objective, { exclude: this.recalledMemoryKeys }).entries
        : [];
      for (const entry of recalled) this.recalledMemoryKeys.add(recalledMemoryKey(entry));
      /**
       * The system prompt is the cached prefix, so nothing turn-specific may live in it.
       *
       * Recalled memory used to be appended here, and it is selected by lexical overlap with *this
       * turn's objective* — so a different question produced a different system block, and because
       * a prompt cache is a strict prefix match over tools → system → messages, one changed
       * sentence at the top invalidated the cache for the entire transcript beneath it. On a long
       * conversation that turned a 0.1x cache read into a 1.25x cache write, every single turn.
       *
       * The memory itself is just as useful attached to the turn that asked for it, where it costs
       * a cache miss on nothing but itself.
       */
      const systemPrompt = buildArchymedesSystemPrompt(this.context, this.options.mode, scoped.map((tool) => tool.name), this.workspace, await this.loadEnvironment(), { lean: tokenSaver, testFirst: this.testFirst(this.options.mode) });
      const memoryBlock = memoryPromptBlock(recalled);
      /**
       * Shared project context, attached like memory: to the turn, never the cached system prompt,
       * and only when its version changed since this transcript last carried it — an unchanged
       * context is already in the conversation, and re-sending it would bill the same paragraph
       * every turn. A refresh that fails falls back to the last good copy; no copy means no block.
       */
      const sharedSync = await this.loadSharedContext();
      const shared = await sharedSync?.current().catch(() => null);
      let sharedBlock = "";
      if (shared && !this.recalledMemoryKeys.has(sharedContextCarriedKey(shared))) {
        sharedBlock = shared.block;
        this.recalledMemoryKeys.add(sharedContextCarriedKey(shared));
        // The baseline for the next version's "changed since Friday last synced" list.
        sharedSync?.markAttached(shared);
      }
      const attached = await attachMentionedImages(this.workspace, objective);
      const requested = objectiveWithImageProblems(objective, attached.problems);
      const changedNote = await this.filesChangedNote();
      const turnObjective = [sharedBlock, memoryBlock, changedNote, requested].filter(Boolean).join("\n\n");

      // Snapshot before the agent can touch anything, so `/undo` returns to the state the user saw
      // when they typed. Taken per turn rather than per tool call: a turn is the unit a person
      // actually thinks in, and forty checkpoints for one request is a list nobody can navigate.
      // Checkpoints snapshot the local git tree, so they mean nothing for a remote sandbox: the
      // machine's files were never touched, and the sandbox is disposable by construction.
      //
      // Started now but not awaited: it only has to be done before the first tool that can change
      // something, and the first model call (seconds) runs alongside it. Every tool that is not
      // read-only waits for it below, so "before the agent can touch anything" still holds exactly.
      let checkpoint: Checkpoint | undefined;
      let checkpointReady: Promise<void> = Promise.resolve();
      if (this.options.mode !== "plan" && this.workspace.kind === "local") {
        // `this.messages.length` here, before this turn's own exchange is appended below, is
        // exactly the cut point a conversation-only or combined restore needs: "back to what the
        // user saw when they typed this turn's objective."
        checkpointReady = this.checkpoints.capture(titleFromObjective(objective), turnId, this.messages.length)
          .then((taken) => {
            checkpoint = taken;
            if (taken) this.options.onEvent?.({ type: "checkpoint", checkpoint: taken });
          })
          .catch(() => undefined); // losing undo is a reduction in comfort, never a failed turn
        this.pendingCheckpoint = checkpointReady;
      }

      const compaction = await this.compactIfNeeded(turnId, objective, turnAbort.signal, tokenSaver);
      compactionActualRwf = compaction.actualRwf;
      // Fresh per turn: a judge reading the previous turn's task would misjudge this one's tools.
      this.permissions.setTaskHint(objective);
      this.startDifficultyReading(objective, turnAbort.signal);
      const runtime = new BoundedAgentRuntime({
        model: this.recovery.wrap(this.options.model, () => this.session, this.options.prices, "main"),
        ...(this.options.reasoning === "auto"
          // The person's own words, not the runtime's objective, which carries the recalled-memory block.
          ? { effortPolicy: (signals) => predictEffort({ ...signals, objective, ...(this.jevDifficulty ? { difficultyHint: this.jevDifficulty } : {}) }) }
          : {}),
        // Every tool waits for the snapshot, read-only ones included: a delegated sub-agent is declared
        // effect "none" yet can write through its own tools. It costs nothing in practice, since the
        // snapshot runs alongside the first model call, which takes far longer.
        tools: scoped.map((tool) => ({ ...tool, execute: async (args, context) => { await checkpointReady; return tool.execute(args, context); } })),
        prices: this.options.prices,
        artifacts: this.artifacts,
        control: {
          heartbeat: async () => {},
          isCancellationRequested: async () => this.cancelled,
          isToolCallApproved: (call, tool) => this.permissions.decide(call, tool),
          // Saved after every completed tool step, not only when the turn ends: a crash or SIGKILL
          // mid-turn used to leave `--resume` without the request or the tool work already done.
          // Appended to the session's step journal (only the new messages), not a full rewrite —
          // the full snapshot is written at turn end, so per-step cost no longer grows with the session.
          checkpointMessages: async (messages) => {
            this.messages = withoutImageData(fullTranscript(messages));
            this.session = { ...this.session, messages: this.messages, title: this.session.title === "Untitled session" ? titleFromObjective(objective) : this.session.title, updatedAt: Date.now() };
            await appendSessionStep(this.session);
          },
          persistEvent: async (event) => {
            if (event.type === "tool_result") {
              const data = event.data;
              turnEvidence.push({
                tool: event.toolName,
                ...(typeof data?.command === "string" ? { command: data.command } : {}),
                ...(typeof data?.exitCode === "number" ? { exitCode: data.exitCode } : {}),
                ...(typeof data?.verificationKind === "string" ? { kind: data.verificationKind } : {}),
                isError: event.isError,
              });
            }
            this.options.onEvent?.({ type: "runtime", event });
            if (event.type !== "assistant_delta" && event.type !== "tool_compose") { // live only, not history
              await this.journal.append(
                { type: "runtime", turnId, event: runtimeEventForJournal(event) },
                { durable: event.type === "tool_call" && event.effect !== "none" },
              );
            }
          },
        },
      });

      // The runtime owns one exchange; the CLI owns the conversation. Native messages preserve
      // provider tool-call structure and prompt caching across turns.
      const priorHistory = this.messages.filter((message) => message.role !== "system");
      priorCount = priorHistory.length;
      // Earlier turns' tool output goes to the model as stubs; the saved transcript keeps it whole.
      const sentHistory = tokenSaver ? stubEarlierToolResults(priorHistory) : priorHistory;
      const fullTranscript = (messages: readonly AgentMessage[]) => tokenSaver ? restoreFullHistory(messages, priorHistory, sentHistory) : [...messages];
      const result = await runtime.execute({
        taskId: this.session.id,
        runId: this.session.id,
        stepId: `turn_${this.messages.length}`,
        // Carries this turn's recalled memory with it, so the cached system prefix stays byte-stable.
        objective: turnObjective,
        ...(this.options.reasoning && this.options.reasoning !== "auto" ? { effort: this.options.reasoning } : {}),
        images: attached.images,
        history: sentHistory,
        systemPrompt,
        allowedCapabilityIds: capabilities,
        maxIterations: this.budgets.maxIterations,
        maxToolCalls: this.budgets.maxToolCalls,
        maxToolCallsPerTurn: this.budgets.maxToolCallsPerTurn,
        maxToolResultChars: this.budgets.maxToolResultChars,
        maxTotalToolResultChars: this.budgets.maxTotalToolResultChars,
        maxOutputTokens: this.budgets.maxOutputTokens,
        modelReservationRwf: Math.max(0, this.budgets.maxRwf - compaction.actualRwf),
        safetyIdentifier: `archymedes_cli_${this.session.id}`.slice(0, 64),
        signal: turnAbort.signal,
        steering,
        testFirst: this.testFirst(this.options.mode),
      });

      const delegated = this.subagents.spent;
      const combinedUsage = addModelUsage(compaction.usage, addModelUsage(result.usage, delegated.usage));
      const combinedRwf = compaction.actualRwf + result.actualModelRwf + delegated.rwf;
      // Post-turn hooks run after the answer exists and cannot change it — a non-zero exit only
      // appends a warning to the summary, exactly as a post-tool-use hook appends one to a result.
      const hookWarnings = await this.runPostTurn(objective, result);
      const turnSummary = hookWarnings.length > 0
        ? `${result.summary}\n\n--- post-turn hook warnings ---\n${hookWarnings.join("\n")}`
        : result.summary;
      this.messages = withoutImageData(fullTranscript(result.messages));
      this.session = {
        ...this.session,
        title: this.session.messages.length === 0 ? titleFromObjective(objective) : this.session.title,
        messages: this.messages,
        recalledMemoryKeys: [...this.recalledMemoryKeys],
        approvals: this.permissions.snapshot(),
        totalRwf: this.session.totalRwf + combinedRwf,
        routingReceipts: mergeRoutingReceipts(this.session.routingReceipts, result.routingReceipts, this.recovery.responses().flatMap(({ requestId, turn }) => turn.routingReceipt ? [{ ...turn.routingReceipt, taskId: turn.routingReceipt.taskId ?? requestId }] : [])),
        hostedRecoveryBatchId: this.recovery.settledBatchId() ?? this.session.hostedRecoveryBatchId,
        updatedAt: Date.now(),
      };
      await checkpointReady; // normally long done; makes the result's checkpoint certain
      this.session.checkpoints = this.checkpoints.list();
      const terminalStatus = runtimeStatusToTurnStatus(result.status);
      await transition(terminalStatus, true);
      await this.recordHostedUsage();
      await saveSession(this.session);
      await this.recovery.cleanup(this.session.hostedRecoveryBatchId);
      turnResult = { ...result, messages: fullTranscript(result.messages), summary: turnSummary, usage: combinedUsage, actualModelRwf: combinedRwf, checkpoint };
    } catch (error) {
      if (isActiveTurnStatus(turnStatus)) {
        await transition("failed", true).catch(() => undefined);
      }
      if (this.closeInterruptedTurn()) await saveSession(this.session).catch(() => undefined);
      throw error;
    } finally {
      steering.close();
      // Accepted but never read (the turn was stopped, failed, or hit a limit first): handed back,
      // so the client sends them as turns of their own instead of their being lost.
      const unread = steering.take();
      if (unread.length > 0) this.options.onEvent?.({ type: "steering_unread", messages: unread });
      if (this.turnAbort === turnAbort) this.turnAbort = null;
      this.activeTurnId = null;
      this.activeTransition = null;
    }
    // The model has acted, the turn is saved and disarmed; now the judge speaks. Awaiting
    // the verdict here keeps transcript order (verdict line before the next prompt), but the
    // turn is already over: Ctrl+C during judgment exits instead of aborting finished work,
    // and whatever Jev says — or its silence — changes nothing already decided.
    const verdict = await this.maybeJevVerdict({ objective, priorCount, messages: turnResult.messages, evidence: turnEvidence });
    if (this.shouldAutoReview(verdict, turnResult)) {
      const probability = verdict && verdict.status === "verdict" ? (verdict.outcomeProbabilities[verdict.outcome] ?? 0) : 0;
      this.options.onEvent?.({ type: "jev-review", outcome: verdict && verdict.status === "verdict" ? verdict.outcome : "unknown", probability, reason: "judge disagreed with the turn's status" });
      this.jevCorrectionDepth += 1;
      try {
        return await this.send(await this.correctivePrompt(objective, verdict as JevTurnVerdict & { status: "verdict" }, turnEvidence));
      } finally {
        this.jevCorrectionDepth -= 1;
      }
    }
    return turnResult;
  }

  /**
   * Asks Jev for a post-turn verdict and reports it as an event.
   *
   * Runs after the turn is saved, so a slow or failing judge can delay the transcript
   * line but never the work itself. Skipped entirely without a key. Fail-open: a judge
   * outage emits `unavailable` rather than throwing, because the turn it judges already
   * finished — failing it after the fact would rewrite history, not protect anyone.
   */
  private async maybeJevVerdict(input: { objective: string; priorCount: number; messages: readonly AgentMessage[]; evidence?: readonly TurnEvidence[] }): Promise<JevTurnVerdict | undefined> {
    if (!this.jev) return undefined;
    const toolNames: string[] = [];
    let assistantText = "";
    for (const message of input.messages.slice(input.priorCount)) {
      if (message.role !== "assistant") continue;
      if (message.content.trim()) assistantText = message.content;
      if ("toolCalls" in message) for (const call of message.toolCalls) toolNames.push(call.name);
    }
    // Nothing to judge: Jev rules on whether actions landed (edits, commands, evidence). A turn that
    // used no tools did none, and a "follow-up needed" verdict would only trigger a corrective prompt
    // about missing verification evidence. Skipping it takes a network round trip (~0.8 s, a fifth of
    // a short reply) off the end of every plain answer.
    if (toolNames.length === 0) return undefined;
    try {
      const response = await requestJevVerdict({
        apiKey: this.jev.apiKey,
        ...(this.jev.model ? { model: this.jev.model } : {}),
        ...(this.jev.timeoutMs !== undefined ? { timeoutMs: this.jev.timeoutMs } : {}),
        ...(this.jev.fetchImpl ? { fetchImpl: this.jev.fetchImpl } : {}),
        state: turnVerdictState({ objective: input.objective, assistantText, toolNames, ...(input.evidence ? { evidence: input.evidence } : {}) }),
      });
      const verdict = verdictFromResponse(response);
      this.options.onEvent?.({ type: "jev-verdict", verdict });
      return verdict;
    } catch (error) {
      // The message carries no credential: requestJevVerdict never puts the key in one.
      const reason = error instanceof Error ? error.message : String(error);
      const verdict = { status: "unavailable", reason: reason.slice(0, 200) } as const;
      this.options.onEvent?.({ type: "jev-verdict", verdict });
      return verdict;
    }
  }

  /**
   * A verdict of `follow_up`/`blocked` on a turn that closed `completed` means the
   * runtime's own evidence and the judge's read disagree — and on the benchmark run
   * the runtime was the wrong one (`ls` credited as a behavior verification while
   * `bun test` failed 17/17). Rather than printing the disagreement and leaving it,
   * re-invoke the model once with the evidence attached. Bounded two ways: one
   * correction per user turn, and only when the review is not disabled. The second
   * verdict stands — the judge gets heard, not obeyed.
   */
  private shouldAutoReview(verdict: JevTurnVerdict | undefined, turnResult: ArchymedesTurnResult): boolean {
    if (!verdict || verdict.status !== "verdict") return false;
    if (this.jevCorrectionDepth > 0) return false;
    if (this.cancelled) return false;
    if (this.options.jev?.review === false) return false;
    if (turnResult.status !== "completed") return false;
    if (verdict.outcome === "complete") return false;
    return (verdict.outcomeProbabilities[verdict.outcome] ?? 0) >= 0.5;
  }

  private jevCorrectionDepth = 0;

  /** The current turn's snapshot while it is being taken; undo and diff wait for it. */
  private pendingCheckpoint: Promise<void> = Promise.resolve();
  /** The command-rule problems last reported, so the same broken file is named once. */
  private reportedRuleProblems = "";
  /** The running turn's mailbox for `steer`, closed once the turn has concluded. */
  private steering: SteeringQueue | null = null;

  /** Jev's last confident reading of the current task's difficulty, when `reasoning` is `auto`. */
  private jevDifficulty: Difficulty | undefined;
  private difficultyStamp = 0;

  /**
   * Asks Jev, in the background, how hard this turn's task is. The first model call does not wait
   * for it (the answer would cost more than the reasoning it could save); it tunes the calls after.
   * Fail-open and silent: no key, a slow judge or an unsure answer all just mean no hint.
   */
  private startDifficultyReading(objective: string, signal: AbortSignal): void {
    this.jevDifficulty = undefined;
    const stamp = ++this.difficultyStamp;
    if (this.options.reasoning !== "auto" || !this.jev) return;
    void requestJevVerdict({
      apiKey: this.jev.apiKey,
      ...(this.jev.model ? { model: this.jev.model } : {}),
      ...(this.jev.fetchImpl ? { fetchImpl: this.jev.fetchImpl } : {}),
      state: objective,
      questions: DIFFICULTY_QUESTIONS,
      timeoutMs: 5_000,
      signal,
    }).then((response) => {
      if (stamp !== this.difficultyStamp) return; // a later turn has started: this reading is stale
      this.jevDifficulty = difficultyFromResponse(response)?.difficulty;
    }).catch(() => undefined);
  }

  private async correctivePrompt(objective: string, verdict: JevTurnVerdict & { status: "verdict" }, evidence: readonly TurnEvidence[]): Promise<string> {
    const failures = evidence.filter((entry) => entry.exitCode !== undefined && entry.exitCode !== 0).slice(-6);
    const failureLine = failures.length > 0
      ? `Failing commands from the last turn: ${failures.map((entry) => `\`${entry.command ?? entry.tool}\` exited ${entry.exitCode}`).join("; ")}.`
      : "The last turn produced no passing verification evidence.";
    return [
      `Jev (second-opinion judge) marked the previous turn as "${verdict.outcome}" (confidence ${(verdict.outcomeProbabilities[verdict.outcome] ?? 0).toFixed(2)}). ${failureLine}`,
      "Diagnose first: read the failing output instead of rewriting whole files. Make the smallest fix that addresses the failure, then re-run the verification commands until they pass. Original task: " + objective,
    ].join("\n\n");
  }

  /**
   * The pre-session hook (once) and the pre-turn hook (every turn), in that order.
   *
   * Both run through the workspace, so a hook committed to a repository gates a turn identically on
   * a local, E2B or Docker session. A block refuses the turn before any model call, tool or
   * checkpoint — the cheapest point at which a project can say no.
   */
  private async runTurnGate(objective: string): Promise<HookGateOutcome> {
    const hooks = (await this.loadExternalTooling())?.hooks;
    if (!hooks) return { blocked: false };
    if (!this.sessionHookFired) {
      this.sessionHookFired = true;
      const sessionOutcome = await hooks.runPreSession(this.session.id);
      if (sessionOutcome.blocked) return sessionOutcome;
    }
    return hooks.runPreTurn(objective);
  }

  /** The post-turn hook, after the answer exists. Never throws — a broken hook must not fail the turn it follows. */
  private async runPostTurn(objective: string, result: AgentRuntimeResult): Promise<string[]> {
    const hooks = (await this.loadExternalTooling())?.hooks;
    if (!hooks) return [];
    return hooks.runPostTurn(objective, { status: result.status, summary: result.summary });
  }

  /** The turn result a blocked pre-hook produces: nothing ran, and the reason leads the summary. */
  private blockedTurnResult(reason: string): ArchymedesTurnResult {
    return {
      status: "blocked",
      summary: `Blocked by hook: ${reason}`,
      messages: this.messages,
      usage: emptyModelUsage(),
      actualModelRwf: 0,
      iterations: 0,
      toolCallsExecuted: 0,
    };
  }

  /**
   * Summarizes the transcript when it approaches the context limit.
   *
   * Uses the same model that does the work, with no tools: compaction is a reading task, and a
   * summarizer holding an `edit_file` tool is a summarizer that will eventually use it.
   */
  private async compactIfNeeded(turnId: string, objective: string, signal?: AbortSignal, tokenSaver = false): Promise<{ usage: ModelUsage; actualRwf: number }> {
    return this.compact(turnId, objective, { signal, tokenSaver });
  }

  /**
   * `/compact [focus]`: summarizes the conversation now, whatever its size, keeping the last
   * exchange word for word. Between turns only. Undefined when there is too little to summarize.
   */
  async compactNow(focus?: string): Promise<{ messagesBefore: number; messagesAfter: number; tokensBefore: number; tokensAfter: number } | undefined> {
    if (this.turnAbort) throw new Error("Cannot compact while a turn is running");
    await this.acquireOwnership();
    const before = this.messages.length;
    const tokensBefore = estimateMessageTokens(this.messages);
    const objective = this.openingObjective ?? this.session.title;
    const result = await this.compact(`compact-${randomUUID()}`, objective, { force: true, focus });
    if (this.messages.length === before) return undefined;
    this.session = {
      ...this.session,
      messages: this.messages,
      checkpoints: this.checkpoints.list(),
      totalRwf: this.session.totalRwf + result.actualRwf,
      updatedAt: Date.now(),
    };
    await saveSession(this.session);
    return { messagesBefore: before, messagesAfter: this.messages.length, tokensBefore, tokensAfter: estimateMessageTokens(this.messages) };
  }

  /**
   * Hands a message to the turn in progress: the model reads it after the tool calls it is running,
   * within this turn. False when no turn is running or it has already concluded — then the message
   * is a turn of its own.
   */
  steer(text: string): boolean {
    const trimmed = text.trim();
    if (!trimmed || !this.steering) return false;
    return this.steering.push(trimmed);
  }

  /**
   * Files the agent read that changed on disk since (the person edited them between turns, a
   * formatter ran), named once per change at the start of the next turn: what the model holds of
   * them is stale, and it should re-read before relying on them. Empty when nothing changed.
   */
  private async filesChangedNote(): Promise<string> {
    const changed = await fileReadTrackerFor(this.workspace).changedSinceRead(async (file) => {
      try {
        return (await this.workspace.readFile(file)).content;
      } catch {
        return undefined;
      }
    });
    if (changed.length === 0) return "";
    changed.sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0));
    const shown = changed.slice(0, 20).map((file) => `${file.path}${file.deleted ? " (deleted)" : ""}`);
    const more = changed.length > shown.length ? ` and ${changed.length - shown.length} more` : "";
    return `[Changed on disk since you last read them — re-read before relying on them: ${shown.join(", ")}${more}]`;
  }

  /**
   * `/goal`'s verdict after a turn: has the condition been met, shown to be impossible, or not yet?
   * One tool-less call over the recent conversation; nothing is added to the conversation.
   */
  async checkGoal(condition: string): Promise<GoalVerdict> {
    if (this.turnAbort) throw new Error("Cannot judge a goal while a turn is running");
    const prompt = goalJudgePrompt(condition, this.messages);
    const maximumOutputTokens = affordableOutputTokens([prompt], 600, this.budgets.maxRwf, this.options.prices);
    if (maximumOutputTokens < 1) return { status: "impossible", reason: "the budget left cannot pay for another check" };
    const turn = await this.recovery.wrap(this.options.model, () => this.session, this.options.prices, "goal").complete({
      effort: "low",
      messages: [{ role: "user", content: prompt }],
      tools: [],
      maxOutputTokens: maximumOutputTokens,
      safetyIdentifier: `archymedes_cli_${this.session.id}`.slice(0, 64),
    });
    const actualRwf = priceActualModelUsage(turn.usage.inputTokens, turn.usage.outputTokens, this.options.prices);
    this.session = { ...this.session, totalRwf: this.session.totalRwf + actualRwf };
    return parseGoalVerdict(turn.content);
  }

  /**
   * `/review [target]`: reads a change and reports findings, touching nothing. One model call with
   * no tools: a reviewer that can edit is not a reviewer. The verdict joins the conversation, so
   * the next message can ask for one of the findings to be fixed.
   */
  async review(argument: string): Promise<ReviewResult | { error: string }> {
    if (this.turnAbort) throw new Error("Cannot review while a turn is running");
    const target = parseReviewTarget(argument);
    if ("error" in target) return target;
    const described = describeReviewTarget(target);
    const read = await reviewPatch(this.options.root, target, this.options.git);
    if ("error" in read) return { error: `Could not read ${described}: ${read.error}` };
    if (!read.patch.trim()) return { target: described, findings: [], overall: `Nothing to review: no file differs in ${described}.` };
    await this.acquireOwnership();
    // Room for the patch: the window less the answer, at about three characters a token.
    const limit = Math.max(4_000, (this.budgets.contextLimit - this.budgets.maxOutputTokens) * 3);
    const prompt = reviewPrompt(target, read.patch, limit);
    const maximumOutputTokens = affordableOutputTokens([prompt], Math.min(this.budgets.maxOutputTokens, 8_000), this.budgets.maxRwf, this.options.prices);
    if (maximumOutputTokens < 1) return { error: "The budget left cannot pay for a review" };
    const turn = await this.recovery.wrap(this.options.model, () => this.session, this.options.prices, "review").complete({
      messages: [{ role: "user", content: prompt }],
      tools: [],
      maxOutputTokens: maximumOutputTokens,
      safetyIdentifier: `archymedes_cli_${this.session.id}`.slice(0, 64),
    });
    const actualRwf = priceActualModelUsage(turn.usage.inputTokens, turn.usage.outputTokens, this.options.prices);
    const result = parseReview(turn.content, described);
    this.messages = [...this.messages, { role: "user", content: `/review ${argument.trim() || "uncommitted"}` }, { role: "assistant", content: reviewTranscript(result) }];
    this.session = { ...this.session, messages: this.messages, totalRwf: this.session.totalRwf + actualRwf, updatedAt: Date.now() };
    await saveSession(this.session);
    return result;
  }

  private async compact(
    turnId: string,
    objective: string,
    options: { signal?: AbortSignal; tokenSaver?: boolean; force?: boolean; focus?: string },
  ): Promise<{ usage: ModelUsage; actualRwf: number }> {
    const { signal, tokenSaver = false, force = false } = options;
    const instruction = compactionInstruction(options.focus);
    // Compaction happens between turns, which is already the cleanest boundary a session has: the
    // previous exchange concluded, no tool call is outstanding. `atSafeBoundary` still asks,
    // because "concluded" is not the same as "finished" — an agent that left an item in progress
    // on its own plan is mid-task no matter where the turn ended, and the detail behind that item
    // is exactly what a summary would drop.
    const boundary = atSafeBoundary(this.messages, { workInProgress: this.todoList.list().some((item) => item.status === "in_progress") })
      ? "safe"
      : "mid-task";
    // A token-saving session measures and summarizes the transcript as it is actually sent — earlier
    // tool output stubbed — so a file read three turns ago neither forces a summary nor is resent
    // whole inside the request that writes one.
    const basis = tokenSaver ? stubEarlierToolResults(this.messages) : this.messages;
    const urgency = compactionUrgency(basis, { contextLimit: this.budgets.contextLimit, outputBudget: this.budgets.maxOutputTokens });
    const plan = planCompaction(basis, { contextLimit: this.budgets.contextLimit, outputBudget: this.budgets.maxOutputTokens, boundary, force });
    if (!plan) return { usage: emptyModelUsage(), actualRwf: 0 };
    const before = this.messages.length;

    const maximumOutputTokens = affordableOutputTokens(
      [...plan.toSummarize.map((message) => message.content), instruction],
      Math.min(this.budgets.maxOutputTokens, 4_000),
      this.budgets.maxRwf,
      this.options.prices,
    );
    if (maximumOutputTokens < 1) return { usage: emptyModelUsage(), actualRwf: 0 };

    const turn = await this.recovery.wrap(this.options.model, () => this.session, this.options.prices, "compaction").complete({
      // Summarizing is reading, not reasoning. Thinking tokens bill as output and share the output
      // budget, so paying for deep reasoning to compress a transcript spends money on the one call
      // in the session that produces nothing the user asked for. Providers whose model does not
      // take the setting ignore it.
      effort: "low",
      messages: [...plan.toSummarize, { role: "user", content: instruction }],
      tools: [],
      maxOutputTokens: maximumOutputTokens,
      safetyIdentifier: `archymedes_cli_${this.session.id}`.slice(0, 64),
      signal,
    });
    const actualRwf = priceActualModelUsage(turn.usage.inputTokens, turn.usage.outputTokens, this.options.prices);
    if (actualRwf > this.budgets.maxRwf) throw new Error("Compaction usage exceeds the approved model budget");
    if (!turn.content.trim()) return { usage: turn.usage, actualRwf };

    this.messages = buildCompactedMessages(turn.content, plan, this.standingConstraints(objective));
    // Where each checkpoint cuts the conversation moves with the kept tail; a point inside the
    // summary can no longer be cut at. The turn's own checkpoint may still be being stored.
    await this.pendingCheckpoint;
    const keptFrom = before - plan.toKeep.length;
    const prefix = this.messages.length - plan.toKeep.length;
    this.checkpoints.remapMessages((count) => (count >= keptFrom ? count - keptFrom + prefix : -1));
    this.options.onEvent?.({ type: "compaction", tokensBefore: 0, messagesBefore: before, messagesAfter: this.messages.length, urgency, boundary });
    await this.journal.append({ type: "compaction", turnId, messagesBefore: before, messagesAfter: this.messages.length, actualRwf });
    return { usage: turn.usage, actualRwf };
  }

  /**
   * The session's governing facts, read from live state at the moment of compaction.
   *
   * Every field here is fetched from the thing that actually enforces it — the permission ledger,
   * the configured mode, the agent's own plan — rather than from the transcript being summarized.
   * That is what makes the block incapable of drifting: it cannot preserve a stale approval,
   * because it never reads the old one.
   */
  private standingConstraints(objective: string): StandingConstraints {
    return {
      mode: this.options.mode,
      objective: this.openingObjective ?? objective,
      approvals: this.permissions.snapshot(),
      openTodos: this.todoList.list().filter((item) => item.status !== "done").map((item) => item.text),
    };
  }
}

function runtimeStatusToTurnStatus(status: AgentRuntimeResult["status"]): TurnStatus {
  if (status === "needs_approval") return "waiting_approval";
  return status;
}

function isActiveTurnStatus(status: TurnStatus): boolean {
  return status === "queued" || status === "running" || status === "waiting_approval";
}

/** A turn's `SteeringChannel`: messages in, taken by the runtime, refused once closed. */
class SteeringQueue implements SteeringChannel {
  private pending: string[] = [];
  private closed = false;

  push(text: string): boolean {
    if (this.closed) return false;
    this.pending.push(text);
    return true;
  }

  take(): string[] {
    const taken = this.pending;
    this.pending = [];
    return taken;
  }

  close(): void {
    this.closed = true;
  }
}
