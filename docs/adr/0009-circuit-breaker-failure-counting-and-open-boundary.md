# ADR-0009：`consecutive_failures` 全路径计数规则与 `OPEN` 态下 `manual_rollback` 边界

| 元信息项 | 内容 |
| :--- | :--- |
| **状态** | `Accepted` |
| **日期** | `2026-11-20` |
| **对应议题** | `Q09`（归并 `D-NFR-06` + `D-S10`，主人已拍板采用推荐方案 A） |
| **作用范围** | `internal/rollback`（`DP-5.4`、`DP-5.6`）、`internal/deploy`（`T1`/`T4`/`T6`/`T8`/`T9`/`T10`）、`internal/api` |
| **关联 ADR** | [ADR-0006](0006-four-table-minimal-columns-and-409-lock-rejection.md)、[ADR-0007](0007-timing-inequalities-probe-and-zero-502-thresholds.md)、[ADR-0008](0008-rollback-7-state-flow-and-no-recursive-rollback.md)、[ADR-0011](0011-drain-timeout-keep-old-container-and-active-slot.md) |
| **不可变声明** | **Append-Only 受保护契约**：本 ADR 一经 `Accepted` 禁止原地修改或静默覆写；若后续调整裁决，必须新增编号 ADR 并通过 `Supersedes` 声明演进。 |

---

## 一、背景与事实依据

1. **防雪崩回滚契约要求**：`AGENTS.md` 与 `docs/development-guide.md`（第 1 节、第 4 节、第 3 节 `DP-P5`/`DP-P6`）要求自动回滚必须具备冷却窗口、连续失败熔断锁定（默认阈值 `3`，置 `circuit_state = OPEN`）且仅支持人工 `unlock` 恢复，并明确指出“不能只写阈值为 3 就视作完整契约，必须明确计数增减、清零、无稳定制品及 `unlock` 规则”。
2. **阶段一审计识别的三大隐蔽缺陷**：
   - 若 `T9 (OBSERVING -> SUCCEEDED)` 不区分 `trigger_type` 而无条件清零 `consecutive_failures`，则每次异常后自动回滚成功都会立刻把计数归 `0`，**连续 3 次失败熔断器将永远无法触发**；
   - 未明确 `BUILDING` / `PRECHECKING`（未动线上流量）与冷却期内再次异常是否计入 `consecutive_failures`；
   - 未明确当服务已处于 `circuit_state = OPEN` 且线上版本仍处于受损状态时，运维人员能否先执行人工 `deploypulse rollback` 紧急止血，而不必先 `unlock` 放开 Git Webhook 自动发版闸门。

---

## 二、最终裁决（确定性不变量，采用推荐方案 A）

### 2.1 全路径失败计数规则（`circuit_breaker_threshold` 默认 `3`，参见 [ADR-0007](0007-timing-inequalities-probe-and-zero-502-thresholds.md)）

| 状态迁移边 | 常规发布单（`cli` / `webhook`） | 自动回滚单（`auto_rollback`） | 人工回滚单（`manual_rollback`） |
| :--- | :--- | :--- | :--- |
| **`T2` (`PENDING -> FAILED`)** | **不计入**（入库前参数错/`OPEN`/锁冲突已按 [ADR-0006](0006-four-table-minimal-columns-and-409-lock-rejection.md) 同步拒单；仅重启中断等落 `T2`） | **直接置 `OPEN`**（禁递归，参见 [ADR-0008](0008-rollback-7-state-flow-and-no-recursive-rollback.md)） | **不计入**，严禁递归自动回滚 |
| **`T4` (`BUILDING -> FAILED`)** | **不计入**（尚未启动容器或触碰线上流量，防单次代码/构建失误直接锁死服务） | **直接置 `OPEN`**（含稳定镜像丢失或 SHA-256 不匹配） | **不计入**，严禁递归自动回滚 |
| **`T6` (`PRECHECKING -> FAILED`)** | **不计入**（预检拦截从未切流，旧槽位流量零中断、无回滚雪崩风险） | **直接置 `OPEN`** | **不计入**，严禁递归自动回滚 |
| **`T8` (`SWITCHING -> FAILED`)** | **计入 `+1`**（含 Nginx 校验/重载失败、重启中断回退及 `S6` 排空超时；累计 `>= 阈值` 立即置 `OPEN`） | **直接置 `OPEN`** | **计入 `+1`**（达阈值或无可回退稳定版置 `OPEN`），严禁递归自动回滚 |
| **`T10` (`OBSERVING -> FAILED`)** | **每异常单按 `dedup_key` 去重后严格计入 `+1`**（**冷却期内同样照常 `+1`**，累计 `>= 阈值` 立即置 `OPEN`；无可用稳定制品无论当前计数直接置 `OPEN`） | **直接置 `OPEN`**（严禁递归二次自动回滚） | **计入 `+1`**（达阈值置 `OPEN`），严禁递归自动回滚 |

### 2.2 `T9 (OBSERVING -> SUCCEEDED)` 按 `trigger_type` 严格分支与清零规则

| 触发类型 / 操作 | `services.stable_*` 与 `stable_deploy_id` | `services.consecutive_failures` | `services.circuit_state` |
| :--- | :--- | :--- | :--- |
| **`T9`：`cli` / `webhook` 成功** | 推进 `stable_version` / `stable_image_tag` / `stable_image_sha256` / `stable_deploy_id` 为本单 | **清零为 `0`** | 保持 `CLOSED` |
| **`T9`：`auto_rollback` 成功** | **保持不变**（仍指向原稳定基线） | **严禁清零**（保留当前累计失败次数，守护连续失败熔断） | 保持原态（若未达阈值仍 `CLOSED`） |
| **`T9`：`manual_rollback` 成功** | 更新 `stable_*` 为本次回切的目标历史稳定制品、`stable_deploy_id` 为本回滚单 ID（保留 `rollback_of` 线性链） | **不清零**（仅常规新版本发布成功或人工 `unlock` 清零） | **保持原态**（若此前为 `OPEN`，回滚止血成功后**仍维持 `OPEN`** 直至人工显式 `unlock`） |
| **`deploypulse unlock <service>`** | 保持不变 | **清零为 `0`** | 由 `OPEN` 恢复为 `CLOSED` 并清空 `circuit_opened_at`（对已 `CLOSED` 服务幂等返回无副作用确认） |

### 2.3 冷却窗口与 `circuit_state == OPEN` 操作权限边界

- **冷却窗口不变量**（`cooldown_duration` 默认 `300s`，演练可配置 `30s`～`60s`，参见 [ADR-0007](0007-timing-inequalities-probe-and-zero-502-thresholds.md)）：
  - 当 `now - services.last_rollback_at < cooldown_duration` 时，观察窗再次触发异常**只抑制自动回滚（不新建 `auto_rollback` 单），绝不抑制留证报告落盘，也绝不抑制 `consecutive_failures + 1`**；
  - 若冷却期内本次 `+1` 使 `consecutive_failures >= circuit_breaker_threshold`，**必须立即将 `circuit_state` 置为 `OPEN`**（写 `circuit_opened_at = now`），防止故障持续失控。
- **`OPEN` 态操作权限白名单/黑名单**：
  - **100% 拒绝**：常规发版（`cli deploy`、`POST /webhook/git`）在入库前同步返回 HTTP `423 Locked`（不落 `deployments` 垃圾单）；`auto_rollback` 完全禁止触发；
  - **应急放行**：**允许运维人员显式执行 `deploypulse rollback <service>`（`trigger_type = manual_rollback`）进行人工紧急止血**；该操作完整遵守 7 态、SHA-256 二次校验与服务互斥锁，且**成功完成后仍保持 `circuit_state = OPEN`**，彻底隔离未排查根因前的自动化 Webhook 发版；
  - **唯一解锁红线**：**严禁任何自动定时器半开（Half-Open）或超时自动解除 `OPEN` 后门**；解除 `OPEN` 锁定的唯一合法路径为人工显式执行 `deploypulse unlock <service>`。

---

## 三、备选方案与三维权衡表

| 决策维度 | 备选方案 | 改动影响半径 | 潜在失效模式 | 回滚成本 |
| :--- | :--- | :--- | :--- | :--- |
| **预检/构建失败是否计数** | **备选 B**：将 `T4 (BUILDING)` 与 `T6 (PRECHECKING)` 失败同样计入 `+1` | 仅涉及 `internal/deploy` `T4`/`T6` 事务更新 | CI 连续推送 3 次依赖拉取抖动或配置笔误即把健康运行中的服务打入 `OPEN` 锁死，增加无谓的人工 `unlock` 噪音 | **低**：纯规则判断调整，不改表结构 |
| **`manual_rollback` 成功是否清零计数** | **备选 B**：`manual_rollback` 走完 `T9` 后自动清零 `consecutive_failures = 0` | 仅涉及 `T9` 分支判断 | 若在 `OPEN` 态下刚做完应急止血即顺带清零历史失败记录，易造成排障复盘丢失连续故障上下文 | **低**：单处 `T9` 逻辑分支 |
| **`OPEN` 态是否禁 `manual_rollback`** | **备选 B**：`OPEN` 态严格拒绝一切写操作（含 `manual_rollback`），必须先 `unlock` 再回滚 | 仅涉及 `internal/api` 入口校验与 `T1` 前置条件 | 故障现场运维为回滚被迫提前 `unlock`，在 `unlock` 与执行 `rollback` 的时间窗口内，外部 Git Webhook 可能抢先推送新版本冲断应急止血 | **低**：仅 API 前置守卫与 `T1` 条件 |

---

## 四、可证伪验收锚点（直通阶段 3 / 阶段 6 验收测试）

| 锚点 | 目标阶段 | 可机测断言与禁止放水红线 |
| :--- | :--- | :--- |
| **`S2` 补充断言（预检失败不累加）** | `DP-P3` / `DP-P6` | 连续 3 次触发 `FAULT_MODE=probe_fail` 在 `PRECHECKING` 拦截失败：`services.consecutive_failures` 保持 `0`、`circuit_state` 保持 `CLOSED` |
| **`S7c`（多源并发去重只计 `+1`）** | `DP-P5` / `DP-P6` | `< 500ms` 内对同一 `D2` 并发投递重复 Alertmanager 告警 + Docker `oom`/`die`：`COUNT(rollback_of = 'D2') == 1` 且 `consecutive_failures` 仅 `+1`（严禁 `+2`/`+3` 误触熔断） |
| **`S9a`（冷却期抑制 + 照常留证与计数）** | `DP-P5` / `DP-P6` | 冷却期内再次触发告警/OOM：`incident_reports` 新增留证记录、**不新建** `auto_rollback` 单、`consecutive_failures` 照常 `+1`；当计数由 `2 -> 3` 时即使仍在冷却期也立即置 `circuit_state == OPEN` |
| **`S9b`（连续 3 次失败熔断 `OPEN` 与权限边界）** | `DP-P5` / `DP-P6` | 经 3 次观察窗异常后（含前 2 次自动回滚成功未清零）：`consecutive_failures == 3`、`circuit_state == OPEN`、`circuit_opened_at` 非空；此后 `cli deploy` 与 Git Webhook 100% 返回 HTTP `423` 且 `deployments` 无新增垃圾单；人工 `manual_rollback` 可执行止血，成功后 `circuit_state` **仍为 `OPEN`** 且 `consecutive_failures` 仍未清零 |
| **`S9e`（`unlock` 唯一解锁恢复）** | `DP-P5` / `DP-P6` | `OPEN` 状态静置超时绝不自动解锁；执行 `deploypulse unlock <svc>` 后 `circuit_state == CLOSED`、`consecutive_failures == 0`、`circuit_opened_at == NULL`；随后正常新发版成功通过观察窗 |

---

## 五、未实测假设显式声明

- 截至 `2026-11-20`，熔断状态机、冷却期计时器、多源事件去重与 `unlock` API 尚未编码实现；
- 本 ADR 定义的全部计数器行为、`OPEN` 权限边界与 `S9a`～`S9e` 断言均为**待实测契约红线**，将在 `DP-P5` 与 `DP-P6` 单元/竞态及 E2E 演练（`scripts/e2e_drill.sh` 场景 5）中机械验证。
