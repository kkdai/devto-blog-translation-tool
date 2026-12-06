#!/usr/bin/env bash
# Quality gate for the image-translation pipeline (issues #15, #20).
# Runs: gofmt -l, go vet, go build, go test -race -cover, then prints
# coverage for internal/images and internal/gemini. Exits non-zero on any failure.
set -uo pipefail

cd "$(dirname "$0")/.."
fail=0
step() { printf '\n=== %s ===\n' "$*"; }

step "gofmt -l"
unformatted=$(gofmt -l cmd internal 2>&1 || true)
if [ -n "$unformatted" ]; then
  echo "Unformatted files:"; echo "$unformatted"; fail=1
else
  echo "ok"
fi

step "go vet ./..."
go vet ./... || fail=1

step "go build ./..."
go build ./... || fail=1

step "go test -race -cover ./..."
out=$(mktemp)
trap 'rm -f "$out"' EXIT
go test -race -cover -count=1 ./... 2>&1 | tee "$out"
[ "${PIPESTATUS[0]}" -eq 0 ] || fail=1

step "P2 targeted (concurrency / cache / upload retry / pipeline order), -race"
go test -race -count=1 -run 'TestP2_|TestOrderP2_' ./internal/images ./internal/translator || fail=1

step "Issue #20 dense-screenshot integration, -race"
go test -race -count=1 -run 'TestDense_' ./internal/images || fail=1

step "Coverage (target packages)"
for pkg in internal/images internal/gemini; do
  line=$(grep -E "/${pkg}[[:space:]]" "$out" | head -1)
  cov=$(echo "$line" | grep -oE 'coverage: [0-9.]+%' || echo "coverage: n/a")
  printf '%-18s %s\n' "$pkg" "$cov"
done

echo
if [ "$fail" -ne 0 ]; then echo "RESULT: FAIL"; exit 1; fi
echo "RESULT: PASS"
