# ADR-0008：回滚单 7 态无捷径流转与 `auto_rollback` 全路径失败直达 `OPEN`

| 元信息项 | 内容 |
| :--- | :--- |
| **状态** | `Accepted` |
| **日期** | `2026-11-20` |
| **对应议题** | `Q08`（归并 `D-S4` + `S9f`，主人已拍板采用推荐方案 A） |
| **作用范围** | `internal/deploy`（`DP-1.2`、`DP-3.3`、`DP-3.6`）、`internal/rollback`（`DP-5.6`）、`internal/store` |
| **关联 ADR** | [ADR-0006](0006-four-table-minimal-columns-and-409-lock-rejection.md)、[ADR-0009](0009-circuit-breaker-failure-counting-and-open-boundary.md)、[ADR-0010](0010-atomic-service-lock-handover-on-auto-rollback.md)、[ADR-0012](0012-switching-crash-recovery-traffic-first-reconciliation.md) |
| **不可变声明** | **Append-Only 受保护契约**：本 ADR 一经 `Accepted` 禁止原地修改或静默覆写；若后续调整裁决，必须新增编号 ADR 并通过 `Supersedes` 声明演进。 |

---

## 一、背景与事实依据

1. **7 态与 4 表架构红线**：`AGENTS.md` 与 `docs/development-guide.md`（第 2.2 节）强制锁定 7 态状态机（`PENDING` / `BUILDING` / `PRECHECKING` / `SWITCHING` / `OBSERVING` / `SUCCEEDED` / `FAILED`）与 4 张 SQLite 核心表，并要求回滚动作新建独立发布单、通过 `rollback_of` 关联原异常单，保持历史链路线性可追溯。
2. **首轮调研与阶段一暴露的契约缺口**：
   - 既有 7 态状态图不存在跳过 `BUILDING`（如 `PENDING -> PRECHECKING`）的捷径边，亦未明确回滚单在 `BUILDING` 阶段的语义、以及回滚切流后是否必须经过 `OBSERVING` 校验恢复；
   - 未明确当 `trigger_type = auto_rollback` 的回滚单自身在任意阶段失败时，如何彻底阻断“自动回滚失败 → 再次触发自动回滚”的递归雪崩；
   - `docs/development-guide.md`（第 4 节）指出：人工回滚刚成功的稳定版时，必须从历史检索上一条合格稳定制品，禁止把“当前运行中的 `stable_*`”误当回滚目标，且回滚拉起前必须按不可变 `image_sha256` 二次比对。

---

## 二、最终裁决（确定性不变量，采用推荐方案 A）

### 2.1 7×7 状态机精确边界与双层 CAS 守卫

- **严格冻结 7 态（零第 8 态）**：所有发布单与回滚单共享 `PENDING`、`BUILDING`、`PRECHECKING`、`SWITCHING`、`OBSERVING`、`SUCCEEDED`、`FAILED`；细粒度故障子步骤（如预检超时、SHA-256 不匹配、排空超时、重启中断）全部写入 `deployments.error_reason` 与留证报告，**禁止新增任何顶层状态**（如 `DRAINING` / `ROLLING_BACK` / `CANCELLED`）。
- **49 组合 = 10 合法迁移（`T1`～`T10`）+ 39 非法迁移**：
  - 合法前向主链：`T1 (PENDING -> BUILDING)`、`T3 (BUILDING -> PRECHECKING)`、`T5 (PRECHECKING -> SWITCHING)`、`T7 (SWITCHING -> OBSERVING)`、`T9 (OBSERVING -> SUCCEEDED)`；
  - 合法异常终结：`T2 (PENDING -> FAILED)`、`T4 (BUILDING -> FAILED)`、`T6 (PRECHECKING -> FAILED)`、`T8 (SWITCHING -> FAILED)`、`T10 (OBSERVING -> FAILED)`；
  - 39 对非法迁移（7 自环 + 12 终态逃逸 + 10 向前跨阶跳跃 + 10 向后倒退）**100% 拒绝**。*(注：重启收敛遇健康且未到期 `OBSERVING` 单时原地续观，不发状态变更写操作，不构成自环。)*
- **双层机械拒迁守卫**：
  1. **领域层白名单校验**：状态迁移引擎仅接受 `T1`～`T10`，其余 39 对立即返回显式 `ErrInvalidTransition`（含 `deploy_id`、`from`、`to`），零副作用；
  2. **存储层 CAS 原子守卫**：所有状态更新必须带前置状态条件 `WHERE id = ? AND status = ?` 且强校验 `RowsAffected == 1`；若返回 `0` 表明已被并发或重启收敛抢先置态，调用方必须立即中止后续容器/Nginx 操作，严禁静默覆写。

### 2.2 回滚单 7 态无捷径复用与目标制品选型规则

- **零捷径复用**：无论 `trigger_type = auto_rollback` 还是 `manual_rollback`，均新建独立发布单（`rollback_of` 指向原异常单或被撤回单 ID），初始状态严格为 `PENDING`，并完整沿 `T1 -> T3 -> T5 -> T7 -> T9` 执行，**禁止跳态直写 `BUILDING` 或跳过 `OBSERVING` 直接标 `SUCCEEDED`**。
- **回滚单 `BUILDING` 阶段语义**：不重新编译源码，而是执行「定位目标历史稳定制品 + 调用真实 Docker Engine SDK `ImageInspect` 执行不可变摘要二次比对（`actual_sha256 == expected_sha256`）」，并按不可变镜像摘要拉起目标槽位，**严禁凭可漂移 tag 直接拉起容器**。
- **回滚目标选型不变量**：
  - **`auto_rollback`**：目标制品取当前 `services.stable_*`（`stable_version` / `stable_image_tag` / `stable_image_sha256`）；若 `stable_*` 为空（首版尚无稳定基线）或本地稳定镜像丢失/摘要不匹配，则禁止重试并直达熔断 `OPEN`；
  - **`manual_rollback`**：原 `SUCCEEDED` 稳定单终态保持不变；未显式指定历史目标单时，从 `deployments` 历史筛选**上一条终态为 `SUCCEEDED` 且 `image_sha256` 不同于当前运行稳定制品的合格记录**（严禁把自己回滚给自己）；若历史上不存在更早的合格 `SUCCEEDED` 版本，则明确拒绝报错。

### 2.3 `auto_rollback` 全路径失败直达 `OPEN` 铁律（防递归雪崩）

- 只要发布单满足 `trigger_type == auto_rollback`，无论其在**任意合法失败边（`T2`、`T4`、`T6`、`T8`、`T10`）**进入 `FAILED`——包括：
  - `T2`：`T10` 原子移交锁后处于 `PENDING` 时遭遇控制面 `kill -9` 重启中断（参见 [ADR-0010](0010-atomic-service-lock-handover-on-auto-rollback.md) / [ADR-0012](0012-switching-crash-recovery-traffic-first-reconciliation.md)）；
  - `T4`：目标稳定制品缺失或 `ImageInspect` SHA-256 校验不匹配；
  - `T6`：回滚新槽位启动失败、健康探针超时或启动期瞬时 OOM；
  - `T8`：回滚 Nginx 校验/重载失败或排空超时；
  - `T10`：回滚切流后在 `OBSERVING` 观察窗内再次触发告警、`docker_oom` 或 `docker_die`；
- 系统必须**100% 禁止递归发起二次自动回滚**（`COUNT(rollback_of = 当前自动回滚单 ID) == 0`），在同一短事务内直接将 `services.circuit_state` 置为 **`OPEN`**、写入 `circuit_opened_at = now` 并安全释放 `service_locks`。
- `manual_rollback` 在任意阶段失败同样**严禁递归触发 `auto_rollback`**（其计数与熔断联动见 [ADR-0009](0009-circuit-breaker-failure-counting-and-open-boundary.md)）。

---

## 三、备选方案与三维权衡表

| 方案 | 改动影响半径 | 潜在失效模式 | 回滚成本 |
| :--- | :--- | :--- | :--- |
| **选定方案 A**：回滚单严格复用 7 态 10 边（`BUILDING` 为本地定位与 SHA-256 二次校验，切流后经 `OBSERVING` 验收）+ `auto_rollback` 全路径失败禁递归直达 `OPEN` | 仅需在 `internal/deploy` 编排器按 `trigger_type` 区分 `BUILDING` 内部动作，不改 7 态图、不改 4 表核心边界，状态机与重启收敛逻辑 100% 复用 | 回滚完成总耗时包含一个 `OBSERVING` 观察窗（按 [ADR-0007](0007-timing-inequalities-probe-and-zero-502-thresholds.md) 默认 60s）才最终释放服务锁，但线上流量在 `SWITCHING` 完成瞬间已恢复稳定版，延迟仅体现在锁释放而非业务止血 | **低**：若未来确需为回滚配置更短独立观察窗，仅需在配置层增加 `rollback_observe_duration` 而不破坏 7 态机拓扑 |
| **备选方案 B**：为回滚新增 `PENDING -> PRECHECKING` 跳态捷径，且 `SWITCHING` 完成后直接标 `SUCCEEDED` 跳过 `OBSERVING` | 打破 7 态既有 10 条合法迁移白名单，须同步改状态图、CAS 守卫与重启收敛分叉；跳过 `OBSERVING` 使回滚后的稳定版失去恢复验证 | 若历史稳定镜像在当前宿主机配置/外部依赖变化下启动后即 OOM 或 5xx，系统已错误标为 `SUCCEEDED` 且未置 `OPEN`，故障静默失控 | **高**：一旦允许非对称捷径边，后续测试矩阵与重启收敛分支呈组合膨胀，难以收回 |

---

## 四、可证伪验收锚点（直通阶段 3 / 阶段 6 验收测试）

| 锚点 | 目标阶段 | 可机测断言与禁止放水红线 |
| :--- | :--- | :--- |
| **7×7 迁移与 CAS 守卫单测** | `DP-P3` / `DP-P6` | 穷举全部 49 对 `(from, to)`：仅 `T1`～`T10` 通过，其余 39 对 100% 返回 `ErrInvalidTransition`；模拟并发抢先更新状态后 CAS `RowsAffected == 0` 必报错中止，严禁覆盖终态 |
| **`S9c`（无可用稳定制品直达 `OPEN`）** | `DP-P5` / `DP-P6` | 首版发布（`stable_*` 为空）或稳定镜像已被删除后观察窗异常：生成留证、原单 `FAILED`、零无限重试、`services.circuit_state == OPEN` 且 `circuit_opened_at` 非空 |
| **`S9d`（人工回滚刚成功版选历史上一稳定版）** | `DP-P3` / `DP-P6` | 先后 `SUCCEEDED` `v1(H1)` → `v2(H2)` 后执行 `deploypulse rollback <svc>`：跳过 `v2`，检索上一合格稳定版 `v1(H1)` 并二次比对 SHA-256，新建 `manual_rollback` 单走完 7 态回切 `v1`；无更早 `SUCCEEDED` 版时拒绝报错。**红线**：严禁原地重启 `v2` 冒充回滚 |
| **`S9f`（`auto_rollback` 全阶段失败直达 `OPEN`）** | `DP-P5` / `DP-P6` | 分别在 `auto_rollback` 单 `D3` 的 `PENDING`（重启中断）、`BUILDING`（镜像篡改/缺失）、`PRECHECKING`（探针失败）、`SWITCHING`（切流失败）、`OBSERVING`（告警/OOM）注入失败：断言 `COUNT(rollback_of = 'D3') == 0`、`services.circuit_state == OPEN`、`service_locks` 已释放 |
| **`S11b`（SHA-256 篡改拦截）** | `DP-P3` / `DP-P6` | 外部 `docker tag` 篡改稳定 tag 指向 `H_evil != H1` 后触发回滚：`BUILDING` 阶段 `ImageInspect` 100% 拦截拒拉，原单 `T4 -> FAILED(image_sha256_mismatch)`，旧流量 0 变动 |

---

## 五、未实测假设显式声明

- 截至 `2026-11-20`，仓库仅含目录骨架（`.gitkeep`）与文档，尚未编写 `internal/deploy` 状态机、`internal/store` CAS DAO 与 `internal/docker` 真实 `ImageInspect` 封装；
- 本 ADR 锁定的全部 7×7 状态迁移守卫、SHA-256 二次比对与 `S9c`/`S9d`/`S9f`/`S11b` 断言均属于**待实测契约红线**，将在 `DP-P3`、`DP-P5` 与 `DP-P6`（含 `go test -v -race ./...`）中逐项机械验证。
