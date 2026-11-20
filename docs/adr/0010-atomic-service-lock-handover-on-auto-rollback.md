# ADR-010：`OBSERVING -> FAILED` 触发自动回滚时的服务锁原子移交

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q10`
- **作用范围**：`internal/deploy`（服务锁、状态机、回滚编排）、`internal/store`（`T10` 短事务）、`internal/rollback`
- **关联决策**：[ADR-004](0004-sqlite-driver-version-and-wal-baseline.md)、[ADR-006](0006-four-table-minimal-columns-and-409-lock-rejection.md)、[ADR-008](0008-rollback-7-state-flow-and-no-recursive-rollback.md)、[ADR-012](0012-switching-crash-recovery-traffic-first-reconciliation.md)
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。

## 一、背景与依据

1. **同服务互斥与观察窗持锁要求**：DeployPulse 通过“进程内 per-service 互斥锁 + SQLite `service_locks` 表（以 `service_name` 为主键）”确保同一服务的发布与回滚严格串行，且在 `OBSERVING` 观察窗期间持续持锁，防止新发版打断正在观察的版本。
2. **两阶段释锁再抢锁的插队竞态（TOCTOU）**：当处于 `OBSERVING` 的异常单 `D_bad` 触发 `T10 (OBSERVING -> FAILED)` 时，若采用“先释放 `service_locks` → 再异步创建 `auto_rollback` 单重新抢锁”的做法，在释放锁与重新抢锁之间的毫秒级空窗期内，外部 CLI `deploy` 或 Git Webhook 可能抢先夺走服务锁，导致自动回滚因锁冲突失败，使故障版本继续滞留线上。
3. **零跳态与短事务约束**：[ADR-008](0008-rollback-7-state-flow-and-no-recursive-rollback.md) 要求新建回滚单初始状态必须为 `PENDING`（禁止跳过 `PENDING` 直写 `BUILDING`）；[ADR-004](0004-sqlite-driver-version-and-wal-baseline.md) 要求 SQLite 写事务严禁跨越 Docker 或 Nginx 等外部 I/O（单次写事务持锁 `< 100ms`）。

## 二、决策内容

### 2.1 `T10` 单短事务原子锁移交

当处于 `OBSERVING` 的发布单 `D_bad` 收到通过过滤与去重的有效故障事件（Alertmanager 告警或 Docker `oom`/`die`），且**已完成采样冻结与留证报告落盘**后，控制面在**单个 SQLite 短事务**内按条件执行以下两个确定性分支之一：

- **分支 A：满足自动回滚条件**（未处于冷却期、本次失败计数 `+1` 后仍 `< circuit_breaker_threshold`、`services.stable_*` 非空，且 `D_bad.trigger_type` 为常规发布单 `cli`/`webhook`）：
  1. **原单 CAS 终结**：执行 `UPDATE deployments SET status = 'FAILED', error_reason = ?, finished_at = ? WHERE id = D_bad AND status = 'OBSERVING'`，强制校验 `RowsAffected == 1`（若为 `0` 则立即回滚事务并退出，天然保障多源并发幂等）。
  2. **更新服务失败计数与时间戳**：更新 `services.consecutive_failures = consecutive_failures + 1`、`last_rollback_at = now`（配合 `incident_reports` 持久化 `dedup_key` 约束）。
  3. **新建 `PENDING` 态自动回滚单**：插入新发布单 `D_rb`（`trigger_type = 'auto_rollback'`、`rollback_of = D_bad`，目标版本与镜像摘要取自 `services.stable_*`），**初始状态严格为 `PENDING`**。
  4. **原子改绑持久化服务锁**：在同一事务内执行 `UPDATE service_locks SET deploy_id = D_rb, ... WHERE service_name = ? AND deploy_id = D_bad`（强校验 `RowsAffected == 1`），同时在进程内将服务互斥锁所有权直接移交给回滚执行协程，**全程不产生任何无锁空窗期**。
  5. **事务提交后立即推进 `T1`**：短事务提交成功后，调度器立即在事务外驱动 `D_rb` 执行 `T1 (PENDING -> BUILDING)`，开始历史稳定镜像定位与 SHA-256 二次校验。

- **分支 B：不满足自动回滚条件**（处于冷却期 / 本次 `+1` 后 `>= circuit_breaker_threshold` / 无稳定基线 / `D_bad` 本身即为 `auto_rollback` 或 `manual_rollback`）：
  - 在同一 SQLite 短事务内完成：原单 CAS `OBSERVING -> FAILED` + 更新失败计数与熔断状态（若加 1 后达阈值、无稳定基线或本单为 `auto_rollback`，则置 `circuit_state = OPEN`、`circuit_opened_at = now`）+ **按 `WHERE service_name = ? AND deploy_id = D_bad` 释放 `service_locks`**；事务提交后同步释放进程内互斥锁。

### 2.2 锁移交临界点崩溃恢复兜底（与 [ADR-012](0012-switching-crash-recovery-traffic-first-reconciliation.md) 衔接）

- 若分支 A 的短事务刚提交完成（此时 `D_bad = FAILED`、`D_rb = PENDING`、`service_locks.deploy_id = D_rb`），在 `D_rb` 尚未推进 `T1 (PENDING -> BUILDING)` 前控制面遭遇 `kill -9` 崩溃重启：
  - 启动收敛 `ReconcileOnStartup()` 按 `S10a` 规则扫描到处于 `PENDING` 且 `trigger_type == auto_rollback` 的 `D_rb`；
  - 将 `D_rb` 经 `T2 (PENDING -> FAILED, error_reason = interrupted_by_restart)` 置为失败；
  - 遵循 [ADR-008](0008-rollback-7-state-flow-and-no-recursive-rollback.md) 规则，直接将 `services.circuit_state` 置为 `OPEN`（记录 `circuit_opened_at = now`），并按 `deploy_id = D_rb` 安全释放 `service_locks`，避免产生死锁或失控重试。

## 三、方案权衡

| 候选方案 | 改动影响半径 | 潜在失效模式 | 回退成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：`T10` 单短事务内原子完成原单 `FAILED` + 新建 `PENDING` 回滚单 + `service_locks.deploy_id` 改绑，提交后驱动 `T1` | 集中在 `internal/store` 的单事务 DAO 方法与 `internal/deploy` 的锁移交逻辑，严格符合 4 表与 7 态 10 边约束 | 若事务提交后、执行 `T1` 前进程崩溃，需由 `ReconcileOnStartup` 识别 `PENDING` 态的 `auto_rollback` 单（已由 2.2 节闭环处理并直达 `OPEN`） | 低（仅涉及局部事务逻辑，不改变表结构） |
| **方案 B（否决）**：`T10` 先释放服务锁并提交原单 `FAILED`，再由异步协程新建回滚单重新争抢 `service_locks` | 表面看似解耦 | ① 存在 TOCTOU 竞态空窗：外部 CLI/Webhook 并发请求可趁机抢走服务锁，导致自动回滚因 `409` 被拒而无法止血；② 若为解决抢锁失败而引入后台重试队列，又会违背不引入队列中间件的边界 | 中（修复线上插队竞态最终仍需重构为单事务原子移交） |

## 四、验收标准

| 验收项 | 验收断言与红线 |
| :--- | :--- |
| **零插队并发竞态单测（关联 `S11a`）** | 在 `D2` 触发 `T10` 自动回滚的临界点，并发发起 `>= 10` 个同服务 CLI/Webhook 发布请求：断言外部请求 **100%** 被同步返回 HTTP `409` 拒绝（零插队），`D3(auto_rollback)` 无缝接管原服务锁走完 `PENDING -> T1 -> BUILDING`，且 `go test -v -race ./...` 零竞态 |
| **`S7c`（多源并发触发幂等）** | Alertmanager 告警与 Docker `oom`/`die` 事件并发到达同一 `D2`：依赖 `T10` CAS `RowsAffected == 1` 确保仅首个事件完成原子锁移交，其余事件安全退出，`COUNT(rollback_of = 'D2') == 1` |
| **`S10a` 临界崩溃恢复（关联 `S9f`）** | 在 `T10` 锁移交短事务提交后、`T1` 执行前注入崩溃并重启：启动收敛将 `PENDING` 态的 `D3(auto_rollback)` 经 `T2` 置为 `FAILED(interrupted_by_restart)`，同时置 `services.circuit_state == OPEN` 并释放 `service_locks` |
| **短事务耗时边界** | `T10` 锁移交数据库事务内不包含任何 Docker SDK、Nginx 或网络 I/O 调用，单次事务持锁耗时 `< 100ms` |

## 五、未实测边界

- 截至 `2026-11-20`，`internal/store` 的锁移交短事务 DAO 与 `internal/deploy` 的内存互斥锁移交逻辑尚未编码实现；高并发移交下的 SQLite WAL 表现将在阶段三实现与阶段四 `-race` 竞态压测中实测验证。
