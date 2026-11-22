import { configDefaults, defineConfig } from "vitest/config";
import path from "node:path";

/** The suites that drive a real terminal, kept out of the parallel pool. See `projects` below. */
const PTY_TESTS = "packages/friday-cli/src/pty/**/*.test.ts";
const PRIVATE_CHECKOUTS = ".private/**";

/**
 * Tests resolve the core package to its source, not its build output.
 *
 * The published `exports` map points at `dist`, which is what a consumer installing from npm needs.
 * Without this alias the suite would silently test whatever was last built — so a failing change
 * could pass simply because nobody had rebuilt, which is the worst possible failure mode for a
 * test suite.
 */
export default defineConfig({
  resolve: {
    alias: [
      {
        find: /^@archymedes\/core$/,
        replacement: path.resolve(
          __dirname,
          "packages/core/src/index.ts",
        ),
      },
      {
        find: /^@archymedes\/core\/(.*)$/,
        replacement: path.resolve(__dirname, "packages/core/src/$1.ts"),
      },
    ],
  },
  test: {
    // No test run counts as an install (packages/friday-cli/src/platform/install-cue.ts), including
    // the CLI processes the terminal tests spawn: they inherit this environment.
    // Likewise no test talks to the real shared context layer (ctx-engine) through a developer's own
    // `shared-context.json`; its own tests pass their environment explicitly.
    env: { ARCHYMEDES_TELEMETRY: "off", FRIDAY_CTX_DISABLED: "1" },
    // A worktree an isolated agent spawned into is a full, separate checkout of this same repo —
    // left in place, its tests double-run under a different name than vitest's defaults exclude,
    // and an in-progress worktree's half-finished code shouldn't gate this checkout's own suite
    // anyway. Extends vitest's own defaults rather than replacing them — `exclude` is not merged.
    exclude: [
      ...configDefaults.exclude,
      ".claude/worktrees/**",
      PRIVATE_CHECKOUTS,
    ],
    /**
     * Terminal tests get the machine to themselves.
     *
     * The pty suites spawn the Go interface or the agent per case — a Go build or a TypeScript transpile and a full
     * agent boot behind a pseudo-terminal — and they assert by *waiting* for a prompt to be
     * painted. Run alongside every other worker they lose the CPU race and time out, which reads
     * as a broken feature when it is only a busy machine: the same case passes on its own every
     * time. That made the whole suite fail intermittently at roughly one run in two, and a suite
     * that cries wolf every other run is one people stop reading.
     *
     * Splitting them into their own project lets that project run its files one at a time while
     * everything else stays fully parallel. It costs roughly a minute of wall time on the full
     * run — measured, not guessed — and two forks instead of one was tried and is worse than
     * either extreme: still contended enough to fail, and slower than serial when it retries.
     * A suite that is a minute quicker and wrong every other run is not the better trade.
     */
    projects: [
      {
        extends: true,
        test: {
          name: "pty",
          include: [PTY_TESTS],
          // One worker for the whole project, so these files run one after another. `fileParallelism`
          // is a root-level option and is ignored here; `maxWorkers: 1` is the per-project form of the
          // same idea (vitest 4 replaced `poolOptions.forks.singleFork` with it).
          pool: "forks",
          maxWorkers: 1,
        },
      },
      {
        extends: true,
        test: {
          name: "unit",
          // Many unit tests do real work: git checkpoints, child processes, session files. At normal
          // load the slowest take about a second, but at a load of 8-12 on four cores (measured
          // 2026-09-17) they crossed vitest's 5 s default and failed at random, 1-4 per run. The
          // assertions are unchanged; a test that truly hangs still fails, just after 15 s.
          testTimeout: 15_000,
          hookTimeout: 30_000,
          exclude: [
            ...configDefaults.exclude,
            ".claude/worktrees/**",
            PRIVATE_CHECKOUTS,
            PTY_TESTS,
          ],
        },
      },
    ],
    coverage: {
      provider: "v8",
      thresholds: {
        statements: 85,
        branches: 80,
        functions: 85,
        lines: 85,
      },
      // Scoped to hand-written package source. `dist/` is Bun.build's bundled output (one file,
      // tens of thousands of lines, already a copy of code counted elsewhere) and `index.ts` is a
      // pure re-export barrel — both would either double-count or silently drag the number down
      // without reflecting anything a test could meaningfully add.
      include: ["packages/*/src/**/*.ts"],
      exclude: [
        "packages/*/src/**/*.test.ts",
        "packages/*/src/index.ts",
        "packages/*/dist/**",
        // Pure type/interface declarations with no runtime statements — 0% is meaningless there,
        // not a gap a test could close.
        "packages/core/src/providers/contracts.ts",
        "packages/core/src/providers/model.ts",
      ],
    },
  },
});
