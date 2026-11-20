# ADR-0013：观察窗外异常处置作用域、`SUCCEEDED` 终态不可变与 OOM/崩溃留证降级边界

| 元信息项 | 内容 |
| :--- | :--- |
| **状态** | `Accepted` |
| **日期** | `2026-11-20` |
| **对应议题** | `Q13`（对应 `D-S7`，整合 `S5a/b`、`S7a~c` 与 `S8a/b` 留证不变量，主人已拍板采用推荐方案 A） |
| **作用范围** | `internal/rollback`（`DP-5.4`、`DP-5.6`）、`internal/observability`（`DP-5.3`、`DP-5.5`）、`internal/store` |
| **关联 ADR** | [ADR-0002](0002-v1-deployment-topology-and-p0-gate.md)、[ADR-0005](0005-prometheus-file-sd-service-discovery.md)、[ADR-0006](0006-four-table-minimal-columns-and-409-lock-rejection.md)、[ADR-0007](0007-timing-inequalities-probe-and-zero-502-thresholds.md)、[ADR-0008](0008-rollback-7-state-flow-and-no-recursive-rollback.md) |
| **不可变声明** | **Append-Only 受保护契约**：本 ADR 一经 `Accepted` 禁止原地修改或静默覆写；若后续调整裁决，必须新增编号 ADR 并通过 `Supersedes` 声明演进。 |

---

## 一、背景与事实依据

1. **状态机终态约束**：`docs/development-guide.md`（第 2.2 节）的 7 态状态机仅定义 `OBSERVING -> FAILED` 触发留证与自动回滚，`SUCCEEDED` 为不可变终态（`SUCCEEDED -> *` 全部属于非法迁移，见 [ADR-0008](0008-rollback-7-state-flow-and-no-recursive-rollback.md)），但此前未明确“版本已通过观察窗进入稳定运行期后才爆发延迟告警或内存泄漏 OOM”时，控制面是否自动回滚。
2. **真 OOM 留证与 P0 实测阻塞事实**：
   - `docs/development-guide.md`（第 1 节、第 3 节 `DP-P5`、第 4 节“OOM 采样与证据”）明确：容器 OOM 退出后 `/proc/<pid>` 立即消失且 cgroup v2 路径可能销毁，必须自容器启动起滚动环形采样、先冻结留证再清理容器，且 `OOMKilled == true` 为主证据、`ExitCode == 137` 单独不足以判定 OOM；
   - `docs/verification/2026-11-19/container-probe.json`（及 `docs/development-guide.md` 第 5 节第 3 小节）实测记录了 2026-11-19 两次探针在当前工具执行环境中读取宿主 PID `147425`/`147892` 的 `/proc/<pid>/{status,fd,net/tcp,cgroup}` 全部返回 `ENOENT`（`memory_samples: []`），证明采样层必须内置不可用时的诚实降级契约，**绝对禁止填零伪造**。

---

## 二、最终裁决（确定性不变量，采用推荐方案 A）

### 2.1 首版（v1）自动回滚时间作用域与 `SUCCEEDED` 不可变铁律

- **自动回滚严格限于 `OBSERVING` 观察窗内**：在 v1 中，仅当目标发布单处于 `OBSERVING` 状态且故障事件通过身份（`service`/`deploy_id`/`version`/`slot`）、状态（`status == firing`）与时间（`startsAt >= switched_at`）校验时，才经 `T10` 触发防雪崩自动回滚判定。
- **`SUCCEEDED` 终态永久不可变**：严禁因观察窗结束后的延迟异常而回改原 `SUCCEEDED` 发布单状态。
- **观察窗外异常处置（只留证告警、不自动回滚）**：
  - 当已稳定运行（当前关联活跃槽位对应单据已为 `SUCCEEDED`）的容器收到有效 Alertmanager 告警或 Docker `oom`/`die` 事件时，控制面**严禁自动发起 `auto_rollback`**，避免外部依赖波动或运行多天后的业务突发流量误把稳定版回退到过期历史版；
  - 控制面**必须完整执行故障留证与可观测打点**：生成同源 `.json` + `.md` 留证报告、写入 `incident_reports`（关联该活跃槽位 `deploy_id` 与准确 `trigger_source`）并递增 `/metrics` 故障计数，由运维人员核查后显式执行 `deploypulse rollback <service>`（按 [ADR-0008](0008-rollback-7-state-flow-and-no-recursive-rollback.md) `S9d` 选历史上一稳定版回切）。

### 2.2 OOM 环形采样、`docker_oom` vs `docker_die` 与诚实降级不变量

1. **启动即采样与有界内存**：
   - 新槽位容器在 `PRECHECKING` 启动同时即开启 Docker Events（`oom`/`die`）订阅与并发安全泛型 `RingBuffer[Snapshot]` 周期采样（默认采样周期 `1s`，可配 `200ms`～`5s`；默认容量 `60` 帧，写满自动覆写最旧帧，**单容器缓冲内存占用 `<= 2 MiB`**），完整覆盖启动期、切流期与观察期的瞬时 OOM。
2. **动态 cgroup v2 解析与视图语义诚实标注**：
   - cgroup 路径必须通过 `/proc/<pid>/cgroup` 动态解析（严禁硬编码 `/sys/fs/cgroup/docker/<id>`，适配本机 `cgroup2fs` + `systemd` 驱动）；
   - cgroup v2 必须分开记录 `memory.current`、`memory.max`，以及 **`memory.events`（层级汇总计数）** 与 **`memory.events.local`（本级容器精确计数）**，严禁混淆二者；
   - `/proc/<pid>/net/tcp`（或 `nsenter` + `ss`）在报告 JSON/MD 中**必须显式标注为「容器网络命名空间（netns）级 socket 视图」**，严禁宣称为单进程独占连接列表；
   - cgroup v1 在本机未经验证，v1 不宣称为已验收能力（参见 [ADR-0002](0002-v1-deployment-topology-and-p0-gate.md)）。
3. **先冻结留证、后清理容器严格时序**：
   - 收到异常信号后严格按顺序执行：`Freeze(RingBuffer)` → `ContainerInspect` → `ContainerLogs(tail=200)` → 读取可读 cgroup 事件（若退出后目录已销毁则保留退出前末帧并标注销毁状态）→ 原子落盘 `.json` + `.md` 报告并写入 `incident_reports`（带持久化 `dedup_key`，参见 [ADR-0006](0006-four-table-minimal-columns-and-409-lock-rejection.md)）→ **全部完成后**方可移除异常容器。
4. **`docker_oom` 与 `docker_die` 主证据严格区分**：
   - **`trigger_source = docker_oom`**：必须以 `ContainerInspect.State.OOMKilled == true` 作为**主证据**（辅以 `ExitCode == 137` 与 cgroup `oom`/`oom_kill` 计数）；
   - **`trigger_source = docker_die`**：当 `ContainerInspect.State.OOMKilled == false` 且容器非零意外退出时——**包括外部 `SIGKILL` 产生的 `ExitCode == 137`** 或进程 panic 退出（如 `ExitCode == 2`）——**严禁误标为 `docker_oom`**，必须归类为 `docker_die`（对齐 [ADR-0006](0006-four-table-minimal-columns-and-409-lock-rejection.md)）。
5. **非固定帧承诺与 `/proc` 不可见/瞬亡诚实降级红线**：
   - 不承诺每次内核 OOM 具备固定帧数或毫秒级延迟；报告必须如实记录元信息：`sample_interval_ms`、`frames_captured`、`last_sample_at`、`event_received_at`；
   - 若宿主 `/proc/<pid>` 不可见或无权限（`ENOENT`/`EACCES`）或容器启动后 `< 200ms` 瞬亡（早于首 tick 致 `frames_captured == 0`），对应采集项必须显式输出 `status: "unavailable"`（数值字段为 `null`/缺省）与非空 `unavailable_reason`（如 `proc_pid_enoent`、`proc_permission_denied`、`container_exited_before_first_sample`、`cgroup_path_removed`），**绝对禁止填 `0` 伪造为合法测量值**，且不得 panic 或阻塞自动回滚主流程。

---

## 三、备选方案与三维权衡表

| 方案 | 改动影响半径 | 潜在失效模式 | 回滚成本 |
| :--- | :--- | :--- | :--- |
| **选定方案 A**：v1 自动回滚严格限于 `OBSERVING` 观察窗内；窗外异常守住 `SUCCEEDED` 不可变，仅完整留证与指标打点，由人工 `rollback` | 清晰隔离发布态与稳态运维边界；`OBSERVING` 结束释放环形采样器内存与锁，不引入稳态后台持续自愈编排复杂度 | 若版本存在极慢内存泄漏（运行数小时/数天后 OOM），需运维收到告警/留证后人工执行一键 `deploypulse rollback`，非全自动无人值守自愈 | **低**：v2 若确需稳态自动自愈，可独立新增可选 `post_deploy_auto_rollback` 开关与单独策略 ADR，不破坏现有 7 态机与 `SUCCEEDED` 不可变契约 |
| **备选方案 B**：观察窗外稳定运行期收到告警或 OOM 也自动新建 `auto_rollback` 单回切历史上一稳定版 | 需全生命周期常驻所有业务容器环形采样器、处理窗外瞬时抖动防抖、并与稳态人工发版/运维操作竞争服务锁 | 外部依赖（如下游第三方接口抖动）导致稳定运行 7 天的 `v10` 触发 5xx 告警，系统自动把线上静默回退到 1 个月前已不兼容的 `v9`，引发更严重业务数据错乱 | **高**：一旦开启稳态自动回退，误杀事故排查与止损成本显著高于人工确认回滚 |

---

## 四、可证伪验收锚点（直通阶段 3 / 阶段 6 验收测试）

| 锚点 | 目标阶段 | 可机测断言与禁止放水红线 |
| :--- | :--- | :--- |
| **窗外异常仅留证不自动回滚单测/集成测试** | `DP-P5` / `DP-P6` | 发布单 `D1` 已进入 `SUCCEEDED`（观察窗外），向其活跃容器注入 Alertmanager 告警或 Docker OOM/`die`：① `D1.status` 保持 `SUCCEEDED` 不可变；② `incident_reports` 落盘完整 JSON+MD 报告且 `/metrics` 故障计数 `+1`；③ **不新建**任何 `auto_rollback` 发布单（`COUNT(rollback_of = 'D1') == 0`）；④ 运维随后执行 `deploypulse rollback` 可正常回切 |
| **`S5a`（真 OOM 环形留证 + 先冻结再清理）** | `DP-P5` / `DP-P6` | 真宿主机 `/proc` 可读前提下触发 32 MiB 禁 Swap 逐页写入真 OOM：报告含 `OOMKilled == true`、`ExitCode == 137`、`frames_captured >= 1`、`memory.events` 与 `memory.events.local` 分开记录、netns 视图标注、`<= 200` 行日志、`trigger_source == docker_oom`；异常容器仅在报告落盘入库后清理 |
| **`S5b`（非 OOM 意外崩溃归类 `docker_die`）** | `DP-P5` / `DP-P6` | 对运行中容器施加外部 `SIGKILL`（`ExitCode == 137` 且 `OOMKilled == false`）或非零 panic（`ExitCode == 2`）：断言 `inspect.OOMKilled == false`、`trigger_source == docker_die`（**严禁误标 `docker_oom`**），同样先冻结留证再清理 |
| **`S7a`/`S7b`/`S7c`（无流量 `NaN` / 滞后过滤 / 多源去重）** | `DP-P5` / `DP-P6` | 无流量不误告警且禁将 `NaN` 序列化为 `0ms`；`resolved`/旧 `deploy_id`/`startsAt < switched_at` 100% 过滤拦截；多源并发按持久化 `dedup_key` 严格去重 |
| **`S8a`/`S8b`（`/proc` ENOENT 与瞬亡丢帧诚实降级）** | `DP-P5` / `DP-P6` | 注入 `/proc` `ENOENT`/`EACCES` 或 `< 200ms` 瞬亡（`frames_captured == 0`）：不 panic、不阻塞回滚；JSON+MD 对应项显式标 `status: "unavailable"` + 非空 `unavailable_reason`，**严禁填 `0` 伪造为 `0 B` / `0 FD`** |

---

## 五、未实测假设显式声明

- 截至 `2026-11-20`，真实宿主机上的 `/proc/<pid>` 采样（含非 root 权限验证）、cgroup v2 `memory.events` / `memory.events.local` 增量采集、`RingBuffer[Snapshot]` 守护、Docker Events 订阅与留证报告生成器均**尚未实现与实测**（`DP-5.3` / `DP-5.5` 未通过，参见 `docs/development-guide.md` 第 5 节第 3 小节）；
- `S5a` 依赖 [ADR-0002](0002-v1-deployment-topology-and-p0-gate.md) 中 `DP-P0` 出口先在真实宿主机打通 `/proc` 与 cgroup v2 采样权限，全部断言将在 `DP-P5` / `DP-P6` 实测验证。
