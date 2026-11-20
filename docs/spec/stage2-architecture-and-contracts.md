# SDLC 阶段二：架构设计与接口契约

> **交付状态**：既有架构决策和设计约束已汇集；正式 Go 接口、DDL、Schema、配置样例及验证产物尚未落盘，阶段二未完成。需求与验收场景见[阶段一](stage1-scope-and-acceptance.md)，决策理由见 [ADR 索引](../adr/README.md)。

## 系统上下文与模块职责

v1 为 Linux/cgroup v2 宿主机上的原生单实例 `deploypulsed`，通过真实 Docker Engine SDK 控制业务容器；Nginx、Prometheus、Alertmanager、Grafana 由 Compose 运行。CLI 为 HTTP 客户端；管理 API 绑定回环，Git 与告警 Webhook 按各自接入边界校验。Prometheus 用 `file_sd_configs` 直采业务容器，不能经 Nginx 混采或挂载 Docker socket。拓扑与接入不变量分别见 ADR-002、ADR-005、ADR-014。

| 模块/目录 | 职责与依赖边界 |
| :--- | :--- |
| `cmd/deploypulsed`、`internal/api` | 生命周期、根 Context、信号退出、REST/Webhook 校验与编排入口；错误和拒单语义统一。 |
| `cmd/deploypulse` | 六个 CLI 子命令的 HTTP 薄客户端；禁止直接依赖 Docker SDK、SQLite 驱动和 `internal/store`。 |
| `internal/config` | YAML/Env 配置加载、服务白名单、参数与时序校验；不反向依赖业务编排、存储、Docker 或 API。 |
| `internal/deploy` | 发布/回滚流程、7 态、服务锁、指纹验证、健康探针、重启收敛；组织下层能力。 |
| `internal/store` | 四表迁移、DAO、短事务、条件状态更新；不反向依赖编排或 API。 |
| `internal/docker` | SDK 网络管理、镜像构建/Inspect、容器启停删查、Logs/Stats/Events；不反向依赖编排或 API。 |
| `internal/nginx` | upstream 渲染、完整候选配置校验、原子替换、平滑 reload、流量核验与排空协调。 |
| `internal/observability`、`internal/rollback` | 采集、采样、报告；告警/容器事件过滤去重、冷却与熔断。具体接口及调用方向需在正式契约中冻结。 |
| `demo-app`、`deploy/`、`scripts/` | 故障标靶与多阶段镜像、四组件配置、压测和演练。构建/运行命令由后续 Makefile 与 CI 提供。 |

## 状态、一致性与失败恢复

七个状态为 `PENDING`、`BUILDING`、`PRECHECKING`、`SWITCHING`、`OBSERVING`、`SUCCEEDED`、`FAILED`。以下保留已冻结的 10 条合法边及边界语义，代码落盘后由 Go 类型、迁移守卫和测试实现；本文不复制后续函数签名。

- **入库前同步直拒（零垃圾单、不计数、不碰锁）**：参数/路径注入非法（`400`）、未注册服务（`404`/`400`）、Token/HMAC 失败（`401`/`403`）、`OPEN` 常规发版或自动回滚（`423`）、并发锁冲突（`409`）。
- **39 对非法迁移 100% 拒绝**：7 自环 + 12 终态逃逸 + 10 跨阶跳跃 + 10 向后倒退；领域白名单返回 `ErrInvalidTransition` + SQL CAS `WHERE id=? AND status=?` 校验 `RowsAffected == 1`（`S10d` 原地续观不写状态，不构成自环）。
- **通用失败规则**：`auto_rollback` 在任意失败边（`T2/T4/T6/T8/T10`）**严禁递归并直达 `OPEN`**；`manual_rollback` 失败严禁递归。

| 边 | `From -> To` | 触发条件与动作 | 常规单计数 / `stable_*` / 锁语义 |
| :---: | :--- | :--- | :--- |
| **`T1`** | `PENDING -> BUILDING` | 持锁构建镜像记 SHA-256（回滚单：定位历史稳定版 + `ImageInspect` 校验 SHA-256） | 持锁 |
| **`T2`** | `PENDING -> FAILED` | 入库后重启中断（`S10a`）或异步前置失败 | 不计入；按 `deploy_id` 释锁 |
| **`T3`** | `BUILDING -> PRECHECKING` | 指纹通过；启新槽、挂环形采样与 Events、写 `file_sd` 目标 | 持锁 |
| **`T4`** | `BUILDING -> FAILED` | 构建失败、稳定镜像缺失、SHA-256 篡改（`S11b`）或重启中断 | 不计入；清理残留并释锁 |
| **`T5`** | `PRECHECKING -> SWITCHING` | HTTP/TCP 探针连续通过阈值次（单次失败归零重计） | 持锁 |
| **`T6`** | `PRECHECKING -> FAILED` | 探针超时、容器异常退出或重启中断（`S2`/`S10a`）；仅清理本次 `deploy_id` 的新槽容器及其 `file_sd` 目标，保留承接线上流量的旧槽及其采集目标 | 不计入；旧流量 0 变动，按 `deploy_id` 释锁 |
| **`T7`** | `SWITCHING -> OBSERVING` | `nginx -t -c` → 原子替换 → `reload` → 实测流量在新槽 → 旧容器在途归零 `SIGTERM`；写 `switched_at`/`observation_deadline`、更新 `active_slot`（含 `S10c` 补排空续观） | 持续持锁至观察窗终结 |
| **`T8`** | `SWITCHING -> FAILED` | 校验/重载失败（`S12`）、`S10b` 回退、双槽皆坏（直达 `OPEN`），或 `S6` 排空超时（保旧禁 `SIGKILL` + 同步 `active_slot` + 警示无观测风险） | 计 `+1`（达阈值置 `OPEN`）；`stable_*` 不变；释锁 |
| **`T9`** | `OBSERVING -> SUCCEEDED` | 到期且无未决有效异常 | `cli`/`webhook`：推进 `stable_*` 且计数清 `0`；`auto_rollback`：不改 `stable_*` 且**不清零**；`manual_rollback`：更新 `stable_*`、不清零、维持原熔断态；释锁 |
| **`T10`** | `OBSERVING -> FAILED` | 窗内有效告警/`docker_oom`/`docker_die`；先冻结落盘报告 | 计 `+1`（冷却期照常 `+1`）。满足自动回滚条件时**单短事务**完成原单 CAS `FAILED` + 新建 `PENDING` `auto_rollback` + 改绑 `service_locks.deploy_id`；否则更新熔断态（达阈值/无稳定版则置 `OPEN`）并释锁 |

- 服务锁同时依赖进程内互斥和持久化唯一约束；释放必须匹配 `service_name` 与 `deploy_id`。自动回滚通过 T10 短事务移交锁；SQL CAS 失败必须中止，不覆盖抢先发生的状态变更。
- `ReconcileOnStartup` 用线上实测流量、Nginx 配置与容器身份三方核验；前三态只清本次残留新槽。流量仍在旧槽时恢复旧配置并清未接流新槽；已在新槽时禁止删除在线新容器，补排空后续观。观察窗未结束时重绑 `holder_instance_id` 并持续持锁，不能仅凭 TTL/PID 抢锁；双槽皆坏进入失败和 OPEN。完整场景见 ADR-012 与阶段一 S10。

## 数据与对外契约

四张核心表为 `services`、`deployments`、`service_locks`、`incident_reports`。正式 SQL DDL 尚未生成；字段与六项补列以 [ADR-006](../adr/0006-four-table-minimal-columns-and-409-lock-rejection.md) 为准，不在此再手写字段副本。状态更新、锁操作、稳定版本推进和去重需有明确事务边界，外部 I/O 不得跨数据库事务。

| 契约边界 | 已确定要求与待落盘内容 |
| :--- | :--- |
| REST 与 CLI | 六类管理操作；请求/响应、错误结构、路由、同步拒单与异步执行边界待在 OpenAPI/类型与 CLI 参数中完整定义。CLI 支持表格和 `--json`。 |
| Git Webhook | 继承 ADR-014：Secret 存在时强制 HMAC-SHA256；构建上下文、Dockerfile、分支采用静态白名单；非目标分支返回 `200/202 ignored` 且不建单，同 `(service, commit_sha)` 或重复投递事件须短窗幂等去重。事件字段、具体响应码/响应字段、错误结构、去重窗口时长与实现契约待落盘，不重新开放已冻结行为。 |
| Alertmanager 与 Docker Events | `service/deploy_id/version/slot` 强标签、`startsAt >= switched_at`、resolved/旧事件过滤，`docker_oom` 与 `docker_die` 分类；跨来源 `dedup_key` 生成和重启去重规则待落盘。 |
| Prometheus 与留证报告 | `/metrics` 覆盖宿主/容器 CPU、内存/Swap、磁盘、FD 与发布/回滚计数、熔断态；名称/标签、`file_sd` targets、采样元信息、`unavailable` 原因、`traffic_observed` 与 JSON/Markdown 同源 Schema 待落盘；`report_path` 映射双文件。 |
| 配置 | 服务与构建来源、监听/Secret、内存、探针、排空/观察/冷却、熔断、采样和采集参数进入 `config.yaml` 示例与配置类型；非法配置启动 fail-fast。 |

## 关键集成设计

- **Docker 与制品**：使用 `github.com/moby/moby/client`，保留默认 API 自动协商，锁定兼容本机 Engine `29.9.3` 的版本，禁止 `@latest`。预建自定义桥接网络；构建后以 `ImageInspect.ID` 记录真实 SHA-256，发布/回滚启动前复核，不信任可漂移 tag。SDK 和 SQLite 驱动的具体版本均须实测后选定。
- **蓝绿切流**：新槽 HTTP/TCP 预检连续达标后，用目录挂载配置，在同文件系统生成包含候选 upstream 的完整配置，真实 Nginx 内 `nginx -t -c` 通过后原子替换并平滑 reload，再核验实际业务响应。磁盘配置、reload 返回值、实际接流 worker 是三个不同事实。通过在途请求指标与旧 worker 状态确认排空后才 SIGTERM；超时保留旧容器、同步 `active_slot` 并报告无观测风险，不能等 Docker 超时 SIGKILL 后报成功。
- **采样与故障证据**：启动容器即订阅 Events 并环形采样。冻结快照/Inspect/Logs、持久化报告后才能删容器；`/proc` 不可见、瞬亡标不可用，不填零。区分 cgroup 层级和本地 OOM 计数；`/proc/<pid>/net/tcp` 是 netns socket 视图。无流量 `NaN` 不可写成健康延迟。
- **回滚与熔断**：只在观察窗内自动回滚；滞后过滤、持久化去重和冷却同时生效，冷却期仍留证计数。自动回滚失败直接 OPEN 且不递归，成功也不清失败计数；人工回滚选择历史上一合格稳定制品，OPEN 仅由人工 unlock 恢复。SUCCEEDED 窗外异常只留证打点。
- **Demo 与运行**：`/healthz`、`/api/ping`、`/metrics`（状态码计数、耗时 Histogram、在途 Gauge）；SIGINT/SIGTERM 调用 `http.Server.Shutdown(ctx)`。四种 `FAULT_MODE` 为 `probe_fail/slow/error_5xx/oom`，OOM 分配后逐页写入并突破真实内存限制。控制面用 `log/slog` JSON 日志，根 Context 支持取消与优雅退出。
- **监控与交付接缝**：Compose 需提供 Prometheus/告警规则/Alertmanager 配置和 Grafana 预置面板；targets 原子写共享目录并随对应容器增删。后续 Makefile 提供 `build/vet/test/race/compose-up/drill/clean`；GitHub Actions 覆盖静态检查、竞态测试、多阶段镜像构建、指纹校验和 E2E 回归。这些是设计与交付要求，当前尚未实现。

## 配置约束与技术验证基线

> 下列数值均为**待实测验收红线**；违反配置不等式时 `internal/config` 启动 fail-fast。

| 类别 | 硬不等式 / 指标门槛 | 默认基线 |
| :--- | :--- | :--- |
| **SQLite 基线** | `sqlite_version() >= 3.51.3`；全连接 WAL + `foreign_keys=ON` + `busy_timeout >= 5000ms`；写事务 `< 100ms` 禁跨外部 I/O | `busy_timeout=5000ms` |
| **不等式 A（排空链）** | `0 < max_request_duration < app_shutdown_timeout < drain_timeout < docker_stop_timeout` 且 `max_request_duration <= nginx_worker_shutdown_timeout <= drain_timeout` | `5s < 10s < 15s < 20s`；`worker=15s` |
| **不等式 B（观察链）** | `observe_duration > scrape_interval + alert_for + group_wait + safety_margin`（`safety_margin = scrape_interval + eval_interval + delivery_margin`） | `60s > 5+15+5+25 = 50s` |
| **探针 / 冷却 / 采样** | `probe_single_timeout <= precheck_timeout` 且 `probe_interval * probe_success_threshold < precheck_timeout`；`RingBuffer` 单容器 `<= 2 MiB` | `1s/2s/3次/30s`；`cooldown=300s`（演练 `30~60s`）；`threshold=3`；`1s×60帧` |

单测可注入依赖替身，但禁止 Mock 被测目标本身或用替身冒充生产 SDK/集成验证。SQLite 实际引擎版本、每连接 WAL/超时与并发行为须在实现时验证；时序默认值也必须经真实栈验证。

## 契约交付状态与阶段二出口

这是当前阶段唯一的产物状态表；更新时填写实际文件与验证记录，路径以代码落盘为准，当前不创建空文件来冒充契约完成。

| 交付物 | 当前状态 | 完成依据 |
| :--- | :--- | :--- |
| 架构约束、范围与技术决策 | 已有本文、阶段一规格和有效 ADR；正式契约待落实 | 不变量与需求可追溯，关键未决设计得到裁决 |
| 最小 Go 模块、接口与状态类型 | 待落盘 | 最小 `go.mod`；模块依赖与接口编译通过，49 对迁移的验证预期明确 |
| 四表 DDL、DAO 与事务约定 | 待落盘 | 迁移可解析/验证，字段/约束满足 ADR-006，锁/CAS/去重边界可测试 |
| REST/Webhook/CLI/指标/报告契约 | 待落盘 | Schema/OpenAPI/类型校验通过；错误、身份、幂等及不可用语义完整 |
| 配置类型与样例 | 待落盘 | 默认值与不等式校验一致，非法输入有明确拒绝预期 |
| 验证设计与实现交接 | 待完成 | 阶段一场景覆盖、故障注入点、未决测试策略和模块依赖确定 |

**尚需裁决**：SDK/SQLite 驱动精确版本，接口路径与错误结构、事件去重键、指标/报告 Schema、各模块签名与写集合，以及未实现行为的测试如何进入主分支。[ADR-016](../adr/0016-review-gates-and-nondestructive-recovery.md) 的标签隔离/登记方案仍为 Proposed，不自动成为要求；不能同时要求默认全量测试通过和把默认失败测试合入主分支。该策略须在阶段二出口前明确，主分支默认检查全绿，测试失败、未执行和通过分别记录。

**出口**：上述契约产物实际存在并可校验，设计无影响实现的未决冲突，需求与验收可追溯，经人工审查后进入阶段三。阶段二可编译不代表业务功能完成。

实现交接只定义依赖：先稳定共享类型、配置/存储/接入契约，再按依赖落实适配层与编排。Docker、Demo、基础设施在共享契约确定后可按不重叠写集合并行；发布、Nginx、回滚的编排接缝先串行确认。具体任务进入阶段三时再按模块依赖拆解。

## 技术依据与已知验证边界

1. **Docker SDK**：[Docker 官方 SDK 文档](https://docs.docker.com/reference/api/engine/sdk/) · [moby/client 默认协商参考](https://pkg.go.dev/github.com/moby/moby/client#WithAPIVersionNegotiation) · [旧路径 v28.5.2](https://pkg.go.dev/github.com/docker/docker@v28.5.2%2Bincompatible/client)（未验 Engine `29.9.3` 兼容）。
2. **Nginx 与排空**：[Nginx 命令行开关](https://nginx.org/en/docs/switches.html) · [Nginx 控制文档](https://nginx.org/en/docs/control.html)（**磁盘配置、`reload` 返回值、当前处理流量 worker 三事实分离**）· [Docker stop](https://docs.docker.com/reference/cli/docker/container/stop/)（宽限期后 `SIGKILL`）；零 502 仅覆盖 HTTP/1.1 短连/`keep-alive`/有界慢请求，禁外推长流。
3. **OOM 与 cgroup v2**：[内核 cgroup v2 文档](https://docs.kernel.org/admin-guide/cgroup-v2.html)（区分 `memory.events` 层级与 `.local` 本级）；`/proc/<pid>/net/tcp` 为 **netns socket 视图**非单进程独占；环形采样不承诺固定帧数或毫秒延迟且须记采样元信息；普通用户宿主采样权限见[阶段一环境基线](stage1-scope-and-acceptance.md#环境基线)。
4. **SQLite WAL**：[SQLite WAL](https://www.sqlite.org/wal.html) · [PRAGMA busy_timeout](https://sqlite.org/pragma.html#pragma_busy_timeout)（连接级设置，须验 `sqlite_version() >= 3.51.3`）。
5. **Prometheus / Alertmanager**：[Alertmanager Webhook](https://prometheus.io/docs/alerting/latest/configuration/#webhook_config) · [histogram_quantile](https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile)（保留 `le`，无流量 `NaN` 不可写成健康）。

官方链接是选型与设计依据；本项目运行兼容性以[环境基线](stage1-scope-and-acceptance.md#环境基线)和后续仓库实证为准，不把上游文档当作本项目测试结果。
