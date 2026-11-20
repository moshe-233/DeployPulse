# ADR-0012：`SWITCHING` 崩溃重启三方交叉核验与实测流量优先收敛决策树

| 元信息项 | 内容 |
| :--- | :--- |
| **状态** | `Accepted` |
| **日期** | `2026-11-20` |
| **对应议题** | `Q12`（归并 `D-S6` + `D-NFR-08`，主人已拍板采用推荐方案 A） |
| **作用范围** | `internal/deploy`（`ReconcileOnStartup`、`DP-3.7`）、`internal/nginx`、`internal/store` |
| **关联 ADR** | [ADR-0006](0006-four-table-minimal-columns-and-409-lock-rejection.md)、[ADR-0008](0008-rollback-7-state-flow-and-no-recursive-rollback.md)、[ADR-0009](0009-circuit-breaker-failure-counting-and-open-boundary.md)、[ADR-0010](0010-atomic-service-lock-handover-on-auto-rollback.md)、[ADR-0011](0011-drain-timeout-keep-old-container-and-active-slot.md) |
| **不可变声明** | **Append-Only 受保护契约**：本 ADR 一经 `Accepted` 禁止原地修改或静默覆写；若后续调整裁决，必须新增编号 ADR 并通过 `Supersedes` 声明演进。 |

---

## 一、背景与事实依据

1. **重启不死锁与禁止盲抢锁红线**：`AGENTS.md` 与 `docs/development-guide.md`（第 1 节、第 3 节 `DP-3.7`、第 4 节）强制规定控制面异常退出重启时必须执行启动收敛 `ReconcileOnStartup()`，对齐所有非终态发布单并安全释放无效服务锁，**不得仅凭 PID 或 TTL（`expires_at`）强抢仍有效的锁**（防范长耗时构建被误抢与 OS PID 回绕重用误判）。
2. **Nginx 三事实分离原则**：`docs/development-guide.md`（第 3 节 `DP-P3`、第 4 节“Nginx 校验与排空”）引用 [Nginx 控制文档](https://nginx.org/en/docs/control.html) 指出——**磁盘配置、`reload` 命令返回值、当前实际处理流量的 worker 是三个不同事实**。因此重启恢复绝不能仅读取磁盘文件就断言切流是否生效。
3. **两类高危崩溃窗口与阶段一发现的误杀陷阱**：
   - 窗口一（`S10b`）：`os.Rename` 覆盖磁盘 upstream 后、`nginx -s reload` 执行前崩溃——磁盘配置已指向新槽位，但线上 Nginx worker 仍服务旧槽位；
   - 窗口二（`S10c`）：`nginx -s reload` 生效后、SQLite DB 提交 `OBSERVING` / `active_slot` 前崩溃——此时旧容器往往尚未排空仍健康存活，但**新容器已经真实承接线上流量**！若以“旧容器是否存活”为第一判据回切并删新容器，会直接强杀在线流量容器制造全站 502。

---

## 二、最终裁决（确定性不变量，采用推荐方案 A）

### 2.1 单实例保护与三方交叉核验前置锚点

- **单实例防双开与锁所有权验证**：严格遵守单机单守护进程边界（`NG-V9`，参见 [ADR-0002](0002-v1-deployment-topology-and-p0-gate.md)），`deploypulsed` 启动时通过进程级单实例锁文件（如 `flock`）确认宿主机不存在活跃旧守护进程，并结合 `service_locks.holder_instance_id`（[ADR-0006](0006-four-table-minimal-columns-and-409-lock-rejection.md)）识别跨启动世代。**运行期严禁凭 `expires_at < now` 或单一 `kill(holder_pid, 0)` 强抢有效锁**。
- **三方交叉核验事实源（覆盖全部非终态）**：
  1. **磁盘配置事实**：Nginx 正式 upstream 文件头部元数据（写入 `deploy_id`、`slot` 与容器地址）；
  2. **容器状态与 Labels 事实**：通过 Docker Engine SDK Inspect 核验托管容器运行态及必写 Labels（`deploypulse.service`、`deploypulse.deploy_id`、`deploypulse.slot`、`deploypulse.version`、`deploypulse.image_sha256`）及 `deployments.container_id`；
  3. **真实线上流量归属事实**：经 Nginx 真实入口发起 HTTP 探针读取实际响应携带的运行 `deploy_id`/版本，连同 SQLite DB `services`/`deployments` 记录完成交叉比对。
- **第一判据铁律**：`SWITCHING` 崩溃重启收敛的**第一判据必须是「实测线上流量归属」**，严禁以「旧容器是否存活」决定是否删除新容器。

### 2.2 `ReconcileOnStartup()` 全断点确定性收敛决策树（`S10a`～`S10e` + 双槽皆坏）

| 崩溃断点 / 场景 | 实测线上流量与容器状态 | 确定性收敛动作与状态跃迁 | 服务锁处置（`service_locks`） |
| :--- | :--- | :--- | :--- |
| **`S10a`：`PENDING` / `BUILDING` / `PRECHECKING`** | 切流尚未启动，线上流量仍在旧槽位 | 清理属于当前单的残留新槽位容器、临时配置与 Prometheus 目标；经 `T2`/`T4`/`T6` 置 `FAILED(interrupted_by_restart)`；**若本单为 `auto_rollback`（含 `T10` 原子移交锁后在 `PENDING` 崩溃，见 [ADR-0010](0010-atomic-service-lock-handover-on-auto-rollback.md)），按 [ADR-0008](0008-rollback-7-state-flow-and-no-recursive-rollback.md) 直置 `circuit_state = OPEN`** | 确认收敛终结后按 `deploy_id` 释放锁 |
| **`S10b`：`SWITCHING`（`os.Rename` 后 `reload` 前）** | **实测线上流量仍在旧槽**（磁盘已指新槽、worker 仍服务旧槽，三方失配） | **推荐方案 A（保守回退）**：用保留的旧配置备份还原磁盘 upstream 指向旧槽，清理未接流的新槽位容器与 Prometheus 目标，确保 `services.active_slot = 旧槽`；经 `T8` 置 `FAILED(interrupted_before_reload)`（按 [ADR-0009](0009-circuit-breaker-failure-counting-and-open-boundary.md) 常规单 `+1` / `auto_rollback` 直达 `OPEN`） | 确认收敛终结后按 `deploy_id` 释放锁 |
| **`S10c`：`SWITCHING`（`reload` 生效后 DB 提交前）** | **实测线上流量已在新槽**（在线新容器健康） | **绝对红线：严禁删除正在承接流量的在线新容器！**<br>① 若旧容器仍存活未排空：先对旧容器补执行**无强杀排空下线**（严格遵循 [ADR-0011](0011-drain-timeout-keep-old-container-and-active-slot.md) / `S6`：排空归零后 `SIGTERM` 优雅停止；若超时仍有在途请求则保留旧容器不强杀、同步 `active_slot = target_slot`、经 `T8` 置 `FAILED(drain_timeout_in_flight)` 计 `+1` 或 `auto_rollback` 置 `OPEN`，随后释锁）；<br>② 旧容器已停或排空完成后：原子同步 `services.active_slot = target_slot`，经合法迁移 **`T7 (SWITCHING -> OBSERVING)`** 补记 `switched_at = 重启确认时刻`、`observation_deadline = switched_at + observe_duration`，挂载环形采样器与 Events 订阅进入续观 | **绝不提前释锁！** 原子重绑 `service_locks`（更新 `holder_pid`/`holder_instance_id` 至新控制面实例）并**持续持锁续观**，仅在后续收敛至 `T9` 或非移交 `T10` 终态后释锁 |
| **`S10-dual-fail`：`SWITCHING` 双槽皆坏** | 实测线上流量不可达且新旧双槽容器均不健康 | 原单经 `T8` 置 `FAILED(interrupted_both_slots_unhealthy)`，**直接置 `services.circuit_state = OPEN`**、`circuit_opened_at = now`，等待人工介入 | 收敛完成后按 `deploy_id` 释放锁 |
| **`S10d`：`OBSERVING` 中途崩溃** | 依据新容器状态与独立 `deployments.observation_deadline`（严禁复用 `updated_at`）分流 | ① **新容器已异常退出**：补采可用 Inspect/Logs/cgroup 证据，走 `T10 (OBSERVING -> FAILED)`（满足条件则按 [ADR-0010](0010-atomic-service-lock-handover-on-auto-rollback.md) 原子移交回滚锁，冷却/熔断则释锁）；<br>② **新容器健康且 `now < observation_deadline`**：**原地续观**（不发起 `OBSERVING -> OBSERVING` 状态写），恢复采样器与 Events 订阅直至到期；<br>③ **新容器健康且 `now >= observation_deadline` 且无未决异常**：经 `T9 (OBSERVING -> SUCCEEDED)`（严格按 [ADR-0009](0009-circuit-breaker-failure-counting-and-open-boundary.md) `trigger_type` 分支处置 `stable_*` 与 `consecutive_failures`） | ① 分支按 `T10` 规则移交或释锁；<br>② **原地续观分支绝不提前释锁**，原子重绑 `service_locks` 至新守护进程并持续持锁至终态；<br>③ `T9` 终态后按 `deploy_id` 释放锁 |
| **`S10e`：运行期长构建或 PID 重用** | 控制面存活且正常持锁执行 | 运行期任何路径**严禁**凭 `expires_at` 到期或单一 PID 检查覆盖/窃取锁；锁仅能由当前持有者终态释放或由单实例启动收敛接管/释放 | 保持原持有者独占 |

---

## 三、备选方案与三维权衡表

| 决策维度 | 备选方案 | 改动影响半径 | 潜在失效模式 | 回滚成本 |
| :--- | :--- | :--- | :--- | :--- |
| **`S10b`（rename 后 reload 前崩溃）收敛方向** | **备选 B（激进前推）**：若新容器健康则自动补执行 `nginx -s reload` 并推进进入 `OBSERVING` | 须在重启收敛中复制完整切流、流量验证与排空流程 | 崩溃间隔内外部环境或运维意图可能已变化（例如运维主动 `kill -9` 试图紧急中止坏版本），自动前推会违背操作意图把未完成切流强推上线 | **中**：保守回退更符合最小惊奇原则，失败后运维只需重新触发发布 |
| **`S10c`（reload 后 DB 提交前崩溃）终态选择** | **备选 B（一刀切 `FAILED` 不续观）**：无论流量归属一律将中断的 `SWITCHING` 单置 `FAILED` 并释锁 | 启动收敛代码较短 | ① 若误删新容器直接造成全站 502；② 若保留新容器却不走 `T7` 续观，则在线新版本彻底脱离 `OBSERVING` 环形采样与自动回滚托管，等同无保护裸奔 | **高**：破坏状态机对在线版本的托管闭环 |

---

## 四、可证伪验收锚点（直通阶段 3 / 阶段 6 验收测试）

| 锚点 | 目标阶段 | 可机测断言与禁止放水红线 |
| :--- | :--- | :--- |
| **`S10a`（`PENDING`/`BUILDING`/`PRECHECKING` 断点 `kill -9`）** | `DP-P3` / `DP-P6` | 3 断点分别 `kill -9` 重启：线上流量仍由旧槽服务 0 中断、残留新槽清理、`D_cur == FAILED(interrupted_by_restart)`、`service_locks` 释放后可继续新发版；`auto_rollback` 在 `PENDING` 崩溃额外断言 `circuit_state == OPEN` |
| **`S10b`（`os.Rename` 后 `reload` 前 `kill -9`）** | `DP-P3` / `DP-P6` | 断点处磁盘 upstream 指向新槽而线上响应为旧槽：重启后磁盘 upstream 恢复旧槽备份、新槽容器清理、`active_slot == 旧槽`、`D_cur == FAILED(interrupted_before_reload)`、锁释放 |
| **`S10c`（`reload` 生效后 DB 提交前 `kill -9`）** | `DP-P3` / `DP-P6` | 断点处实测线上响应已为新槽、DB 仍停 `SWITCHING`：重启后**在线新容器零中断未被删**、残留旧容器按 `S6` 无强杀排空下线、`active_slot` 同步为新槽、`D_cur` 经 `T7` 进入 `OBSERVING` 且写入 `switched_at`/`observation_deadline`、**续观期内 `service_locks` 重绑新 `holder_instance_id` 且持续持锁拒绝并发新发布**，到期收敛 `SUCCEEDED` 后才释锁 |
| **`S10d`（`OBSERVING` 断点 `kill -9`）** | `DP-P3` / `DP-P6` | 分别测试：① 未到期健康 → 重绑持续持锁原地续观（无 `OBSERVING->OBSERVING` 写）直至到期 `SUCCEEDED` 释锁；② 已到期健康 → 直接 `T9` 收敛释锁；③ 崩溃期间新容器 OOM → 补采证据走 `T10` 自动回滚 |
| **`S10e`（禁止 TTL/PID 盲抢锁）** | `DP-P3` / `DP-P6` | 模拟活跃持锁超过 `expires_at` 及模拟同号 PID：并发请求 100% 遇 `409` 拦截，严禁抢占覆盖有效锁 |
| **`S10-dual-fail`（双槽异常）** | `DP-P3` / `DP-P6` | 模拟重启时新旧双槽容器均不可用：原单 `FAILED`、`circuit_state == OPEN`、锁释放 |

---

## 五、未实测假设显式声明

- 截至 `2026-11-20`，`ReconcileOnStartup()`、Nginx 配置元数据渲染与真实 `kill -9` 故障注入钩子尚未编写实现；
- `S10a`～`S10e` 与 `S10-dual-fail` 均为**待实测验收红线**，将在 `DP-P3`（`DP-3.7` 出口）及 `DP-P6`（`scripts/e2e_drill.sh` 场景 6 与核心竞态单测）中以真实控制面进程 `kill -9` 复现验证。
