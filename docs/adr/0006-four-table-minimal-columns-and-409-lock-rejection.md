# ADR-006：严守 4 张 SQLite 核心表的 6 项最小补列/枚举与并发锁冲突 `409` 入库前直拒

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q06`（来源：`D-S3` + `D-NFR-09`）
- **作用范围**：`internal/store/`（`DP-1.3`）、`internal/api/`、`internal/deploy/`（`T2` 边界）、`README.md`、`docs/development-guide.md`
- **不可变声明**：本文档遵循 Append-Only 纪律，一经采纳不可直接覆盖修订；后续变更须新增 `Superseding` ADR。

---

## 一、背景与事实依据

1. DeployPulse 严守「仅保留 4 张核心 SQLite 表（`services`、`deployments`、`service_locks`、`incident_reports`），不新增第 5 张业务表」红线（`AGENTS.md:9`、`docs/development-guide.md:70-77`）。
2. 阶段一定界核查出原 4 表草图存在 **6 项需求语义缺口**（`d9a4818:docs/development-guide.md:70-75, 224-225`）：
   - `deployments` 缺独立观察窗起点与截止字段，`updated_at` 易被其他写入覆盖，无法作为 Alertmanager `startsAt` 滞后过滤与 `OBSERVING` 重启剩余观察期基准；
   - `deployments` 缺目标容器 ID，无法与磁盘 Nginx 配置元数据头及容器 Labels 构成三方交叉核验闭环；
   - `services` 缺当前稳定单指针（`stable_deploy_id`），连续发布同 tag 或人工回滚时追溯易生歧义；
   - `incident_reports` 缺持久化事件幂等键（防 `OBSERVING` 重启后丢失内存去重状态）、未明确 `report_path` 与 `.json`/`.md` 双文件的映射约定，且 `trigger_source` 仅列 `alertmanager`/`docker_oom`，漏掉非 OOM 容器意外死亡（如外部 `SIGKILL` 退出码 `137` 且 `OOMKilled=false` 或进程非零崩溃）；
   - `service_locks` 仅存 `holder_pid` 与 `expires_at`，在 Linux PID 回绕重用场景下不足以区分活跃实例与已亡旧进程。
3. 原 Mermaid 状态图（`d9a4818:docs/development-guide.md:57`）将 `PENDING --> FAILED` 标注为「锁冲突/参数错误/重启中断」，但参数非法（如 JSON 错、服务不存在）与高并发撞锁若先写入 `deployments` 再标 `FAILED`，会用无效请求污染发布历史表并引发误删他人锁的并发隐患。

---

## 二、最终裁决（冻结不变量）

### 2.1 4 张核心表严守不增表，冻结 6 项最小必需列与枚举扩展
在不新增任何第 5 张核心表的前提下，冻结 4 表字段终版边界（供 `DP-1.3` 落盘正式 SQL DDL 迁移文件，本 ADR 不越界写 DDL）：

| 表名 | 原契约字段 | 冻结新增最小必需字段 / 枚举修订 | 锁定语义与用途 |
| :--- | :--- | :--- | :--- |
| **`services`** | `name`、`active_slot`、`stable_version`、`stable_image_tag`、`stable_image_sha256`、`last_rollback_at`、`consecutive_failures`、`circuit_state`、`circuit_opened_at`、`updated_at` | 新增 **`stable_deploy_id`**（可空） | 精确锚定当前稳定制品对应的 `deployments.id`，消除同 tag 连续发版与人工回滚选型歧义 |
| **`deployments`** | `id`、`service_name`、`trigger_type`、`version`、`image_tag`、`image_sha256`、`target_slot`、`status`、`error_reason`、`rollback_of`、`created_at`、`updated_at`、`finished_at` | 新增 **`switched_at`**（可空）、**`observation_deadline`**（可空）、**`container_id`**（可空） | ① `switched_at` / `observation_deadline` 锁定观察窗起止基准（支撑 `S7b` `startsAt < switched_at` 过滤与 `S10d` 剩余观察期计算）；② `container_id` 连同 Docker Labels 与 Nginx 配置头构成 `S10` 三方交叉核验闭环 |
| **`service_locks`** | `service_name`、`deploy_id`、`holder_pid`、`acquired_at`、`expires_at` | 新增 **`holder_instance_id`** | 记录控制面单次启动生成的唯一随机实例 ID（配合宿主机单实例锁文件），杜绝 Linux PID 重用误判（`S10e`） |
| **`incident_reports`** | `id`、`service_name`、`deploy_id`、`trigger_source`、`summary`、`report_path`、`created_at` | ① 新增 **`dedup_key`**（配合查询/唯一约束）；② 明确 **`report_path`** 存不含后缀的基准路径（固定映射 `<report_path>.json` 与 `<report_path>.md` 同源双文件）；③ `trigger_source` 枚举扩展为 **`alertmanager` / `docker_oom` / `docker_die`** | ① 跨重启持久化多源告警/容器事件去重（`S7c`）；② 双文件落盘确定性定位；③ 严防将非 OOM 意外崩溃（含外部 `SIGKILL` 退出码 `137` 但 `OOMKilled=false`）误标为 `docker_oom`（`S5b`） |

### 2.2 入库前同步拒单 vs `T2 (PENDING -> FAILED)` 严格区隔
1. **入库前同步拒绝（绝不创建 `deployments` 记录，零垃圾单、不计 `consecutive_failures`、不触碰 `service_locks`）**：
   - 参数非法（JSON 格式错误、必填项缺失、非法字符或越权路径）→ 同步返回 HTTP `400 Bad Request`；
   - 服务不在配置白名单 → HTTP `404 Not Found`（或 `400`）；
   - Git Webhook 验签失败 → HTTP `401` / `403`；非目标分支 Push → HTTP `200` / `202 ignored`；
   - 服务处于 `circuit_state == OPEN` 时的常规发版（`cli deploy` / `webhook`）与 `auto_rollback` → HTTP `423 Locked`（`OPEN` 下 `manual_rollback` 放行规则见 `ADR-009`）；
   - **同服务并发锁冲突 → 入库前同步返回 HTTP `409 Conflict`，不落 `deployments` 垃圾单**（记录结构化 JSON 审计日志与 Prometheus 拒单计数指标）。
2. **入库后 `T2 (PENDING -> FAILED)` 严格收敛边界**：
   - 同步更新 `README.md` 与 `docs/development-guide.md` 的 Mermaid 状态图边注，`PENDING --> FAILED` 收敛为「**重启中断 / 异步前置失败**」；
   - 仅在发布单已合法落盘 `PENDING` 后、尚未执行 `T1 (PENDING -> BUILDING)` 前发生控制面崩溃重启（`S10a`，`error_reason=interrupted_by_restart`；若为 `T10` 移交锁的 `auto_rollback` 单则同步直达 `OPEN`，见 `ADR-008`/`ADR-010`）或异步调度前置校验失败（如入队后目标服务配置被移除）时触发 `T2`；
   - 任意 `T2` 释放锁前必须强制校验 `WHERE service_name = ? AND deploy_id = ?`，严禁删除他人锁。

---

## 三、备选方案与三维权衡表

| 方案 | 改动影响半径 | 潜在失效模式 | 回滚成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：4 表补齐 6 项最小列 + `docker_die`；锁冲突与参数错于入库前同步直拒不落表 | `internal/store`（`DP-1.3`）、`internal/api`、状态图 `T2` 边注 | 并发撞锁记录仅留在结构化日志与 `/metrics` 指标中，不在 `deploypulse history` 表内出现（符合发布历史洁净原则，运维排查并发拒单需看日志/指标） | 低（若后续需要入库锁冲突审计单，仅在锁冲突处补写 `PENDING->T2->FAILED` 分支即可） |
| **方案 B（否决）**：锁冲突落一条 `PENDING -> T2 -> FAILED(lock_conflict)` 审计单 | 保留原图字面「锁冲突」字样 | 高并发重试或 Webhook 抖动会向 `deployments` 注入大量噪声失败单，且写盘竞争加剧 SQLite 写锁争用，增加误删他人锁的实现风险 | 低 |
| **方案 C（否决）**：保持 4 表草图一字不增，把缺失语义塞进 `error_reason`/`summary` JSON 串 | 表面不改草图列名 | 丧失列级类型约束、唯一去重索引与高效重启查询能力，`OBSERVING` 崩溃收敛极易出现解析脆弱性 | 高（后期被迫做破坏性表结构迁移） |

---

## 四、可证伪验收锚点

1. **4 表红线与补列断言（`DP-1.3` / `DP-2.2`）**：SQLite `sqlite_master` 中业务表数量严格为 `4`（不含迁移元数据表如 `schema_migrations` 时业务核心表恰为 `services`/`deployments`/`service_locks`/`incident_reports`），且 6 项新增列及 `docker_die` 枚举约束全部就位。
2. **入库前直拒断言（关联 `S11a`）**：同服务并发释放 `N >= 10` 个发布请求，严格仅 `1` 个落盘并进入 `BUILDING`，其余 `N - 1` 个同步返回 HTTP `409 Conflict` 且 `deployments` 表新增行数严格 `== 1`；非法参数（`400`）与 `OPEN` 拒常规发版（`423`）均满足 `deployments` 新增行数 `== 0`。
3. **非 OOM 分类与去重断言（关联 `S5b`、`S7b`、`S7c`）**：
   - `S5b` 容器非 OOM 退出（含外部 `SIGKILL` 退出码 `137` 但 `OOMKilled=false`）严格写 `trigger_source = 'docker_die'`；
   - `S7b` 精准依据 `deployments.switched_at` 过滤 `startsAt < switched_at` 滞后告警；
   - `S7c` 多源并发告警/事件经 `incident_reports.dedup_key` 幂等去重，严格仅触发 `1` 次回滚与 `+1` 失败计数。

---

## 五、未实测假设显式声明

- **截至 2026-11-20 尚未实测**：正式 SQL DDL 迁移脚本（`DP-1.3`）与 SQLite 唯一索引并发冲突行为尚未编写和执行单测；`incident_reports.dedup_key` 的精确拼接规则（Alertmanager `fingerprint` vs Docker `oom`/`die` 同部署聚合键）须在阶段二契约（`DP-1.3` / `DP-1.4`）与 `DP-5.4` 实现中落地并经 `-race` 单测验证。
