#!/usr/bin/env bash
# 一键回归 gate（2026-12-28 Claude/Codex 审核约定）：
#   客户端 go vet + go test + aipmc-server/m05 vet/test + Windows 交叉编译
# 用法: ./scripts/regression.sh
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SERVER="$ROOT/../aipmc-server"
M05="$ROOT/../aipmc-server/m05"

echo "==> [1/5] aipmc: go vet ./..."
(cd "$ROOT" && CGO_ENABLED=0 go vet ./...)

echo "==> [2/5] aipmc: go test ./..."
(cd "$ROOT" && CGO_ENABLED=0 go test ./...)

if [ -d "$SERVER" ]; then
  echo "==> [3/5] aipmc-server: go vet + go test"
  (cd "$SERVER" && CGO_ENABLED=0 go vet ./... && CGO_ENABLED=0 go test -count=1 ./...)
else
  echo "==> [3/5] skip: $SERVER not found"
fi

if [ -d "$M05" ]; then
  echo "==> [4/5] aipmc-server/m05: go vet + go test"
  (cd "$M05" && CGO_ENABLED=0 go vet ./... && CGO_ENABLED=0 go test -count=1 ./...)
else
  echo "==> [4/5] skip: $M05 not found"
fi

echo "==> [5/5] Windows amd64 cross-build"
(cd "$ROOT" && CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...)

if [ -n "${AIPMC_DRILL_DB:-}" ]; then
  echo "==> [optional] aipmc-server real DB snapshot drill"
  (cd "$SERVER" && CGO_ENABLED=0 go test -count=1 -v -run TestRealDBSnapshotDrill ./server)
fi

if [ "${AIPMC_REAL_E2E:-0}" = "1" ]; then
  echo "==> [optional] aipmc: real aipmc-server three-device sync E2E"
  (cd "$ROOT" && AIPMC_REAL_E2E=1 CGO_ENABLED=0 go test -count=1 -v -run 'TestRealServerThreeDeviceE2E|TestRealServerUpgradeBackfillE2E|TestRealServerV12BaselineMigrationE2E|TestRealServerCommitsSyncE2E|TestRealServerRebaselineE2E|TestRealBacklogSyncDrill|TestRealPullLatencyWithForegroundWrites' ./sync)
fi

if [ -n "${AIPMC_SYNC_DRILL_DB:-}" ]; then
  echo "==> [optional] aipmc: real large-DB sync drill ($AIPMC_SYNC_DRILL_DB)"
  (cd "$ROOT" && AIPMC_SYNC_DRILL_DB="$AIPMC_SYNC_DRILL_DB" CGO_ENABLED=0 go test -count=1 -v -run TestRealLargeDBSyncDrill ./sync)
fi

if [ "${AIPMC_RACE:-0}" = "1" ]; then
  echo "==> [optional] race detector: store/api/mcp"
  (cd "$ROOT" && go test -race -count=1 ./store ./api ./mcp)
fi

echo "==> regression: all green"
