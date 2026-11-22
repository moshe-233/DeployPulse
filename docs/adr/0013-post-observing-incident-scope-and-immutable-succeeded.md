# ADR-013：观察窗外异常处置边界、`SUCCEEDED` 终态不可变与采样降级规范

- **状态**：`Accepted`
- **替代指向**：R05 关于非计划 exit 0 的分类由 [ADR-023](0023-unplanned-exit-zero-classification.md) supersede；终态不可变与观察窗外边界继续有效。
- **日期**：`2026-11-20`
- **对应议题**：`Q13`
- **作用范围**：`internal/rollback`（事件过滤、冷却与熔断）、`internal/observability`（环形采样、留证报告）、`internal/store`
- **关联决策**：[ADR-002](0002-v1-deployment-topology-and-environment-gate.md)、[ADR-005](0005-prometheus-file-sd-service-discovery.md)、[ADR-006](0006-four-table-minimal-columns-and-409-lock-rejection.md)、[ADR-007](0007-timing-inequalities-probe-and-zero-502-thresholds.md)、[ADR-008](0008-rollback-7-state-flow-and-no-recursive-rollback.md)
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。

## 一、背景与依据

1. **终态不可变与观察窗外异常边界**：在 7 态状态机中，仅 `OBSERVING -> FAILED`（`T10`）会触发自动回滚，而 `SUCCEEDED` 是不可变终态（任何 `SUCCEEDED -> *` 的迁移均属非法，见 [ADR-008](0008-rollback-7-state-flow-and-no-recursive-rollback.md)）。因此需要明确：当新版本顺利通过观察窗进入 `SUCCEEDED` 稳态运行后，若因慢速内存泄漏或下游波动触发告警/OOM，系统应如何响应。
2. **真 OOM 留证时序与不可读降级**：
   - 容器因 OOM 退出后，宿主机 `/proc/<pid>` 会立即消失，对应的 cgroup v2 子目录也可能被回收；因此必须从容器启动起即持续滚动采样，并在故障发生后**先冻结采样缓冲并落盘报告，再删除异常容器**。同时，判定 OOM 必须以 `OOMKilled == true` 为主证据，不能仅凭 `ExitCode == 137`（外部 `SIGKILL` 同样产生 `137`）。
   - 环境实测（见[阶段一环境基线](../spec/stage1-scope-and-acceptance.md#环境基线)）表明，当存在 PID 命名空间隔离、非 root 权限读取 root 容器 `/proc/<pid>/fd`（`EACCES`）或容器瞬亡时，部分 `/proc` 指标无法读取；采样层必须提供如实标记 `unavailable` 的降级机制，**严禁填 `0` 伪造数据**。

## 二、决策内容

### 2.1 自动回滚时间作用域与 `SUCCEEDED` 终态不可变

- **v1 自动回滚严格限于 `OBSERVING` 观察窗内**：仅当目标发布单处于 `OBSERVING` 状态，且故障事件通过身份标签（`service`/`deploy_id`/`version`/`slot`）、告警状态（`status == firing`）及时间戳（`startsAt >= switched_at`）校验时，才经 `T10` 进入自动回滚流程。
- **`SUCCEEDED` 终态永久不可变**：严禁因观察窗结束后的运行期异常回改已达 `SUCCEEDED` 的发布单状态。
- **观察窗外异常处置规则（`S13`：只留证打点，不自动回滚）**：
  - 当已达 `SUCCEEDED` 的在线活跃容器收到有效 Alertmanager 告警或 Docker `oom`/`die` 事件时，控制面**严禁自动发起 `auto_rollback`**（防止运行多天后因外部依赖抖动或突发流量，将线上版本自动回退到早已不兼容的旧版本）。
  - 控制面**必须完整执行故障留证与监控打点**：生成同源 `.json` 与 `.md` 留证报告、写入 `incident_reports` 表（关联当前活跃槽位的 `deploy_id` 与准确的 `trigger_source`）并递增 `/metrics` 故障计数器，交由运维人员评估后手动执行 `deploypulse rollback <service>`（按 [ADR-008](0008-rollback-7-state-flow-and-no-recursive-rollback.md) `S9d` 规则回切至历史上一稳定版本）。

### 2.2 OOM 环形采样、`docker_oom` vs `docker_die` 分类与 `unavailable` 降级

1. **容器启动即采样与有界内存**：
   - 新槽容器在 `PRECHECKING` 启动时即同步开启 Docker Events（`oom`/`die`）订阅与并发安全泛型 `RingBuffer[Snapshot]` 周期采样（默认周期 `1s`，可配置 `200ms~5s`；默认容量 `60` 帧，写满后循环覆盖最旧帧，**单容器缓冲内存占用 `<= 2 MiB`**），覆盖预检期、切流期与观察期的突发异常。
2. **动态 cgroup v2 路径解析与视图语义标注**：
   - 必须通过 `/proc/<pid>/cgroup` 动态解析容器 cgroup 路径（严禁硬编码 `/sys/fs/cgroup/docker/<id>`，以适配 `cgroup2fs` + `systemd` 驱动）。
   - 分开采集并记录 cgroup v2 的 `memory.current`、`memory.max`，以及 **`memory.events`（子树层级汇总计数）** 与 **`memory.events.local`（当前容器本级精确计数）**，严禁混为一谈。
   - `/proc/<pid>/net/tcp` 在 JSON 与 Markdown 报告中**必须显式标注为“容器网络命名空间（netns）级 socket 视图”**，不得表述为单进程独占连接列表。
3. **“先冻结留证、后清理容器”的固定时序**：
   - 收到异常信号后，严格按以下顺序执行：`Freeze(RingBuffer)` → `ContainerInspect` → `ContainerLogs(tail=200)` → 读取当前可读的 cgroup v2 事件（若容器退出后 cgroup 目录已销毁，则保留退出前最后一帧数据并标注目录已销毁）→ 原子落盘 `.json` 与 `.md` 双格式报告并写入 `incident_reports`（含持久化 `dedup_key`）→ **上述步骤全部完成后**方可删除异常容器。
4. **`docker_oom` 与 `docker_die` 严格区分**：
   - **`trigger_source = docker_oom`**：必须以 `ContainerInspect.State.OOMKilled == true` 作为**主判定依据**（辅以 `ExitCode == 137` 及 cgroup `oom`/`oom_kill` 计数）。
   - **`trigger_source = docker_die`**：当 `ContainerInspect.State.OOMKilled == false` 且容器非零意外退出时——**包括外部 `SIGKILL` 导致的 `ExitCode == 137`** 或进程 panic（如 `ExitCode == 2`）——**严禁误标为 `docker_oom`**，必须归类为 `docker_die`（见 [ADR-006](0006-four-table-minimal-columns-and-409-lock-rejection.md)）。
5. **采样元信息记录与不可读/瞬亡降级红线**：
   - 不虚构固定帧数或固定毫秒级延迟承诺；报告须如实记录采样元信息：`sample_interval_ms`、`frames_captured`、`last_sample_at`、`event_received_at`。
   - 若宿主机 `/proc/<pid>` 不可见或无权限（`ENOENT`/`EACCES`），或容器启动后 `< 200ms` 瞬亡（早于首个采样 tick 导致 `frames_captured == 0`），对应采集项必须显式输出 `status: "unavailable"`（数值字段置为 `null` 或省略）及非空 `unavailable_reason`（如 `proc_pid_enoent`、`proc_permission_denied`、`container_exited_before_first_sample`、`cgroup_path_removed`），**绝对禁止填 `0` 伪造为合法测量值**，且不得引发 panic 或阻塞自动回滚流程。

## 三、方案权衡

| 候选方案 | 改动影响半径 | 潜在失效模式 | 回退成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：v1 自动回滚严格限于 `OBSERVING` 观察窗内；窗外异常保持 `SUCCEEDED` 不变，仅完整留证并打点，由人工决定是否 `rollback` | 清晰划分发布观察期与稳态运行期边界；观察窗结束后即可释放环形采样缓冲与服务锁，不引入后台常驻自愈的锁争用 | 若新版本存在极慢速内存泄漏（运行数小时或数天后才 OOM），需运维在收到告警和留证报告后手动执行 `deploypulse rollback` | 低（后续版本若需稳态自动回滚，可独立增加配置开关与新 ADR，不影响现有 7 态状态机） |
| **方案 B（否决）**：观察窗结束后（`SUCCEEDED` 稳态期）收到告警或 OOM 也自动新建 `auto_rollback` 单回退 | 需在全生命周期常驻所有容器的采样器，并处理稳态抖动与人工操作之间的锁竞争 | 线上稳定运行多日的版本若因下游第三方接口瞬时抖动触发 5xx 告警，会被系统静默回退到早期旧版本，引发更严重的业务兼容性事故 | 高（稳态误回滚的排障与业务止损成本远高于人工确认一键回滚） |

## 四、验收标准

| 验收项 | 验收断言与红线 |
| :--- | :--- |
| **`S13`（观察窗外异常仅留证不自动回滚）** | 发布单 `D1` 已达 `SUCCEEDED` 后，向其活跃容器注入 Alertmanager 告警或 Docker OOM/`die` 事件：① `D1.status` 保持 `SUCCEEDED` 不变；② `incident_reports` 落盘完整 JSON+MD 报告且 `/metrics` 故障计数 `+1`；③ **不新建**任何 `auto_rollback` 单（`COUNT(rollback_of = 'D1') == 0`）；④ 运维随后执行 `deploypulse rollback` 可正常回切 |
| **`S5a`（真 OOM 环形留证 + 先冻结再清理）** | 真实宿主机 `/proc` 可读条件下触发 32 MiB 禁 Swap 容器真 OOM：报告满足 `OOMKilled == true`、`ExitCode == 137`、`frames_captured >= 1`、`memory.events` 与 `memory.events.local` 分开记录、标注 netns 视图、附 `<= 200` 行日志、`trigger_source == 'docker_oom'`；异常容器仅在报告落盘写库完成后才被删除 |
| **`S5b`（非 OOM 意外退出归类为 `docker_die`）** | 对运行中容器发送外部 `SIGKILL`（`ExitCode == 137` 但 `OOMKilled == false`）或触发 panic（`ExitCode == 2`）：断言 `inspect.OOMKilled == false`、`trigger_source == 'docker_die'`（**严禁误标为 `docker_oom`**），同样先冻结留证再删除容器 |
| **`S7a`/`S7b`/`S7c`（零流量 `NaN` / 滞后过滤 / 多源去重）** | 零流量不误告警且严禁将 `NaN` 写成 `0ms`；`resolved`、旧 `deploy_id`、`startsAt < switched_at` 100% 过滤忽略；多源并发故障按持久化 `dedup_key` 严格去重 |
| **`S8a`/`S8b`（`/proc` 不可读与瞬亡降级）** | 注入 `/proc` `ENOENT`/`EACCES` 或 `< 200ms` 瞬亡（`frames_captured == 0`）：控制面不 panic、不阻塞回滚；JSON+MD 对应项显式标记 `status: "unavailable"` 与非空 `unavailable_reason`，**严禁填 `0` 伪造为 `0 B` 或 `0 FD`** |

## 五、未实测边界

- 截至 `2026-11-20`，宿主机普通用户 `/proc` 与 cgroup v2 采样权限已通过环境探针验证（见[阶段一环境基线](../spec/stage1-scope-and-acceptance.md#环境基线)）；生产级 `RingBuffer[Snapshot]` 采样器、Docker Events 订阅与同源 JSON/Markdown 报告生成器待阶段三实现与阶段四/五集成演练实测验证。
