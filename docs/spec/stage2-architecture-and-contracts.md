# SDLC 阶段二：架构设计与接口契约

> **交付状态**：架构决策与核心设计约束已汇总就绪；正式 Go 接口、SQL DDL、Schema、配置文件样例及配套验证产物尚未落盘，阶段二尚未完成。产品需求与验收场景见[阶段一文档](stage1-scope-and-acceptance.md)，各项设计决策背景见 [ADR 索引](../adr/README.md)。

## 系统拓扑与模块职责

v1 采用宿主机（Linux + cgroup v2）原生单实例运行 `deploypulsed` 守护进程，通过官方 Docker Engine SDK 直接管理业务容器；Nginx、Prometheus、Alertmanager、Grafana 四大基础设施组件由 Docker Compose 托管。CLI 是纯 HTTP 薄客户端；管理 REST API 默认仅绑定本地回环地址，Git Webhook 与 Alertmanager Webhook 分别按各自网络与验签边界接入。Prometheus 通过 `file_sd_configs` 直接抓取各业务容器 `/metrics`，严禁经 Nginx 代理混采或向 Prometheus 挂载 `docker.sock`（详见 ADR-002、ADR-005、ADR-014）。

| 模块 / 目录 | 核心职责与依赖边界 |
| :--- | :--- |
| `cmd/deploypulsed`、`internal/api` | 守护进程入口、根 Context 与信号优雅退出；REST API 与 Webhook 鉴权、参数校验及编排调用；统一错误码与入库前拒单语义。 |
| `cmd/deploypulse` | 覆盖 6 个子命令的纯 HTTP 薄客户端；严禁依赖 Docker SDK、SQLite 驱动或 `internal/store`。 |
| `internal/config` | YAML/环境变量加载、服务与构建白名单校验、超时参数与数学不等式静态检查；严禁反向依赖业务编排、存储、Docker 或 API 包。 |
| `internal/deploy` | 发布与回滚核心编排、7 态状态机、服务互斥锁、镜像 SHA-256 校验、健康探针轮询及启动崩溃收敛（`ReconcileOnStartup`）。 |
| `internal/store` | SQLite 四表 Schema 迁移、DAO、短事务封装与 CAS 条件状态更新；严禁反向依赖编排或 API 包。 |
| `internal/docker` | Docker Engine SDK 封装：自定义网络、镜像构建与 Inspect、容器启停删查、Exec、Logs、Stats 与 Events 订阅；严禁反向依赖编排或 API 包。 |
| `internal/nginx` | upstream 配置渲染、候选完整配置 `nginx -t -c` 校验、同文件系统原子替换、平滑 `reload`、线上实测流量核验与旧连接排空协调。 |
| `internal/observability`、`internal/rollback` | 容器 `/proc` 与 cgroup v2 环形采样、`file_sd` 目标原子写入、同源 JSON/Markdown 留证报告生成；告警与容器事件过滤去重、冷却期计算与熔断状态管理。具体接口签名与调用方向在正式契约代码中冻结。 |
| `demo-app`、`deploy/`、`scripts/` | 支持 4 种故障注入的被测服务与多阶段构建 Dockerfile、Compose 四组件配置、零 502 压测与端到端演练脚本（构建与运行入口由 Makefile 及 CI 统一提供）。 |

## 状态机、事务一致性与崩溃恢复

系统共定义 7 个状态：`PENDING`、`BUILDING`、`PRECHECKING`、`SWITCHING`、`OBSERVING`、`SUCCEEDED`、`FAILED`，任何场景下均不新增第 8 态。下方列出已冻结的 10 条合法迁移边（`T1～T10`）及边界规则；正式 Go 类型与状态守卫随代码契约落盘，本文不重复手写函数签名。

- **入库前同步拒单（不写 `deployments` 表、不累加失败计数、不触碰服务锁）**：
  - 参数格式错误、必填项缺失或路径注入尝试 → HTTP `400`
  - 服务未在配置白名单注册 → HTTP `404`（或 `400`）
  - 静态 Bearer Token 或 Git Webhook HMAC-SHA256 验签失败 → HTTP `401` / `403`
  - 服务处于熔断 `OPEN` 态时的常规发版或自动回滚 → HTTP `423`
  - 同服务并发锁冲突 → HTTP `409`
- **39 对非法迁移 100% 拦截**：7×7 共 49 对组合中，除 `T1～T10` 外的 39 对（7 个自环 + 12 个终态逃逸 + 10 个向前跳态 + 10 个向后倒退）均由双层守卫拦截：① 领域层白名单校验直接返回 `ErrInvalidTransition`；② 存储层 SQL 执行 `WHERE id = ? AND status = ?` 并强校验 `RowsAffected == 1`（注：`S10d` 重启后对未到期健康 `OBSERVING` 单原地继续观察，不发起状态写操作，不属于自环迁移）。
- **防递归回滚铁律**：`auto_rollback` 单在任意失败边（`T2/T4/T6/T8/T10`）进入 `FAILED` 时，**严禁递归触发二次自动回滚，必须直接将服务熔断态置为 `OPEN`**；`manual_rollback` 失败同样严禁触发自动回滚。

| 边 | 状态迁移（`From -> To`） | 触发条件与核心动作 | 失败计数 / `stable_*` 基线 / 服务锁处置 |
| :---: | :--- | :--- | :--- |
| **`T1`** | `PENDING -> BUILDING` | 持锁构建镜像并记录真实 SHA-256（回滚单：定位目标历史稳定制品并通过 `ImageInspect` 二次校验 SHA-256） | 保持持锁 |
| **`T2`** | `PENDING -> FAILED` | 入库后遭遇控制面重启中断（`S10a`）或异步调度前置校验失败 | 常规单不计失败次数（`auto_rollback` 直置 `OPEN`）；按 `deploy_id` 释放锁 |
| **`T3`** | `BUILDING -> PRECHECKING` | 镜像指纹核验通过；启动新槽容器，挂载环形采样器与 Docker Events 订阅，原子写入 Prometheus `file_sd` 目标 | 保持持锁 |
| **`T4`** | `BUILDING -> FAILED` | 镜像构建失败、历史稳定镜像丢失、SHA-256 不匹配（`S11b`）或重启中断 | 常规单不计失败次数（`auto_rollback` 直置 `OPEN`）；清理残留资源并按 `deploy_id` 释放锁 |
| **`T5`** | `PRECHECKING -> SWITCHING` | 新槽容器 HTTP/TCP 健康探针连续成功次数达到阈值（中途单次失败即归零重计） | 保持持锁 |
| **`T6`** | `PRECHECKING -> FAILED` | 探针超时、新槽容器异常退出或重启中断（`S2`/`S10a`）；仅清理本次 `deploy_id` 的新槽容器及 `file_sd` 目标，保留承载线上流量的旧槽容器与采集目标 | 常规单不计失败次数（`auto_rollback` 直置 `OPEN`）；旧槽线上流量零受损，按 `deploy_id` 释放锁 |
| **`T7`** | `SWITCHING -> OBSERVING` | `nginx -t -c` 校验通过 → 原子替换配置 → `nginx -s reload` → 实测线上流量已切入新槽 → 确认旧容器在途请求归零后发送 `SIGTERM` 下线旧容器；记录 `switched_at` 与 `observation_deadline`、更新 `active_slot`（含 `S10c` 重启补排空后转入观察） | 持续持有服务锁直至观察窗结束 |
| **`T8`** | `SWITCHING -> FAILED` | Nginx 配置校验或重载失败（`S12`）、`S10b` 重启回退、双槽皆坏（直置 `OPEN`），或 `S6` 排空超时（保留旧容器、禁 `SIGKILL`、同步更新 `active_slot`、记录无观察窗保护风险） | 常规单与人工回滚单 `consecutive_failures + 1`（达阈值置 `OPEN`），`auto_rollback` 保持锁移交时的计数并直接 `OPEN`；`stable_*` 保持不变；按 `deploy_id` 释放锁 |
| **`T9`** | `OBSERVING -> SUCCEEDED` | 观察窗到期且无未决有效故障事件 | `cli`/`webhook` 常规单：推进 `stable_*` 为本单并清零失败计数；`auto_rollback`：保持 `stable_*` 不变且**严禁清零失败计数**；`manual_rollback`：更新 `stable_*` 为目标稳定制品、不清零失败计数、保持原熔断态（如 `OPEN`）；按 `deploy_id` 释放锁 |
| **`T10`** | `OBSERVING -> FAILED` | 观察窗内收到有效告警、`docker_oom` 或 `docker_die`；必须先冻结采样并落盘报告 | 常规/人工单失败计数 `+1`（冷却期内同样 `+1`）。若满足自动回滚条件，在**单个 SQLite 短事务**内原子完成：原单 CAS 置 `FAILED` + 新建 `PENDING` 态 `auto_rollback` 单 + 将 `service_locks.deploy_id` 改绑至新回滚单；自动回滚单失败保持继承计数并直接 `OPEN`，禁止递归；否则更新熔断态（达阈值、无稳定基线或原单为 `auto_rollback` 时置 `OPEN`）并释放锁 |

- **服务锁并发与移交**：服务互斥同时由进程内 per-service 互斥锁与 SQLite `service_locks` 表唯一主键保证；释放锁时必须校验 `WHERE service_name = ? AND deploy_id = ?`。触发自动回滚时通过 `T10` 单短事务原子改绑 `deploy_id`，杜绝锁释放空窗期被外部请求插队；任何 SQL CAS 更新返回 `RowsAffected == 0` 时必须立即中止后续动作。
- **启动崩溃收敛（`ReconcileOnStartup`）**：控制面启动时通过进程级文件锁防双开，并交叉核验**线上实测流量、Nginx 磁盘配置、Docker 容器状态及 Labels** 三方事实：
  - `PENDING` / `BUILDING` / `PRECHECKING`：仅清理本次发布残留的新槽资源并置 `FAILED(interrupted_by_restart)`。
  - `SWITCHING`：以**线上实测流量归属**为第一判据。若流量仍在旧槽（`S10b`），还原旧配置备份并清理未接流的新槽；若流量已在新槽（`S10c`），**严禁删除在线新容器**，按 `S6` 规则无强杀排空旧槽后经 `T7` 进入 `OBSERVING`，同时重绑 `holder_instance_id` 持续持锁观察；若新旧双槽皆不可用，则置 `FAILED(interrupted_both_slots_unhealthy)` 并直达 `OPEN`。
  - `OBSERVING`（`S10d`）：新容器已退出则补采证据走 `T10`；未到期且健康则重绑锁原地继续观察；已到期且健康则走 `T9` 收敛。运行期严禁仅凭 `expires_at` 或 PID 检查强抢活跃锁（详见 ADR-012 与阶段一 `S10`）。

## 数据模型与对外契约

SQLite 数据库严格限定为 4 张核心业务表：`services`、`deployments`、`service_locks`、`incident_reports`。正式 SQL DDL 迁移文件待落盘；表结构及 6 项新增列定义以 [ADR-006](../adr/0006-four-table-minimal-columns-and-409-lock-rejection.md) 为唯一依据，本文不重复手写字段列表。所有状态流转、锁操作、稳定基线更新与事件去重均须控制在短事务（`< 100ms`）内完成，严禁跨数据库事务执行 Docker、Nginx 或网络 I/O。

| 契约领域 | 已冻结要求与待落盘契约内容 |
| :--- | :--- |
| **REST API 与 CLI** | 覆盖 `deploy`、`status`、`history`、`rollback`、`unlock`、`report` 六类操作；CLI 支持表格与 `--json` 输出。具体路由、请求/响应结构、错误码结构体、入库前同步拒单与异步执行边界待在 OpenAPI/Go 类型与 CLI 参数定义中落盘。 |
| **Git Webhook** | 遵循 ADR-014 与 ADR-025：配置 Secret 时强制校验 HMAC-SHA256 签名；v1 只接受 GitHub push，构建上下文目录、Dockerfile 与允许触发的分支均受静态白名单约束；源码由外部流程准备，控制面验证 repository/ref/SHA、干净工作树和稳定快照，不执行网络 fetch/pull；非目标分支 Push 返回 `200/202 ignored` 且不建单；重复投递执行持久化幂等去重。 |
| **Alertmanager 与 Docker Events** | 强制校验 `service/deploy_id/version/slot` 四元标签与 `startsAt >= switched_at`，过滤 `resolved` 及旧版本滞后事件；严格区分 `docker_oom`（`OOMKilled == true`）与 `docker_die`（`OOMKilled == false` 且任何非计划退出，包括 exit 0）；跨来源持久化 `dedup_key` 拼接与去重规则以 [events.json](../../contracts/events.json) 为准。有效事件持久化失败返回 `503`，已处理/重复/忽略项返回 `200` 摘要。 |
| **Prometheus 与留证报告** | `/metrics` 暴露宿主机与容器 CPU、内存/Swap、磁盘、FD 以及发布/回滚计数、熔断状态；`file_sd` 目标 JSON 格式、采样元信息、`unavailable` 降级原因、`traffic_observed` 标记以及同源 JSON/Markdown 报告 Schema 待落盘；数据库中 `report_path` 存无后缀基准路径，固定映射 `.json` 与 `.md` 双文件。 |
| **配置（`config.yaml`）** | 集中声明托管服务白名单与构建来源、监听地址与 Secret、容器内存限额、健康探针、排空/观察/冷却时长、熔断阈值及采样周期；启动时执行静态校验，任何非法配置或违反时序不等式的参数均 fail-fast 拒绝启动。 |

## 关键子系统设计要点

- **Docker 引擎与镜像指纹**：生产路径使用官方 `github.com/moby/moby/client`（保持默认 API 版本自动协商），锁定已通过 R01 探针的精确版本，严禁 `@latest`。本次证据覆盖 Engine `29.10.0/API 1.57`；历史 Engine `29.9.3/API 1.56` 与 CI 兼容性仍须单独验证。使用预建的自定义桥接网络；镜像构建完成后以 `ImageInspect.ID` 记录真实 SHA-256 摘要，发布与回滚启动容器前必须二次核验摘要，绝不盲信可变 Tag。
- **Nginx 原子切流与优雅排空**：新槽容器预检连续达标后，通过共享目录挂载（严禁单文件 bind mount 防旧 inode 残留）在同文件系统内生成包含候选 upstream 的完整配置文件，在真实 Nginx 容器内执行 `nginx -t -c` 校验通过后，经 `fsync -> os.Rename -> dir fsync` 原子替换并执行 `nginx -s reload`，随后发起真实 HTTP 探测确认流量已切入新槽。**必须将“磁盘配置文件”、“`reload` 命令返回值”、“当前实际处理流量的 worker”作为三个独立事实分别核验。** 配置省略 Nginx worker 强制退出计时；排空阶段通过旧容器 `/metrics` 在途请求数与旧 Nginx worker 存活状态确认连接归零后，再经真实 SDK 发送 `SIGTERM` 并在控制面等待上限内观察退出；若排空超时则保留旧容器、同步更新 `active_slot` 并显式报告无观察窗保护风险，严禁任由 Docker 宽限期满发送 `SIGKILL` 后谎报成功。
- **环形采样与故障留证**：新槽容器在 `PRECHECKING` 启动时即开启 Docker Events 订阅与有界 `RingBuffer[Snapshot]` 周期采样。收到异常信号后，严格按「冻结采样缓冲 → `ContainerInspect` → `ContainerLogs(tail=200)` → 读取 cgroup v2 计数 → 落盘 `.json`/`.md` 报告并写库」的顺序执行，**全部完成后方可删除异常容器**。`/proc` 不可读或容器 `< 200ms` 瞬亡时标记 `status: "unavailable"` 及原因，严禁填 `0`。严格区分 cgroup v2 `memory.events`（层级汇总）与 `memory.events.local`（本容器本级）；`/proc/<pid>/net/tcp` 须如实标注为容器网络命名空间（netns）级 socket 视图。零流量产生的 `NaN` 严禁伪装为 `0ms` 健康延迟。
- **防雪崩回滚与熔断器**：v1 仅在 `OBSERVING` 观察窗内触发自动回滚；滞后事件过滤、持久化 `dedup_key` 去重与冷却窗口同时生效（冷却期内仅抑制新建自动回滚单，仍照常留证并累加失败计数）。自动回滚失败时保持继承计数、直接置为 `OPEN` 且严禁递归；自动回滚成功时**不清零**连续失败计数；人工回滚自动选取历史上一合格稳定版本，在 `OPEN` 态下可执行人工回滚止血但完成后仍维持 `OPEN`；仅人工执行 `deploypulse unlock` 可解除 `OPEN` 并清零失败计数。观察窗结束（`SUCCEEDED`）后的异常仅留证打点，不改写终态、不自动回滚。
- **Demo 标靶与日志规范**：`demo-app` 提供 `/healthz`、`/api/ping`、`/metrics`（暴露 HTTP 状态码计数、延迟 Histogram、在途请求数 Gauge），收到 `SIGINT`/`SIGTERM` 时调用 `http.Server.Shutdown(ctx)` 优雅排空；内置 `probe_fail`、`slow`、`error_5xx`、`oom` 四种故障模式（其中 `oom` 模式分配内存后逐页写入以触发真实内核 OOM）。控制面统一使用 `log/slog` 输出结构化 JSON 日志，通过根 Context 管理取消与优雅退出。
- **监控栈与交付流水线**：Docker Compose 提供 Prometheus、告警规则、Alertmanager 与 Grafana Provisioning 预置面板；`file_sd` 目标文件原子写入共享挂载目录并随容器生命周期同步增删。后续通过 Makefile 统一封装 `build`、`vet`、`test`、`race`、`compose-up`、`drill`、`clean` 入口；GitHub Actions CI 覆盖静态检查、竞态测试、多阶段镜像体积与 SHA-256 校验及端到端回归测试。

## 配置约束与技术基线

> 下表所列数值均为**待实测验收红线**；`internal/config` 启动时强制执行静态校验，违反任一不等式即 fail-fast 退出。

| 约束类别 | 硬性数学不等式 / 准入门槛 | 默认配置基线 |
| :--- | :--- | :--- |
| **SQLite 运行基线** | `sqlite_version() >= 3.51.3`；所有连接启用 WAL + `foreign_keys = ON` + `busy_timeout >= 5000ms`；单次写事务 `< 100ms` 且严禁跨外部 I/O | `busy_timeout = 5000ms` |
| **不等式 A（排空退出链）** | `0 < max_request_duration < app_shutdown_timeout < drain_timeout < docker_stop_timeout`；Nginx worker 强制退出计时禁用，`docker_stop_timeout` 仅表示控制面发送 `SIGTERM` 后的等待上限，不得触发 Engine `SIGKILL` | `5s < 10s < 15s < 20s`；`worker_shutdown = disabled` |
| **不等式 B（观察告警链）** | `observe_duration > scrape_interval + alert_for + group_wait + safety_margin`（其中 `safety_margin = scrape_interval + eval_interval + delivery_margin`） | `60s > 5s + 15s + 5s + 25s = 50s` |
| **健康探针 / 冷却 / 采样** | `probe_single_timeout <= precheck_timeout`，且 `probe_interval * probe_success_threshold < precheck_timeout`；单容器 `RingBuffer` 内存 `<= 2 MiB` | 探针 `1s / 2s / 3次 / 30s`；`cooldown = 300s`（演练 `30~60s`）；熔断阈值 `3`；采样 `1s × 60帧` |

单元测试可为外部依赖注入接口替身（Fake/Stub），但严禁 Mock 被测对象自身，也严禁用替身冒充生产 Docker SDK 或集成验收。SQLite 驱动内嵌引擎版本、连接池每连接 PRAGMA 生效情况及上述时序参数均须在真实运行栈中实测验证。

## 契约交付状态与阶段二出口

下表是当前阶段唯一的交付物状态台账。各交付物落盘后在此填入实际文件路径与验证记录；严禁创建空文件或占位符冒充契约完成。

| 阶段二交付物 | 当前状态 | 完成判定标准 |
| :--- | :--- | :--- |
| **架构约束、范围与技术决策** | R02-R07 已由人工裁决，Superseding ADR 候选已准备；待主线受控提交 | 架构不变量与阶段一需求双向可追溯，关键未决设计完成裁决 |
| **最小 Go 模块、领域接口与状态类型** | `go.mod`/`go.sum` 与 R01 探针已在 main；领域接口与状态类型已形成候选 | 初始化最小 `go.mod`；包依赖边界与接口定义编译通过，49 对状态迁移的校验预期明确 |
| **SQLite 四表 DDL、DAO 接口与事务约定** | 已形成候选：四表 DDL、DAO 边界、CAS/锁移交约定；待主线受控提交 | SQL 迁移可正常解析与执行，表结构满足 ADR-006，服务锁、CAS 与持久化去重边界可测 |
| **REST / Webhook / CLI / 指标 / 报告契约** | 已形成候选：OpenAPI、wire 类型、事件/报告/指标 Schema；待主线受控提交 | OpenAPI/JSON Schema 与 Go 类型校验通过；错误码、四元身份标签、幂等去重及 `unavailable` 降级语义完整 |
| **配置类型与 `config.yaml` 样例** | 已形成候选：严格配置 Schema、R02/R07 规则和示例；待主线受控提交 | 默认基线与不等式 A/B/探针校验逻辑一致，非法配置有明确的拒绝断言 |
| **验证设计与阶段三实现交接** | R03 已裁决为默认全绿；S1-S13 仍 `not_executed`；写集合已按保护边界修订 | `S1～S13` 场景映射、故障注入点、未实现功能的测试组织策略及模块并行写集合全部确定 |

**当前交付边界**：
1. R01 精确依赖及证据以 `main` 的 `go.mod`/`go.sum` 和 [隔离探针](../verification/2026-11-22/r01-probe/README.md) 为准；当前实测 Engine 为 `29.10.0`/API `1.57`，历史 `29.9.3`/API `1.56` 兼容性仍未实测。生产适配器、CI 与完整业务验收尚未完成。
2. R02-R07 的产品路线已裁决，候选定义见 `contracts/` 与 ADR-020～ADR-025；候选尚未进入 main，不能视为阶段二出口完成。
3. F01 仍待完整候选审查、受控 main 提交和同步复验；S1-S13 保持 `not_executed`，不以契约检查通过替代业务验收。

**阶段二出口条件**：上表所列契约产物全部落盘且通过编译/校验，无阻碍编码的设计冲突，需求与验收场景可完整追溯，并经人工审查通过后方可进入阶段三（注：阶段二契约编译通过仅代表设计就绪，不代表业务功能已完成）。

**阶段三实现交接次序**：共享领域类型及配置、存储、接入契约须按[协议 D](../../.agents/protocols/safe-exec-and-handoff.md)经人工验收并受控提交至 `main` 后方可冻结，再按依赖关系推进适配层与核心编排。共享契约锁定后，`internal/docker`、`demo-app` 与 `deploy/` 基础设施可按互不重叠的写集合并行开发；`internal/deploy`、`internal/nginx` 与 `internal/rollback` 的编排接缝则先行串行联调确认。

## 官方技术参考与验证边界

1. **Docker Engine SDK**：[Docker Engine SDK 官方文档](https://docs.docker.com/reference/api/engine/sdk/) · [moby/client 默认版本协商说明](https://pkg.go.dev/github.com/moby/moby/client#WithAPIVersionNegotiation) · [旧路径 v28.5.2 参考](https://pkg.go.dev/github.com/docker/docker@v28.5.2%2Bincompatible/client)（未验证与本机 Engine `29.9.3` 的兼容性）。
2. **Nginx 控制与容器停止**：[Nginx 命令行参数](https://nginx.org/en/docs/switches.html) · [Nginx 信号控制文档](https://nginx.org/en/docs/control.html)（**磁盘配置、`reload` 返回值、当前处理流量的 worker 三项事实相互独立**）· [Docker container stop 文档](https://docs.docker.com/reference/cli/docker/container/stop/)（宽限期满后发送 `SIGKILL`）。零 502 承诺仅覆盖 HTTP/1.1 短连接、`keep-alive` 与有界慢请求，不外推至无限长连接。
3. **内核 OOM 与 cgroup v2**：[Linux 内核 cgroup v2 文档](https://docs.kernel.org/admin-guide/cgroup-v2.html)（区分 `memory.events` 子树汇总与 `memory.events.local` 本级计数）；`/proc/<pid>/net/tcp` 反映的是**容器网络命名空间（netns）级 socket 视图**而非单进程独占视图；环形采样不承诺固定帧数并须记录采样元信息；宿主机普通用户采样权限实测见[阶段一环境基线](stage1-scope-and-acceptance.md#环境基线)。
4. **SQLite WAL 并发**：[SQLite WAL 模式文档](https://www.sqlite.org/wal.html) · [PRAGMA busy_timeout 文档](https://sqlite.org/pragma.html#pragma_busy_timeout)（连接级设置，且底层须满足 `sqlite_version() >= 3.51.3`）。
5. **Prometheus 与 Alertmanager**：[Alertmanager Webhook 配置](https://prometheus.io/docs/alerting/latest/configuration/#webhook_config) · [histogram_quantile 函数说明](https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile)（聚合须保留 `le` 标签，零流量返回 `NaN` 时不可伪装为健康延迟）。

> 上述官方文档仅作为架构选型与机制设计依据；本项目实际运行兼容性一律以[阶段一环境基线](stage1-scope-and-acceptance.md#环境基线)及后续仓内实测证据为准。
