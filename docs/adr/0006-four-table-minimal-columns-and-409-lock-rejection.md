# ADR-006：SQLite 四表 6 项最小补列、`docker_die` 枚举与入库前 `409` 同步拒单

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q06`
- **作用范围**：`internal/store/`、`internal/api/`、`internal/deploy/`（`T2` 边界）、`docs/spec/stage2-architecture-and-contracts.md`
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。

## 一、背景与依据

1. DeployPulse 严格限定仅使用 4 张核心 SQLite 业务表（`services`、`deployments`、`service_locks`、`incident_reports`），严禁新增第 5 张核心业务表（`NG-A5`）。
2. 在梳理异常边界与崩溃恢复场景时，发现早期四表字段草图存在 **6 项数据语义缺口**：
   - `deployments` 缺少独立的观察窗起止时间戳，若复用 `updated_at` 极易被其他写入覆盖，无法可靠支撑 Alertmanager `startsAt < switched_at` 滞后过滤（`S7b`）及 `OBSERVING` 崩溃重启后的剩余观察时长计算（`S10d`）。
   - `deployments` 缺少目标容器 ID（`container_id`），难以与 Nginx 配置文件头元数据及 Docker 容器 Labels 组成三方交叉核验闭环（`S10`）。
   - `services` 缺少指向当前稳定发布单的 `stable_deploy_id`，当多次发布使用相同镜像 Tag 或执行人工回滚时容易产生追溯歧义。
   - `incident_reports` 缺少持久化去重键（`dedup_key`），控制面在 `OBSERVING` 期间重启会丢失内存去重状态；未明确 `report_path` 与同源 `.json`/`.md` 双文件的路径映射关系；且 `trigger_source` 仅包含 `alertmanager` 与 `docker_oom`，遗漏了非 OOM 容器意外退出（如外部 `SIGKILL` 导致退出码 `137` 但 `OOMKilled=false`，或进程 panic 非零退出）。
   - `service_locks` 仅记录 `holder_pid` 与 `expires_at`，在 Linux PID 回绕复用场景下无法可靠区分当前活跃守护进程与已崩溃的旧进程（`S10e`）。
3. 此外，若将非法请求参数或同服务并发撞锁先写入 `deployments` 表再经 `T2 (PENDING -> FAILED)` 标为失败，会导致高频重试或无效请求向发布历史表注入大量垃圾记录，并增加锁释放时误删他人有效锁的风险。

## 二、决策内容

### 2.1 严守 4 张核心表，补齐 6 项最小必需列并扩展枚举

在不增加第 5 张核心业务表的前提下，冻结 4 张表的字段扩充边界（正式 SQL DDL 迁移文件在阶段二契约落盘时生成）：

| 表名 | 原有核心字段 | 新增字段与枚举扩展 | 用途与不变量语义 |
| :--- | :--- | :--- | :--- |
| **`services`** | `name`、`active_slot`、`stable_version`、`stable_image_tag`、`stable_image_sha256`、`last_rollback_at`、`consecutive_failures`、`circuit_state`、`circuit_opened_at`、`updated_at` | 新增 **`stable_deploy_id`**（可空） | 精确关联当前稳定版本对应的 `deployments.id`，消除同 Tag 重复发版与人工回滚选型时的歧义 |
| **`deployments`** | `id`、`service_name`、`trigger_type`、`version`、`image_tag`、`image_sha256`、`target_slot`、`status`、`error_reason`、`rollback_of`、`created_at`、`updated_at`、`finished_at` | 新增 **`switched_at`**（可空）、**`observation_deadline`**（可空）、**`container_id`**（可空） | ① `switched_at` 与 `observation_deadline` 锁定观察窗起止时间（支撑 `S7b` 滞后告警过滤与 `S10d` 重启续观）；② `container_id` 与容器 Labels、Nginx 配置头共同构成 `S10` 三方交叉核验闭环 |
| **`service_locks`** | `service_name`、`deploy_id`、`holder_pid`、`acquired_at`、`expires_at` | 新增 **`holder_instance_id`** | 记录 `deploypulsed` 每次启动生成的唯一随机实例 ID（配合宿主机单实例文件锁），防止 Linux PID 复用导致锁归属误判（`S10e`） |
| **`incident_reports`** | `id`、`service_name`、`deploy_id`、`trigger_source`、`summary`、`report_path`、`created_at` | ① 新增 **`dedup_key`**（带唯一约束/索引）；② 明确 **`report_path`** 存储无后缀基准路径（固定映射 `<report_path>.json` 与 `<report_path>.md`）；③ `trigger_source` 枚举扩展为 **`alertmanager` / `docker_oom` / `docker_die`** | ① 跨进程重启持久化多源故障事件去重（`S7c`）；② 确定性定位同源双格式报告；③ 将非 OOM 意外退出（含外部 `SIGKILL` 退出码 `137` 但 `OOMKilled=false`）准确归类为 `docker_die`，避免误报 OOM（`S5b`） |

### 2.2 入库前同步拒单与 `T2 (PENDING -> FAILED)` 边界划分

1. **入库前同步拒单（不写入 `deployments` 表、不累加 `consecutive_failures`、不修改 `service_locks`）**：
   - 请求参数非法（JSON 格式错误、必填项缺失、非法字符或路径注入尝试）→ 同步返回 HTTP `400 Bad Request`。
   - 服务名不在 `config.yaml` 白名单内 → 同步返回 HTTP `404 Not Found`（或 `400`）。
   - 静态 Token 鉴权或 Git Webhook 验签失败 → 同步返回 HTTP `401` / `403`；非目标分支 Push → 返回 HTTP `200` / `202 ignored`。
   - 服务处于 `circuit_state == OPEN` 时的常规发版（`cli deploy` / `webhook`）→ 同步返回 HTTP `423 Locked`（`OPEN` 态下人工回滚放行规则见 [ADR-009](0009-circuit-breaker-failure-counting-and-open-boundary.md)）。
   - **同服务并发锁冲突 → 在入库前同步返回 HTTP `409 Conflict`，不创建垃圾发布单**（仅输出结构化审计日志并递增 Prometheus 拒单计数器）。
2. **`T2 (PENDING -> FAILED)` 的精确触发范围**：
   - `T2` 仅用于**发布单已合法落盘为 `PENDING` 后、进入 `T1 (PENDING -> BUILDING)` 前的中断或前置失败**。
   - 典型场景包括：入库后控制面遭遇 `kill -9` 崩溃重启（`S10a`，`error_reason = interrupted_by_restart`；若该 `PENDING` 单为 `T10` 刚移交锁的 `auto_rollback` 单，则同时直达 `OPEN`，见 [ADR-008](0008-rollback-7-state-flow-and-no-recursive-rollback.md) 与 [ADR-010](0010-atomic-service-lock-handover-on-auto-rollback.md)），或异步调度启动前的配置失效。
   - 任何路径释放服务锁时，必须强制执行条件匹配 `WHERE service_name = ? AND deploy_id = ?`，严禁误删其他发布单持有的锁。

## 三、方案权衡

| 候选方案 | 改动影响半径 | 潜在失效模式 | 回退成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：四表补齐 6 项最小列与 `docker_die`；锁冲突与非法参数在入库前同步拒单 | `internal/store`、`internal/api` 及状态迁移 `T2` 定义 | 被 `409` 拒绝的并发撞锁请求不会出现在 `deploypulse history` 列表中（保持发布历史干净，排查撞锁需查看结构化日志与 `/metrics` 拒单指标） | 低（若后续确需记录撞锁流水，仅需在冲突分支补写一条记录即可） |
| **方案 B（否决）**：并发锁冲突先写入 `PENDING` 再经 `T2` 置为 `FAILED(lock_conflict)` | 保留早期草图中“锁冲突走 T2”的字面表述 | Webhook 重试或并发请求会向 `deployments` 表刷入大量无效失败记录，加剧 SQLite 写锁竞争并增加误释放活跃锁的风险 | 低 |
| **方案 C（否决）**：完全不增加新列，将观察窗时间、容器 ID 等拼入 `error_reason` 或 `summary` JSON 字符串 | 表面不改动原草图列名 | 丧失数据库列级类型约束、唯一去重索引与高效查询能力，崩溃重启收敛逻辑极易因字符串解析出错而失效 | 高（后期不得不进行破坏性表结构迁移） |

## 四、验收标准

1. **四表结构与约束检查**：SQLite `sqlite_master` 中的核心业务表严格为 `services`、`deployments`、`service_locks`、`incident_reports` 四张（不含迁移版本元信息表），且 6 项新增列与 `docker_die` 枚举约束完整就位。
2. **入库前同步拒单验证（关联 `S11a`）**：对同一服务并发发起 `N >= 10` 个发布请求，严格只有 `1` 个请求入库并推进至 `BUILDING`，其余 `N - 1` 个同步返回 HTTP `409 Conflict`，且 `deployments` 表新增行数严格为 `1`；非法参数（`400`）与 `OPEN` 态常规发版（`423`）时 `deployments` 表新增行数严格为 `0`。
3. **崩溃分类与去重验证（关联 `S5b`、`S7b`、`S7c`）**：
   - `S5b`：容器非 OOM 退出（含外部 `SIGKILL` 退出码 `137` 但 `OOMKilled=false`）严格记录 `trigger_source = 'docker_die'`。
   - `S7b`：依据 `deployments.switched_at` 100% 过滤 `startsAt < switched_at` 的滞后告警。
   - `S7c`：多源并发告警与容器事件经 `incident_reports.dedup_key` 幂等去重，严格仅触发 `1` 次回滚与 `+1` 失败计数。

## 五、未实测边界

- 截至 `2026-11-20`，正式 SQL DDL 迁移文件与 SQLite 唯一索引并发冲突单测尚未落盘；`incident_reports.dedup_key` 的具体生成格式（融合 Alertmanager `fingerprint` 与 Docker `oom`/`die` 事件）将在阶段二契约定义与阶段三实现中落地并经 `-race` 测试验证。
