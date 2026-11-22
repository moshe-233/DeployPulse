# ADR-009：`consecutive_failures` 全路径计数规则与熔断 `OPEN` 态操作边界

- **状态**：`Accepted`
- **替代指向**：R04 的自动回滚失败计数由 [ADR-022](0022-auto-rollback-failure-counting.md) supersede；其余常规/人工计数规则继续有效。
- **日期**：`2026-11-20`
- **对应议题**：`Q09`
- **作用范围**：`internal/rollback`（事件去重、冷却与熔断）、`internal/deploy`（`T1`/`T4`/`T6`/`T8`/`T9`/`T10`）、`internal/api`
- **关联决策**：[ADR-006](0006-four-table-minimal-columns-and-409-lock-rejection.md)、[ADR-007](0007-timing-inequalities-probe-and-zero-502-thresholds.md)、[ADR-008](0008-rollback-7-state-flow-and-no-recursive-rollback.md)、[ADR-011](0011-drain-timeout-keep-old-container-and-active-slot.md)
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。

## 一、背景与依据

1. **防雪崩熔断机制要求**：自动回滚必须配备冷却窗口与连续失败熔断锁定（默认阈值 `3` 次，触发后置 `circuit_state = OPEN`），且仅支持通过人工执行 `unlock` 恢复。为此必须精确定义各条状态迁移边对 `consecutive_failures` 的增减、清零规则及 `OPEN` 态下的操作权限。
2. **需消除的三项逻辑漏洞**：
   - 若 `T9 (OBSERVING -> SUCCEEDED)` 不区分 `trigger_type` 而一律清零 `consecutive_failures`，则每次发布异常后只要自动回滚成功就会立刻把失败计数归 `0`，导致**连续 3 次失败熔断永远无法触发**。
   - 需明确 `BUILDING` / `PRECHECKING` 阶段失败（尚未触碰线上流量）以及冷却期内再次发生观察窗异常时，是否计入 `consecutive_failures`。
   - 当服务已进入 `circuit_state = OPEN` 但线上版本仍处于异常状态时，需允许运维人员先执行 `deploypulse rollback` 人工回滚止血，而不必被迫先 `unlock` 打开 Git Webhook 自动发版闸门。

## 二、决策内容

### 2.1 各失败边对 `consecutive_failures` 的计数规则（默认熔断阈值 `3`）

| 失败迁移边 | 常规发布单（`cli` / `webhook`） | 自动回滚单（`auto_rollback`） | 人工回滚单（`manual_rollback`） |
| :--- | :--- | :--- | :--- |
| **`T2` (`PENDING -> FAILED`)** | **不计入**（入库前参数错误/`OPEN`/锁冲突已按 [ADR-006](0006-four-table-minimal-columns-and-409-lock-rejection.md) 同步拒单；仅重启中断等进入 `T2`） | **直接置 `OPEN`**（严禁递归，见 [ADR-008](0008-rollback-7-state-flow-and-no-recursive-rollback.md)） | **不计入**，严禁触发自动回滚 |
| **`T4` (`BUILDING -> FAILED`)** | **不计入**（尚未启动容器或影响线上流量，避免因编译/构建失误直接锁死服务） | **直接置 `OPEN`**（含历史稳定镜像丢失或 SHA-256 不匹配） | **不计入**，严禁触发自动回滚 |
| **`T6` (`PRECHECKING -> FAILED`)** | **不计入**（预检拦截时尚未切流，旧槽流量零中断，无回滚雪崩风险） | **直接置 `OPEN`** | **不计入**，严禁触发自动回滚 |
| **`T8` (`SWITCHING -> FAILED`)** | **计入 `+1`**（含 Nginx 校验/重载失败、重启中断回退及 `S6` 排空超时；累计 `>= 阈值` 时立即置 `OPEN`） | **直接置 `OPEN`** | **计入 `+1`**（达阈值或无可用稳定版时置 `OPEN`），严禁触发自动回滚 |
| **`T10` (`OBSERVING -> FAILED`)** | **按 `dedup_key` 去重后每异常单计入 `+1`**（**冷却期内同样照常 `+1`**，累计 `>= 阈值` 时立即置 `OPEN`；若无可用稳定基线则无论当前计数直接置 `OPEN`） | **直接置 `OPEN`**（严禁递归二次自动回滚） | **计入 `+1`**（达阈值置 `OPEN`），严禁触发自动回滚 |

### 2.2 `T9 (OBSERVING -> SUCCEEDED)` 与 `unlock` 的基线推进及清零规则

| 完成事件 / 操作 | `services.stable_*` 与 `stable_deploy_id` | `services.consecutive_failures` | `services.circuit_state` |
| :--- | :--- | :--- | :--- |
| **`T9`：`cli` / `webhook` 常规发版成功** | 更新 `stable_version` / `stable_image_tag` / `stable_image_sha256` / `stable_deploy_id` 为本单 | **清零为 `0`** | 保持 `CLOSED` |
| **`T9`：`auto_rollback` 自动回滚成功** | **保持不变**（仍指向原稳定基线） | **严禁清零**（保留已累计的失败次数，确保连续失败可正常触发熔断） | 保持原状态（未达阈值则为 `CLOSED`） |
| **`T9`：`manual_rollback` 人工回滚成功** | 更新 `stable_*` 为本次回切的目标历史稳定制品，更新 `stable_deploy_id` 为本回滚单 ID | **不清零**（仅常规新发版成功或人工 `unlock` 时清零） | **保持原状态**（若此前为 `OPEN`，人工回滚成功后**仍维持 `OPEN`**，直至人工执行 `unlock`） |
| **`deploypulse unlock <service>`** | 保持不变 | **清零为 `0`** | 由 `OPEN` 恢复为 `CLOSED` 并清空 `circuit_opened_at`（若已是 `CLOSED` 则幂等返回成功） |

### 2.3 冷却窗口与 `circuit_state == OPEN` 权限边界

- **冷却窗口规则**（`cooldown_duration` 默认 `300s`，演练可配 `30s~60s`）：
  - 当 `now - services.last_rollback_at < cooldown_duration` 时，若观察窗内再次发生有效故障，**仅抑制自动回滚（不新建 `auto_rollback` 单），但必须照常落盘留证报告并执行 `consecutive_failures + 1`**。
  - 若冷却期内本次 `+1` 使 `consecutive_failures >= circuit_breaker_threshold`，**必须立即将 `circuit_state` 置为 `OPEN`**（并写入 `circuit_opened_at = now`）。
- **`OPEN` 态操作权限**：
  - **拒绝常规发版与自动回滚**：常规发布（`cli deploy`、`POST /webhook/git`）在入库前同步返回 HTTP `423 Locked`（不写 `deployments` 表）；`auto_rollback` 完全禁止触发。
  - **放行人工回滚应急止血**：允许运维人员执行 `deploypulse rollback <service>`（`trigger_type = manual_rollback`）回切至历史稳定版本；该操作同样遵守 7 态流转、SHA-256 二次校验与服务互斥锁，且**执行成功后仍保持 `circuit_state = OPEN`**，防止在排查出根因前被外部 Webhook 新推送覆盖。
  - **唯一解锁路径**：**严禁实现任何定时自动半开（Half-Open）或超时自动解除 `OPEN` 的机制**；解除 `OPEN` 的唯一合法途径是人工显式执行 `deploypulse unlock <service>`。

## 三、方案权衡

| 权衡维度 | 备选方案（均未采用） | 改动影响半径 | 未采用原因（失效模式） | 回退成本 |
| :--- | :--- | :--- | :--- | :--- |
| **构建与预检失败是否计数** | 将 `T4 (BUILDING)` 与 `T6 (PRECHECKING)` 失败也计入 `+1` | `internal/deploy` 的 `T4`/`T6` 状态更新 | 线上旧容器完全健康时，若连续 3 次因镜像编译错误或预检探针未过而失败，会不必要地将服务打入 `OPEN` 锁死 | 低（仅涉及状态更新条件） |
| **`manual_rollback` 成功是否清零计数** | `manual_rollback` 到达 `T9` 后自动清零 `consecutive_failures = 0` | `internal/deploy` 的 `T9` 分支 | 在 `OPEN` 态下刚完成紧急回滚止血就抹掉连续失败计数，会丢失故障上下文 | 低（仅 `T9` 单处分支） |
| **`OPEN` 态是否禁止 `manual_rollback`** | `OPEN` 态拒绝包括 `manual_rollback` 在内的一切写操作，强制先 `unlock` 再 `rollback` | `internal/api` 入口校验与 `T1` 前置条件 | 故障现场运维被迫先执行 `unlock`，在 `unlock` 与 `rollback` 之间的时间窗内，外部 Git Webhook 可能抢先推入新版本打断止血 | 低（仅入口守卫条件） |

## 四、验收标准

| 验收项 | 验收断言与红线 |
| :--- | :--- |
| **`S2`（预检失败不累加计数）** | 连续 3 次发布 `FAULT_MODE=probe_fail` 在 `PRECHECKING` 阶段失败：`services.consecutive_failures` 保持 `0`、`circuit_state` 保持 `CLOSED` |
| **`S7c`（多源并发故障去重仅计 `+1`）** | `< 500ms` 内对同一发布单 `D2` 并发投递重复 Alertmanager 告警与 Docker `oom`/`die` 事件：`COUNT(rollback_of = 'D2') == 1` 且 `consecutive_failures` 严格仅 `+1` |
| **`S9a`（冷却期抑制自动回滚但照常留证计数）** | 冷却期内再次触发观察窗异常：`incident_reports` 新增留证记录、**不新建** `auto_rollback` 单、`consecutive_failures` 照常 `+1`；当计数由 `2 -> 3` 达阈值时立即置 `circuit_state == OPEN` |
| **`S9b`（连续 3 次失败熔断 `OPEN` 与权限隔离）** | 累计 3 次观察窗异常后（含前 2 次自动回滚成功未清零）：`consecutive_failures == 3`、`circuit_state == OPEN`、`circuit_opened_at` 非空；此后 `cli deploy` 与 Git Webhook 100% 返回 HTTP `423` 且 `deployments` 零新增；执行 `manual_rollback` 可成功止血，完成后 `circuit_state` **仍为 `OPEN`** 且计数不清零 |
| **`S9e`（`unlock` 唯一解锁恢复）** | `OPEN` 状态静置不自动解除；执行 `deploypulse unlock <svc>` 后 `circuit_state == CLOSED`、`consecutive_failures == 0`、`circuit_opened_at == NULL`，随后常规发版可正常执行 |

## 五、未实测边界

- 截至 `2026-11-20`，熔断状态机、冷却窗口判定、多源事件去重与 `unlock` 接口尚未编码实现；上述计数规则与 `S9a`～`S9e` 场景将在阶段三实现与阶段四/五集成演练中验证。
