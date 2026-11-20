# ADR-008：回滚单完整复用 7 态流转与 `auto_rollback` 失败直达 `OPEN`

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q08`
- **作用范围**：`internal/deploy`（状态机、回滚编排）、`internal/rollback`（冷却与熔断）、`internal/store`
- **关联决策**：[ADR-006](0006-four-table-minimal-columns-and-409-lock-rejection.md)、[ADR-009](0009-circuit-breaker-failure-counting-and-open-boundary.md)、[ADR-010](0010-atomic-service-lock-handover-on-auto-rollback.md)、[ADR-012](0012-switching-crash-recovery-traffic-first-reconciliation.md)
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。

## 一、背景与依据

1. **7 态与 4 表架构边界**：系统严格限定 7 个顶层状态（`PENDING`、`BUILDING`、`PRECHECKING`、`SWITCHING`、`OBSERVING`、`SUCCEEDED`、`FAILED`）与 4 张 SQLite 核心表；每次回滚均须新建独立发布单并通过 `rollback_of` 关联原单，保持发布历史线性可追溯。
2. **需明确的设计细节**：
   - 状态机不包含跳过 `BUILDING`（如 `PENDING -> PRECHECKING`）的捷径边，需明确回滚单在 `BUILDING` 阶段的具体动作，以及回滚切流后是否同样需要经过 `OBSERVING` 观察窗检验。
   - 当 `trigger_type = auto_rollback` 的自动回滚单自身在任意阶段失败时，必须彻底阻断“自动回滚失败 → 再次触发自动回滚”的递归风暴。
   - 人工回滚一个刚刚发布成功的版本时，必须从历史记录中选取**上一条**合格的稳定制品，防止把当前正在运行的 `stable_*` 原地回滚给自己，且启动容器前必须按不可变 `image_sha256` 二次核验。

## 二、决策内容

### 2.1 7×7 状态迁移矩阵与双层守卫

- **严格冻结 7 个顶层状态**：所有常规发布单与回滚单共享 `PENDING`、`BUILDING`、`PRECHECKING`、`SWITCHING`、`OBSERVING`、`SUCCEEDED`、`FAILED`；细粒度失败原因（如预检超时、SHA-256 不匹配、排空超时、重启中断）统一写入 `deployments.error_reason` 与留证报告，**严禁新增任何第 8 态**（如 `DRAINING`、`ROLLING_BACK`、`CANCELLED`）。
- **49 对状态组合 = 10 条合法迁移（`T1`～`T10`）+ 39 条非法迁移**：
  - 合法正向主链：`T1 (PENDING -> BUILDING)`、`T3 (BUILDING -> PRECHECKING)`、`T5 (PRECHECKING -> SWITCHING)`、`T7 (SWITCHING -> OBSERVING)`、`T9 (OBSERVING -> SUCCEEDED)`。
  - 合法失败终结：`T2 (PENDING -> FAILED)`、`T4 (BUILDING -> FAILED)`、`T6 (PRECHECKING -> FAILED)`、`T8 (SWITCHING -> FAILED)`、`T10 (OBSERVING -> FAILED)`。
  - 其余 39 对非法迁移（7 个自环 + 12 个终态逃逸 + 10 个向前跳态 + 10 个向后倒退）**100% 拒绝**。（注：启动收敛遇到健康且未到期的 `OBSERVING` 单时原地继续观察，不执行状态更新写操作，不构成自环迁移。）
- **双层状态迁移守卫**：
  1. **领域层白名单校验**：状态机仅允许 `T1`～`T10`，其余 39 对组合直接返回 `ErrInvalidTransition`（包含 `deploy_id`、`from`、`to`），不产生任何外部副作用。
  2. **存储层 CAS 原子守卫**：所有状态更新 SQL 必须携带前置条件 `WHERE id = ? AND status = ?` 并强校验 `RowsAffected == 1`；若返回 `0`（说明已被并发事件或启动收敛抢先置态），调用方必须立即中止后续容器或 Nginx 操作，严禁覆盖已有状态。

### 2.2 回滚单完整复用 7 态与目标制品选型规则

- **无捷径完整流转**：无论 `trigger_type = auto_rollback` 还是 `manual_rollback`，均新建独立发布单（`rollback_of` 指向原异常单或被回退单 ID），初始状态严格为 `PENDING`，完整沿 `T1 -> T3 -> T5 -> T7 -> T9` 流转，**严禁跳过 `BUILDING` 或跳过 `OBSERVING` 直接标为 `SUCCEEDED`**。
- **回滚单在 `BUILDING` 阶段的动作**：不重新编译源码，而是定位目标历史稳定制品，并调用 Docker Engine SDK `ImageInspect` 校验本地镜像摘要（`actual_sha256 == expected_sha256`），随后按不可变摘要启动目标槽位容器，**严禁仅凭可变 Tag 启动容器**。
- **回滚目标制品选型规则**：
  - **`auto_rollback`**：目标制品取当前 `services.stable_*`（`stable_version` / `stable_image_tag` / `stable_image_sha256`）。若 `stable_*` 为空（首次发布尚无稳定基线）或本地稳定镜像已丢失/SHA-256 不匹配，则不发起重试，直接将服务熔断态置为 `OPEN`。
  - **`manual_rollback`**：原 `SUCCEEDED` 发布单的终态保持不变；未显式指定目标单时，从 `deployments` 历史中检索**上一条终态为 `SUCCEEDED` 且 `image_sha256` 与当前运行稳定制品不同的合格记录**（严禁原地回滚给自身）；若历史上不存在更早的合格 `SUCCEEDED` 版本，则明确报错拒绝。

### 2.3 `auto_rollback` 全路径失败直达 `OPEN`（防递归回滚）

- 凡 `trigger_type == auto_rollback` 的回滚单，在**任意合法失败边（`T2`、`T4`、`T6`、`T8`、`T10`）**进入 `FAILED` 时：
  - `T2`：`T10` 原子移交服务锁后尚处 `PENDING` 时遭遇控制面 `kill -9` 重启中断（见 [ADR-010](0010-atomic-service-lock-handover-on-auto-rollback.md) / [ADR-012](0012-switching-crash-recovery-traffic-first-reconciliation.md)）；
  - `T4`：目标稳定镜像缺失或 `ImageInspect` SHA-256 校验不一致；
  - `T6`：回滚新槽容器启动失败、健康探针超时或预检期发生 OOM；
  - `T8`：回滚切流时 Nginx 校验/重载失败或排空超时；
  - `T10`：回滚切流后在 `OBSERVING` 观察窗内再次触发告警、`docker_oom` 或 `docker_die`；
- 系统**严禁递归触发二次自动回滚**（确保 `COUNT(rollback_of = 当前自动回滚单 ID) == 0`），必须在同一数据库短事务内直接将 `services.circuit_state` 置为 **`OPEN`**、记录 `circuit_opened_at = now` 并按 `deploy_id` 释放 `service_locks`。
- `manual_rollback` 在任意阶段失败时，同样**严禁触发 `auto_rollback`**（其失败计数与熔断联动见 [ADR-009](0009-circuit-breaker-failure-counting-and-open-boundary.md)）。

## 三、方案权衡

| 候选方案 | 改动影响半径 | 潜在失效模式 | 回退成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：回滚单严格复用 7 态 10 边（`BUILDING` 执行镜像定位与 SHA-256 二次核验，切流后经 `OBSERVING` 观察）+ `auto_rollback` 失败禁递归直达 `OPEN` | 仅需在 `internal/deploy` 编排器内按 `trigger_type` 区分 `BUILDING` 内部动作，状态机守卫与启动崩溃收敛逻辑 100% 复用 | 回滚单需走完一个 `OBSERVING` 观察窗（默认 60s）才最终释放服务锁，但线上流量在 `SWITCHING` 完成瞬间已切回稳定版，观察窗仅推迟锁释放而不影响业务恢复速度 | 低（若后续需为回滚单独设置观察时长，仅需新增配置项而不改动状态机拓扑） |
| **方案 B（否决）**：为回滚新增 `PENDING -> PRECHECKING` 跳态边，且 `SWITCHING` 后跳过 `OBSERVING` 直接置 `SUCCEEDED` | 打破 7 态 10 边白名单，需同步修改状态守卫与重启收敛分支；跳过 `OBSERVING` 使回滚后的容器失去观察窗检验 | 若历史镜像在当前宿主环境或外部依赖变化下启动即 OOM 或报 5xx，系统已错误标为 `SUCCEEDED` 且未触发 `OPEN` 熔断，故障被静默掩盖 | 高（引入非对称跳态边会使状态机测试矩阵与崩溃恢复分支成倍膨胀） |

## 四、验收标准

| 验收项 | 验收断言与红线 |
| :--- | :--- |
| **7×7 迁移与 CAS 守卫单测** | 穷举全部 49 对 `(from, to)` 组合：仅 `T1`～`T10` 通过，其余 39 对 100% 返回 `ErrInvalidTransition`；模拟并发抢先更新状态后 CAS `RowsAffected == 0` 必报错中止，严禁覆盖已有终态 |
| **`S9c`（无可用稳定基线直达 `OPEN`）** | 首次发布（`stable_*` 为空）或本地稳定镜像被删除后在观察窗发生异常：落盘留证、原单置 `FAILED`、零重试，直接置 `services.circuit_state == OPEN` 且 `circuit_opened_at` 非空 |
| **`S9d`（人工回滚至历史上一稳定版）** | `v1(H1)` → `v2(H2)` 先后 `SUCCEEDED` 后执行 `deploypulse rollback <svc>`：跳过当前运行的 `v2`，选中上一合格稳定版 `v1(H1)` 并二次校验 SHA-256，新建 `manual_rollback` 单走完 7 态回切至 `v1`；无更早合格版本时报错拒绝（严禁原地重启 `v2` 冒充回滚） |
| **`S9f`（`auto_rollback` 全阶段失败直达 `OPEN`）** | 在 `auto_rollback` 单 `D3` 的 `PENDING`（重启中断）、`BUILDING`（镜像篡改/缺失）、`PRECHECKING`（探针失败）、`SWITCHING`（切流失败）、`OBSERVING`（告警/OOM）分别注入故障：断言 `COUNT(rollback_of = 'D3') == 0`、`services.circuit_state == OPEN`、`service_locks` 已释放 |
| **`S11b`（镜像 SHA-256 篡改拦截）** | 外部用 `docker tag` 将稳定 Tag 篡改指向 `H_evil != H1` 后触发回滚：在 `BUILDING` 阶段被 `ImageInspect` 拦截，走 `T4 -> FAILED(image_sha256_mismatch)`，旧槽线上流量零变动 |

## 五、未实测边界

- 截至 `2026-11-20`，`internal/deploy` 状态机、`internal/store` CAS 更新与 `internal/docker` `ImageInspect` 校验尚未编码实现；上述 49 对状态迁移守卫与 `S9c`/`S9d`/`S9f`/`S11b` 场景将在阶段三实现与阶段四集成验收（`go test -v -race ./...`）中逐项验证。
