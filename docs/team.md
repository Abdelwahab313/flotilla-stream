# The flotilla-stream agent team

How a team run is organised: several Claude sessions as herdr-core terminals (`hc`), each in
its own git worktree, one `lead` holding `main`. Worker rules are in
[`worker-brief.md`](worker-brief.md). The role prompts in `.claude/agents/`, the
`team-handoff` skill and `~/.flotilla-lead/team/start.sh` point here and do not restate it.
If a rule changes, change it here.

A one-session run (`/build-feature`) needs none of this. Use a team run when the open slice
has two or more In-list items that can be built in parallel.

**Agents draft, build, review and measure; only the owner approves** an ADR's move to
accepted, a change to the open slice's In/Out list, a number promoted to `README.md`, a slice
close and a tag. Everything else (a sitting plan, a fix inside an In-list item, a test) is
approved by `lead`.

**Finish first, WIP 3.** At most 3 In-list items in build at once. An item waiting on review,
on a measurement or on the owner does not count. Items in review close first.

## Roles: one owner per thing

| Name (`hc --name`) | Template / model | Owns, and is the only one that writes it | Never |
|---|---|---|---|
| `flotilla-root` | zsh shell | parent of every session; the owner's tab | rotates |
| `flotilla-lead` | claude, Opus | merges to `main`, every `flotilla-wt/*` worktree and branch, dispatch, the compose stack and kind cluster, the slice checklist ticks, `~/.flotilla-lead/lead/QUESTIONS.md` | product code, ADR status, README numbers |
| `impl-a` .. `impl-c` | `flotilla-implementer` (Opus) or `-sonnet` | its own worktree `flotilla-wt/impl-<x>` and branch `impl/<x>` | ticks, `main`, other worktrees, slice file, ADR status |
| `plat` | `flotilla-platform-engineer` | `deploy/`, `infra/` changes in `flotilla-wt/plat`, branch `plat/1` | services code |
| `bench` | `flotilla-bench-runner` | `docs/results/Rn.md` in `flotilla-wt/bench`, branch `bench/1` | code, README |
| `ux` | `flotilla-ux-designer` | `docs/design/console/` specs and reviews | code |

- **One lead.** No other session merges to `main`, moves a worktree, or rebuilds the compose
  stack or the kind cluster.
- **At most 5 workers** under `lead` at once.
- **Reviews are subagents, not sessions.** `lead` runs `code-reviewer`, and `invariant-auditor`
  for any diff touching `services/`, `checker/` or `simulator/`, as read-only subagents on
  the worker's sha. `design-critic` reviews an ADR before the owner sees it.
- **Models.** Opus plans, builds and reviews; Sonnet for small, exactly specified items and
  re-runs. Fable only when the owner names it.

## Addressing

- Send to a role name, never a terminal id: `hc send flotilla-lead "..."`.
- Workers report only to `lead`. A request that belongs to another role is forwarded, never
  acted on.
- **One channel to the owner: `lead`.** It keeps every open question in `QUESTIONS.md`, one
  line each with its source and a recommended answer, and brings them in one batch when work
  is blocked or at each merge batch. A reversible detail carries "default unless you object";
  ADR acceptance, slice scope and numbers never default.
- Reports travel as files. A worker writes its hand-back report to
  `~/.flotilla-lead/reports/<item>-<name>.md` and sends only
  `hc send flotilla-lead "<name>: DONE|BLOCKED <item> <sha> ~/.flotilla-lead/reports/<file>"`.
  No backticks inside a double-quoted `hc send`.

## Hand-back report

```
VERDICT: ready | changes-needed | blocked
SHA: <rebased sha, or none>
FILES: <path> — <what changed>
COMMANDS: <command> — <shortest decisive output line>
CHECKER: <scenario> — pass | fail | not run (why)
FINDINGS: <blocker|major|minor> · <file:line> · <problem> · <fix>
OWNER QUESTIONS: <question> — recommended: <answer> — because: <reason>
NEXT: <role> — <the input it needs>
```

## Starting and rotating

- `~/.flotilla-lead/team/start.sh` starts `flotilla-root` and `lead`. Every session starts with
  `--parent flotilla-root` and `--label herdr.space=<flotilla-root's space>`, so retiring a
  `lead` never kills workers and every session opens in its own visible tab.
- Never start a helper, background job or session from a role's terminal without
  `env -u HC_TERMINAL_ID`: a child that inherits the id receives that role's mail.
- **Rotate any session at 35-40% context**, at a clean point: no merge half-done, no message
  waiting on a reply. Read the bar (`hc read <name> --lines 3`), never a self-report. The
  session writes its state file and stops; `lead` kills it (`hc kill <name>`, idle and clean
  worktree only) and starts a fresh one under the same name.
- **A worker session lives for one In-list item.** When it is merged, the worker writes its
  handoff and stops; the next item gets a fresh session under the same name.
- State lives in `~/.flotilla-lead/lead/STATE.md` (a snapshot, rewritten, about 150 lines at
  most) and worker handoffs in `~/.flotilla-lead/handoffs/<name>.md`. Never in `/tmp`.

## Shared resources: one holder at a time

| Resource | Holder | How others get it |
|---|---|---|
| `main` | `lead` | report a rebased sha; `lead` runs `scripts/merge-check.sh`, then `git merge --ff-only` |
| compose stack (Kafka 9092, Redis 16379, Tempo, Grafana 3000) | `lead` | read-only use for `-tags integration` tests and checker runs; ask `lead` for `up`, `down`, a wipe or a rebuild |
| kind cluster, Argo CD | `lead` (`plat` when assigned) | ask `lead` |
| load runs and measured numbers | `bench` | nobody else runs load while `bench` measures; `lead` pauses integration tests for it |
| Browsers 9222, 9223, 9224 | `agent-browser lease` | lease before Playwright, release after |
| Dependency changes (`go get`, `npm install <pkg>`) | the owner | ask through `lead` |

Console dev ports (Vite), fixed per name: impl-a 5281 · impl-b 5282 · impl-c 5283 · ux 5284 ·
lead 5285. Go services a worker starts by hand bind to the port in its config plus 100 × its
letter's index (impl-a +100, impl-b +200, impl-c +300), never the compose ports.

## Per-item loop

1. **Scope.** `lead` reads the open `docs/releases/Rn.md` and, if it has none, asks
   `slice-planner` for a sitting plan. It picks In-list items that do not touch the same
   files and writes one **item card** per worker into `~/.flotilla-lead/cards/<item>.md`:
   the In-list text quoted, the exit criteria it serves quoted, Files, the ADR and invariant
   it touches, Verify (the exact commands, checker scenario included), and for UI the
   `ux` spec.
2. **Build.** `lead` starts `impl-x` in its worktree with the card path. Before code, the
   worker runs the card's Verify against the exit criterion and reports if it cannot prove
   it. Walking skeleton first. One commit per item step, code and tests together.
3. **Gate.** The worker rebases on `main`, runs `scripts/merge-check.sh` and reports a sha.
4. **Review.** `lead` runs `code-reviewer` (plus `invariant-auditor` for `services/`,
   `checker/`, `simulator/`; plus `ux` in review mode for console UI) on the sha, verdict
   under 150 words. Blockers and majors go back to the worker verbatim, at most two rounds,
   then to the owner.
5. **Merge.** `lead` re-runs `merge-check` and fast-forwards `main`, then ticks the slice's
   exit-criteria line only when its evidence (test, checker run, screenshot) is named.
6. **Measure.** Numbers go through `bench` only, derived twice, into `docs/results/Rn.md`.
   `/close-slice` promotes them.

## Known weaknesses

- **Reviewer drift.** Agents on one model tend to agree. Reviews run as fresh subagents with
  the card and the diff only, never the worker's reasoning.
- **Shared stack.** Integration tests share one Redis and one Kafka. Tests use unique key
  and topic prefixes; a test that needs a wipe asks `lead`.
- **The owner queue is the bottleneck** by design; `lead` batches questions.
