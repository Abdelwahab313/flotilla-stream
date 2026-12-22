#!/usr/bin/env bash
# Gate before lead fast-forwards main: usage merge-check.sh [worktree] [--integration]
set -uo pipefail

WT=$(cd "${1:-.}" && pwd)
INTEGRATION=0
for a in "$@"; do [ "$a" = "--integration" ] && INTEGRATION=1; done

fail=0
step() {
  local name=$1; shift
  if out=$("$@" 2>&1); then
    echo "PASS $name"
  else
    echo "FAIL $name"; echo "$out" | tail -20; fail=1
  fi
}

BRANCH=$(git -C "$WT" rev-parse --abbrev-ref HEAD)
step "clean worktree ($BRANCH)" test -z "$(git -C "$WT" status --porcelain)"
step "rebased on main" test "$(git -C "$WT" merge-base HEAD main)" = "$(git -C "$WT" rev-parse main)"
step "gofmt" test -z "$(gofmt -l "$WT/services" "$WT/simulator" "$WT/checker" "$WT/cmd" "$WT/internal" 2>/dev/null)"
step "go build" go -C "$WT" build ./...
step "go vet" go -C "$WT" vet ./...
step "go test -race" go -C "$WT" test -race -count=1 ./...
if [ "$INTEGRATION" = 1 ]; then
  step "go test -tags integration" go -C "$WT" test -race -count=1 -tags integration ./...
fi
if [ -f "$WT/web/package.json" ]; then
  step "web typecheck" npm --prefix "$WT/web" run --if-present typecheck
  step "web test" npm --prefix "$WT/web" run --if-present test
fi

echo "SHA $(git -C "$WT" rev-parse HEAD)"
[ "$fail" = 0 ] && echo "MERGE-CHECK PASS" || echo "MERGE-CHECK FAIL"
exit "$fail"
