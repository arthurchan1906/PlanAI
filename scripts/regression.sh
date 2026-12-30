#!/usr/bin/env bash
# 一键回归 gate（2026-12-28 Claude/Codex 审核约定）：
#   客户端 go vet + go test + aipmc-server/m05 vet/test + 客户端/服务端 Windows 交叉编译
# 用法: ./scripts/regression.sh
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SERVER="$ROOT/../aipmc-server"
M05="$ROOT/../aipmc-server/m05"

echo "==> [1/6] aipmc: go vet ./..."
(cd "$ROOT" && CGO_ENABLED=0 go vet ./...)

echo "==> [2/6] aipmc: go test ./..."
(cd "$ROOT" && CGO_ENABLED=0 go test ./...)

if [ -d "$SERVER" ]; then
  echo "==> [3/6] aipmc-server: go vet + go test"
  (cd "$SERVER" && CGO_ENABLED=0 go vet ./... && CGO_ENABLED=0 go test -count=1 ./...)

  echo "==> [4/6] aipmc-server: Windows amd64 cross-build"
  (cd "$SERVER" && CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...)
else
  echo "==> [3/6] skip: $SERVER not found"
  echo "==> [4/6] skip: $SERVER not found"
fi

if [ -d "$M05" ]; then
  echo "==> [5/6] aipmc-server/m05: go vet + go test"
  (cd "$M05" && CGO_ENABLED=0 go vet ./... && CGO_ENABLED=0 go test -count=1 ./...)
else
  echo "==> [5/6] skip: $M05 not found"
fi

echo "==> [6/6] aipmc: Windows amd64 cross-build"
(cd "$ROOT" && CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...)

if [ -n "${AIPMC_DRILL_DB:-}" ]; then
  echo "==> [optional] aipmc-server real DB snapshot drill"
  (cd "$SERVER" && CGO_ENABLED=0 go test -count=1 -v -run TestRealDBSnapshotDrill ./server)
fi

if [ "${AIPMC_REAL_E2E:-0}" = "1" ]; then
  echo "==> [optional] aipmc: real aipmc-server three-device sync E2E"
  (cd "$ROOT" && AIPMC_REAL_E2E=1 CGO_ENABLED=0 go test -count=1 -v -run 'TestRealServerThreeDeviceE2E|TestRealServerUpgradeBackfillE2E|TestRealServerV12BaselineMigrationE2E|TestRealServerCommitsSyncE2E|TestRealServerRebaselineE2E|TestRealServerInterruptedUploadE2E|TestRealServerFullBackupE2E|TestRealDeviceSeedBootstrap|TestRealServerV16MemoryTablesE2E|TestRealBacklogSyncDrill|TestRealPullLatencyWithForegroundWrites' ./sync)
fi

if [ -n "${AIPMC_SYNC_DRILL_DB:-}" ]; then
  echo "==> [optional] aipmc: real large-DB sync drill ($AIPMC_SYNC_DRILL_DB)"
  (cd "$ROOT" && AIPMC_SYNC_DRILL_DB="$AIPMC_SYNC_DRILL_DB" CGO_ENABLED=0 go test -count=1 -v -run TestRealLargeDBSyncDrill ./sync)
fi

if [ "${AIPMC_RACE:-0}" = "1" ]; then
  echo "==> [optional] race detector: store/api/mcp/db/gateway/daemon/sessionmap"
  (cd "$ROOT" && go test -race -count=1 ./store ./api ./mcp ./db ./gateway ./daemon ./sessionmap)
fi

echo "==> regression: all green"
