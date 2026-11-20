# ADR-0010：`OBSERVING -> FAILED` 触发自动回滚时的服务锁原子移交

| 元信息项 | 内容 |
| :--- | :--- |
| **状态** | `Accepted` |
| **日期** | `2026-11-20` |
| **对应议题** | `Q10`（对应 `D-S5`，主人已拍板采用推荐方案 A） |
| **作用范围** | `internal/deploy`（`DP-3.2`、`DP-3.3`、`DP-3.6`）、`internal/store`（`T10` 短事务）、`internal/rollback` |
| **关联 ADR** | [ADR-0004](0004-sqlite-driver-version-and-wal-baseline.md)、[ADR-0006](0006-four-table-minimal-columns-and-409-lock-rejection.md)、[ADR-0008](0008-rollback-7-state-flow-and-no-recursive-rollback.md)、[ADR-0012](0012-switching-crash-recovery-traffic-first-reconciliation.md) |
| **不可变声明** | **Append-Only 受保护契约**：本 ADR 一经 `Accepted` 禁止原地修改或静默覆写；若后续调整裁决，必须新增编号 ADR 并通过 `Supersedes` 声明演进。 |

---

## 一、背景与事实依据

1. **锁生命周期与防雪崩并发风险**：DeployPulse 在单机内通过「进程内 per-service 内存互斥 + SQLite `service_locks`（`service_name` 主键）」保证同服务串行编排，且 `OBSERVING` 观察窗全程持续持锁以防新发版冲断观察归因（`docs/development-guide.md` 第 3 节 `DP-3.2`、阶段一终审定稿）。
2. **TOCTOU 插队竞态窗口**：若观察窗内异常单 `D_bad` 执行 `T10 (OBSERVING -> FAILED)` 时，采用“先释放 `service_locks` → 再异步创建 `auto_rollback` 单重新抢锁”的两阶段模式，在释放锁与重新抢锁之间的毫秒窗口内，外部 CLI `deploy` 或 Git Webhook 极易抢先夺锁并推送新版本，直接阻断自动回滚止血、破坏服务互斥序列化保证。
3. **无跳态与短事务约束**：[ADR-0008](0008-rollback-7-state-flow-and-no-recursive-rollback.md) 禁止新建回滚单跳过 `PENDING` 直写 `BUILDING`；[ADR-0004](0004-sqlite-driver-version-and-wal-baseline.md) 要求所有 SQLite 事务严禁跨越 Docker/Nginx 长耗时 I/O（单事务持锁目标 `< 100ms`）。

---

## 二、最终裁决（确定性不变量，采用推荐方案 A）

### 2.1 `T10` 单短事务原子移交契约

当处于 `OBSERVING` 的发布单 `D_bad` 收到通过过滤与去重的有效故障事件（Alertmanager 告警或 Docker `oom`/`die`），且**留证冻结与报告落盘前置完成**后，控制面根据防雪崩条件在**单次 SQLite 短事务**内执行确定性分支：

- **分支 A：满足自动回滚条件**（非冷却期抑制、当前加 1 后严格小于熔断阈值（`< circuit_breaker_threshold`）、存在非空 `services.stable_*`、且 `D_bad.trigger_type` 为常规发布单 `cli`/`webhook`，即非 `auto_rollback` 且非 `manual_rollback`）：
  1. **原单 CAS 终结**：执行带前置条件的更新 `WHERE id = D_bad AND status = 'OBSERVING'` → `status = 'FAILED'`、`error_reason`、`finished_at`，强校验 `RowsAffected == 1`（若 `== 0` 立即回滚事务中止，实现多源并发天然幂等）；
  2. **服务状态更新**：更新 `services.consecutive_failures = consecutive_failures + 1`、`last_rollback_at = now`（与留证索引 `incident_reports` 落库协同，带持久化 `dedup_key`）；
  3. **新建 `auto_rollback` 单（严格零跳态）**：插入新发布单 `D_rb`（`trigger_type = 'auto_rollback'`、`rollback_of = D_bad`、目标版本/摘要取 `services.stable_*`），**初始状态严格为 `PENDING`**，**严禁跳过 `PENDING` 直接写入 `BUILDING`**；
  4. **原子移交持久化锁**：同一事务内执行 `UPDATE service_locks SET deploy_id = D_rb, ... WHERE service_name = ? AND deploy_id = D_bad`（强校验 `RowsAffected == 1`），进程内同步将服务互斥所有权由原观察协程移交至回滚调度协程，**对外不出现任何无锁空窗**；
  5. **事务提交后立即驱动 `T1`**：短事务提交完毕后，调度器立即执行 `D_rb` 的合法迁移 `T1 (PENDING -> BUILDING)` 进入稳定镜像定位与 SHA-256 校验（所有 Docker/Nginx I/O 均在事务外执行）。

- **分支 B：不满足上述任一条件（冷却抑制 / 加 1 后达熔断阈值 `>= circuit_breaker_threshold` / 无稳定制品 / `D_bad` 本身为 `auto_rollback` 或 `manual_rollback`）**：
  - 同一 SQLite 短事务内完成：原单 CAS `OBSERVING -> FAILED` + 计数/熔断态更新（若加 1 后 `>= circuit_breaker_threshold`、无稳定制品或本单为 `auto_rollback` 则置 `circuit_state = OPEN`、`circuit_opened_at = now`）+ **按 `WHERE service_name = ? AND deploy_id = D_bad` 释放 `service_locks`**，提交后同步释放进程内内存互斥锁。

### 2.2 原子移交临界崩溃兜底（与 [ADR-0012](0012-switching-crash-recovery-traffic-first-reconciliation.md) 闭环）

- 若分支 A 的短事务刚刚提交成功（`D_bad = FAILED`、`D_rb = PENDING`、`service_locks.deploy_id = D_rb`），在 `D_rb` 尚未执行 `T1 (PENDING -> BUILDING)` 之前控制面遭 `kill -9` 崩溃重启：
  - `ReconcileOnStartup()` 按 `S10a` 规则扫描到处于 `PENDING` 且 `trigger_type == auto_rollback` 的 `D_rb`；
  - 经合法边 `T2 (PENDING -> FAILED, error_reason = interrupted_by_restart)` 终结 `D_rb`；
  - 遵循 [ADR-0008](0008-rollback-7-state-flow-and-no-recursive-rollback.md) 铁律，直接置 `services.circuit_state = OPEN`、`circuit_opened_at = now`，并按 `deploy_id = D_rb` 安全释放 `service_locks`，杜绝僵尸锁死锁与无控重试。

---

## 三、备选方案与三维权衡表

| 方案 | 改动影响半径 | 潜在失效模式 | 回滚成本 |
| :--- | :--- | :--- | :--- |
| **选定方案 A**：`T10` 单短事务内原子完成原单 `FAILED` + 新建 `PENDING` 回滚单 + `service_locks.deploy_id` 改绑，提交后经 `T1` 执行 | 仅集中于 `internal/store` 单事务 DAO 方法与 `internal/deploy` 锁交接句柄，完全遵循 4 表与 7 态 10 边契约 | 若移交后进程在执行 `T1` 前瞬间崩溃，需依赖 `ReconcileOnStartup` 识别 `PENDING` 的 `auto_rollback` 单（已由 `2.2` 节闭环直达 `OPEN`） | **低**：局部事务逻辑，无表结构侵入 |
| **备选方案 B**：`T10` 先释放服务锁并提交原单 `FAILED`，再由回滚守护异步新建回滚单重新争抢 `service_locks` | 改动较小、看似解耦 | ① 存在致命 TOCTOU 空窗：外部 CLI/Webhook 并发插队抢走锁，导致自动回滚被 HTTP `409` 拒绝而放弃止血，受损版本继续在线服务；② 需额外维护重试队列，违背不引入队列中间件红线 | **中**：后期修复线上并发插队竞态仍需重构回原子移交事务 |

---

## 四、可证伪验收锚点（直通阶段 3 / 阶段 6 验收测试）

| 锚点 | 目标阶段 | 可机测断言与禁止放水红线 |
| :--- | :--- | :--- |
| **零插队并发竞态单测（联动 `S11a`）** | `DP-P3` / `DP-P6` | 在 `D2` 触发 `T10` 自动回滚的临界点并发释放 `>= 10` 个同服务 CLI/Webhook 发布请求：断言 **100%** 外部请求被同步返回 HTTP `409` 拒绝（零插队），`D3(auto_rollback)` 严格拿到原锁走完 `PENDING -> T1 -> BUILDING`，`go test -v -race ./...` 0 竞态 |
| **`S7c`（多源并发触发幂等）** | `DP-P5` / `DP-P6` | Alertmanager 告警与 Docker `oom`/`die` 并发到达同一 `D2`：依靠 `T10` CAS `RowsAffected == 1` 仅首条成功完成原子移交，其余安全退出，`COUNT(rollback_of = 'D2') == 1` |
| **`S10a` 临界崩溃兜底（联动 `S9f`）** | `DP-P3` / `DP-P6` | 在 `T10` 短事务提交后、`T1` 执行前注入故障模拟重启：启动收敛将 `PENDING` 的 `D3(auto_rollback)` 经 `T2` 置 `FAILED(interrupted_by_restart)`、`services.circuit_state == OPEN`、`service_locks` 释放无残留 |
| **短事务边界断言** | `DP-P2` / `DP-P6` | 移交事务内严禁包含任何 Docker SDK / Nginx / HTTP 网络调用，纯 SQLite 事务持锁 `< 100ms` |

---

## 五、未实测假设显式声明

- 截至 `2026-11-20`，`internal/store` 的 SQLite 事务 DAO 与 `internal/deploy` 的内存互斥锁交接句柄尚未实现；
- SQLite WAL 下并发读写与 `busy_timeout >= 5000ms` 在高并发移交下的实际表现（[ADR-0004](0004-sqlite-driver-version-and-wal-baseline.md)）尚未实测，将在 `DP-P2`、`DP-P3` 与 `DP-P6` 的 `-race` 并发压测中验证。
