---
name: team-handoff
description: Start, resume or rotate a flotilla-stream team run (lead and workers as herdr terminals), and the lead's dispatch and merge routine. Covers the ~/.flotilla-lead state layout, STATE.md shape, when to rotate, keeping a lead's context small, and how to start a worker in its own worktree. Use when the owner says "start the team", "resume the team", "rotate lead", when a team session passes 35% context, or when a lead takes over.
---

# Team run and handoff

Roles, addressing, rotation and resources are in `docs/team.md`; worker rules in
`docs/worker-brief.md`. This skill is the how-to.

## State layout (`~/.flotilla-lead/`)

| Path | What it holds |
|---|---|
| `team/start.sh` | starts `flotilla-root` and `lead` |
| `lead/STATE.md` | lead's current snapshot only, about 150 lines at most |
| `lead/QUESTIONS.md` | the owner queue, one line per question |
| `cards/<item>.md` | one item card per dispatched In-list item |
| `handoffs/<name>.md` | a worker's handoff when it rotates mid-item |
| `reports/<item>-<name>.md` | hand-back reports; `lead` reads these, never worker screens |
| `evidence/<item>/` | checker output, logs, screenshots |
| `log/lead-<date>.md` | append-only notes; grep when needed |

## lead STATE.md shape (rewrite it, do not append)

1. Header: date, open slice, `main` sha, last `merge-check` result and sha, disk free.
2. Live workers: name, worktree, model (read from its screen), item, ports, bar %.
3. Resources: browser leases, compose stack state, kind state, whether `bench` is measuring.
4. NEXT: numbered queue, each item with the gate it waits on.
5. Slice status: one line per In-list item (built, reviewed, merged, ticked).

## Start a worker

```sh
REPO=/Users/abdelwahab/projects/playground/flotilla-stream
WT=/Users/abdelwahab/projects/playground/flotilla-wt/impl-a
git -C $REPO worktree add -b impl/a $WT main     # once; reuse after merge with: git -C $WT reset --hard main (clean worktree only)
SPACE=$(hc get flotilla-root | jq -r '.labels["herdr.space"] // empty')
env -u HC_TERMINAL_ID hc run --bg --name impl-a --parent flotilla-root ${SPACE:+--label herdr.space=$SPACE} \
  --cwd $WT flotilla-implementer \
  "Build the item on card ~/.flotilla-lead/cards/<item>.md. Follow $REPO/docs/worker-brief.md. Your ports: see docs/team.md for impl-a. Report to lead."
```

Check `first_message.sent` in the JSON, then `hc read impl-a --lines 6` for the model.
Templates: `flotilla-implementer`, `flotilla-implementer-sonnet`, `flotilla-platform-engineer`,
`flotilla-bench-runner`, `flotilla-ux-designer` (`hc templates`). A worker that drives a
browser takes a lease first: `agent-browser lease --for <name> --wait 900`.

## When to rotate

- Read the bar, never a self-report: `hc read <name> --lines 3`, find `NN%`.
- Rotate at 35-40% at a clean point: no merge half-done, no message waiting on a reply.

## Rotate steps

1. Finish or park the current merge. `rtk git status` in the main tree; never stash or commit
   the owner's files.
2. Rewrite `lead/STATE.md` (a worker writes `handoffs/<name>.md`).
3. Tell `flotilla-root` you are ready. Root runs `hc kill <name>` and starts the successor
   with the same name (for lead, rerun `~/.flotilla-lead/team/start.sh`). Always pass `--model`.
4. Nobody re-points: senders address the role name.

## Keep a lead's context small

- Startup reads: `docs/team.md`, `lead/STATE.md`, this skill, the open `docs/releases/Rn.md`.
  Nothing else unless a task needs one line of it (grep it).
- Verdicts come from `reports/` files, not screens. To check a worker is alive:
  `hc read <name> --lines 6`.
- Review without pulling the diff in: `rtk git show --stat <sha>`, then `code-reviewer`
  (and `invariant-auditor` for `services/`, `checker/`, `simulator/`) as read-only subagents
  with the sha and the card; verdict under 150 words. Read raw lines only where flagged.
- Wait with `hc wait --children any`, never sleep or poll.

## Merge routine (lead)

1. `scripts/merge-check.sh <worktree>` (add `--integration` when the item touches Redis or
   Kafka paths and the compose stack is up); any FAIL goes back to the worker.
2. Reviewer verdicts against the card.
3. `rtk git merge --ff-only <branch>` in the main tree.
4. Tick the slice's exit-criteria line only with its evidence named.
5. Remove a worktree only when merged, clean and with no live worker.

## Rules every lead carries

- Never answer a worker's permission dialog. A worker stuck on one: kill it, release its
  leases, start a fresh one with brief rule 13 spelled out.
- Dependency changes, ADR acceptance, README numbers, slice scope and tags are the owner's.
- No backticks inside a double-quoted `hc send`.
