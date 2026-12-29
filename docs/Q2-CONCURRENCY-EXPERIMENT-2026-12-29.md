# Q2 数据库替换并发卡点实验（2026-12-29）

对应任务：`task-20261229-172813-3bf2af`（R1 第一步）、设计讨论 `disc-20261229-172204-ce9514` Q2。

## 目的

`sync/lifecycle.go` 的 `ensureDBIdleForReplace` 是「探测 → 关闭 → 归档/替换」：

1. 检查 `-wal` 是否非空；
2. 打开 SQLite，`PRAGMA locking_mode=EXCLUSIVE` + `BEGIN IMMEDIATE`，随后 `ROLLBACK` 并关闭。

检查与替换之间的窗口没有约束。实验验证三件事：

- 现有探测实际能挡住哪些连接（idle 长连接 / 只读事务 / 写事务 / 非空 WAL）；
- probe 通过后到 rename 前，新连接打开并写入会发生什么（barrier 卡点）；
- 符号链接路径与崩溃遗留 WAL 的表现。

## 实验 harness

`sync/q2_race_test.go`（默认跳过，不进入日常回归）：

```bash
AIPMC_Q2_EXPERIMENT=1 CGO_ENABLED=0 go test -count=1 -v -run 'TestQ2' ./sync
```

所有「另一进程」由测试二进制子进程（`AIPMC_Q2_HELPER`）模拟，barrier 用 stdin/stdout 管道同步。

## 结果

### Windows 11（go1.26.3 windows/amd64，modernc.org/sqlite v1.29.5）— 已跑

| 场景 | probe 结果 | 说明 |
|---|---|---|
| 无连接（基线） | ✅ 通过 | 随后 rename 成功 |
| 另一进程 idle 打开连接 | ❌ SQLITE_BUSY | 现有探测在 Windows 能挡住 idle 长连接 |
| 只读事务未结束 | ❌ SQLITE_BUSY | 能挡住 |
| 写事务未结束 | ❌ SQLITE_BUSY | 能挡住 |
| 另一连接写入使 WAL 非空 | ❌ WAL not empty | 能挡住 |
| 崩溃遗留非空 WAL（无连接） | ❌ WAL not empty | 误报；需显式恢复/清理流程 |
| 符号链接 alias 打开 + real 路径 probe | ❌ SQLITE_BUSY（real/link 均拒） | 探测可穿透符号链接；rename 也被 OS 拒绝 |
| **barrier：probe 通过 → 新连接打开并写入 → rename** | 窗口内写入成功 | **rename 失败**（The process cannot access the file...），原库完好、写入保留、staging 未安装、未生成 archived；Bind 返回错误但无数据丢失 |

Windows 结论：OS 文件共享语义（打开句柄存在时 rename 失败）使竞态窗口表现为**安全失败**，不是数据丢失/污染；现有探测在 Windows 比预期更强（连 idle 连接都能挡住）。仍需维护锁避免「必然失败但报错」与 Windows 之外的平台风险，以及处理崩溃遗留 WAL 的误报。

### macOS / Linux — 待跑

同一 harness 可直接运行：

```bash
AIPMC_Q2_EXPERIMENT=1 CGO_ENABLED=0 go test -count=1 -v -run 'TestQ2' ./sync
```

预期需要重点确认（假设，未经实测）：Unix 上 SQLite 锁是 advisory、rename 不受打开句柄阻止；只读事务与 idle 连接可能不阻塞 `BEGIN IMMEDIATE`；旧连接可能继续持有旧 inode 的 fd，rename 后按路径写 `-wal/-shm` 是否落到新库。**在 macOS/Linux 实测结果出来之前，维护锁实现必须按最坏情况设计（持锁覆盖 archive+rename，且所有入口遵守维护标记）。**

## 对维护锁实现的决定与落地（2026-12-29 已实现，待评审/提交）

采用设计讨论中的轻量方案：

1. `db/maintenance.go`：`BeginMaintenance` 用现有跨进程文件锁（Unix `flock` / Windows `LockFileEx`，非阻塞）+ `<db>.maintenance` 标记；`Release` 清标记并放锁；`CheckNotInMaintenance` 在入口检查，stale 标记（持锁进程已崩溃）通过探测 OS 锁自动清理；
2. 入口检查覆盖：`db.openAt`（`Open`/`OpenPath`/`OpenProject`/`SharedProject` 全部汇合点）、`store/discussion`、`discussion`、`main.go eval --db`、`baseline.go`、`sync/snapshot.go`（只读扫描在维护期跳过该库）；
3. `Bind` 在替换既有数据库时先取维护锁，覆盖旧库重开、探测、归档、swap 直到配置保存完成；维护中外部进程调用 `Bind` 返回 `*db.MaintenanceError`。维护锁 owner 自身允许在 Bind 内重开新库；
4. 老版本进程不认标记：继续要求「停止进程 + probe；无法确认则中止」；Windows 上 OS 共享语义兜底（rename 安全失败）；
5. 崩溃遗留：`-wal` 非空但能证明无进程持锁时，仍由 probe 报错；显式恢复路径放在后续 R1 维护命令。
