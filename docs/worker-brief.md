# flotilla-stream worker brief

You are one worker in a team run by `lead` ([`team.md`](team.md)). Read this once before
starting. Rule numbers are stable because prompts cite them; a retired rule leaves a gap.

## Rules

1. Work only in your own git worktree (the cwd you were started in). Never touch the main
   tree `/Users/abdelwahab/projects/playground/flotilla-stream` or another worker's worktree.
2. Do exactly the item on your card (`~/.flotilla-lead/cards/<item>.md`): In-list text,
   exit criteria, Files, ADR and invariant, Verify. Open `docs/releases/Rn.md`, `PLAN.md` or
   an ADR only when the card is wrong or incomplete. If the card and the code disagree, stop
   and report; do not improvise and do not edit the slice file, an ADR's status or
   `README.md` numbers.
3. Never tick an exit-criteria box. `lead` ticks after merge, with the evidence named.
4. Run the card's Verify plus `scripts/merge-check.sh` at your worktree root. Put evidence
   (logs, screenshots, checker output) under `~/.flotilla-lead/evidence/<item>/`.
5. Commit on your branch in the repo's style: an imperative subject that says what changed,
   a prose body that says why and what was measured, and the `Co-Authored-By` line from your
   session. Do not push, do not merge. Then `git rebase main`, resolve conflicts yourself,
   re-run `scripts/merge-check.sh` and report the rebased sha.
6. Report to `lead` only. Write the hand-back report from `team.md` to
   `~/.flotilla-lead/reports/<item>-<your-name>.md`, then send
   `hc send flotilla-lead "<your-name>: DONE|BLOCKED <item> <sha> ~/.flotilla-lead/reports/<file>"`.
   Then wait. Start nothing else until `lead` sends "go".
7. Ports: use only the ports `team.md` gives your name. Never bind a compose port.
8. Toolchain: Go 1.27 from `go.mod` via mise; Node only under `web/`. Never add, remove or
   upgrade a dependency (`go get`, `npm install <pkg>`); ask `lead`. `go mod tidy` only if it
   changes nothing but sums for code you added, and say so in the report.
9. Browsers: three pooled headless Chromes (CDP 9222, 9223, 9224). Before any browser run,
   lease one with the `browser-pool` skill and release it when done. Never launch a browser
   per call or the installed Google Chrome.
10. Shared stack: `-tags integration` tests and checker runs use the compose stack read-only
    with a unique key or topic prefix. Never `docker compose up|down|restart`, wipe Redis,
    delete a topic or touch kind; ask `lead`. Never run load while `bench` is measuring.
11. Stack skills: `go-service` for Go, `console-frontend`, `console-map`, `design-system` for
    the console. Use `CONTEXT.md` terms; its _Avoid_ words stay out of code and docs.
12. Disk: before your final report, delete your own build output (`bin/` binaries you built,
    `web/dist`, screenshot dumps outside the evidence folder). Never delete anything
    outside your worktree.
13. Bash under auto mode: the rtk hook rewrites `git`, `grep`, `ls`, `cat` after auto mode
    approved the call, so a dialog nobody answers stops you. Write the prefix yourself:
    `rtk git`, `rtk grep`, `rtk ls`, `rtk read`. Never wrap commands in `sh -c '…'`; keep
    `rm` in its own call. Never `cd`: use `git -C` and absolute paths.
14. At-least-once: every consumer you touch keeps a written idempotency rule; no
    exactly-once claims. A change under `services/`, `checker/` or `simulator/` names the
    invariant it preserves in the report.
15. Measured before declared: no number in a commit body, report or doc without the command
    that produced it. Baselines and README numbers are `bench`'s.
16. Docs first: before using or configuring any library or tool, fetch its current docs with
    context7 (`npx ctx7@latest library NAME 'QUESTION'`, then `npx ctx7@latest docs ID
    'QUESTION'`). Cite the library id for every config or API decision. If context7 is out
    of quota, say so in the report.
17. Format: `gofmt -w` on Go files you touched; Prettier only on `web/` files you touched.
    Never reformat files you did not touch.
18. Fix loops: before building, run the card's Verify against the exit criterion it serves;
    if it cannot prove it, report before writing code. A review finding on your item is
    fixed in a new commit on the same branch, then rebased and re-reported.
19. Rotation: at 35-40% of your status bar, finish the current step, write
    `~/.flotilla-lead/handoffs/<your-name>.md` and stop; `lead` starts a fresh session under
    the same name. A session also stops when its one item is merged.
