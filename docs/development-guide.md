# DeployPulse 开发指导与执行清单

> **目标仓库**：`github.com/moshe-233/DeployPulse`
> **项目定位**：面向非 K8s 单机 / 轻量容器托管场景（中小企业、边缘节点、测试预发环境）的容器化服务自动化发布与可观测回滚平台。
> **核心技术栈**：Go / Docker SDK / Nginx / Prometheus + Alertmanager + Grafana / SQLite / Python / Bash / GitHub Actions
> **上位依据与同步关系**：本地《运维开发-能力与项目补全纠偏清单.md》（与本仓库清单同步更新；若存在差异必须明确说明；个人简历材料保留在本地资料库，不纳入本仓库）。

---

## 一、工程红线与范围边界

- **明确不做（详见 [`ADR-002`](adr/0002-v1-deployment-topology-and-p0-gate.md)）**：复杂 Web 管理后台、多机分布式调度、MySQL / Redis / Kafka、用户登录与权限系统；v1 亦不做全容器化 `deploypulsed`、cgroup v1 验收、WebSocket / 无限长流无损切流、按权重灰度与同槽多副本。
- **五条工程红线（禁止降级为玩具）**：
  1. **真实 Docker Engine API**：生产路径必须通过官方 Go Docker SDK 管控镜像与容器，禁止 shell 包装 CLI 或假数据替代（单元测试允许接口替身）。
  2. **真无损蓝绿切流（零 502）**：候选完整 Nginx 配置校验（`nginx -t -c`）+ 原子替换 + `nginx -s reload` 平滑重载 + 旧容器连接排空后 `SIGTERM` 优雅退出，禁止强杀旧容器导致 502。
  3. **真 OOM 留证**：容器 OOM 退出后 `/proc/<pid>` 立即消失，必须在观察窗（建议自容器启动起）进行**环形滚动采样**，结合退出后日志、退出状态与 cgroup OOM 事件汇总留证。
  4. **防死循环与防滞后误杀**：自动回滚必须具备版本 / 时间滞后过滤、多源事件幂等去重、冷却窗口与连续失败熔断锁定（`OPEN`），熔断后仅支持人工 `unlock` 恢复。
  5. **重启不死锁**：控制面异常退出重启时必须执行启动收敛，安全清理 / 对齐非终态发布单并释放无效服务锁。

---

## 二、核心架构契约

### 1. 仓库目录结构

```text
DeployPulse/
├── cmd/
│   ├── deploypulsed/         # 控制面守护进程（API/Webhook + 状态机 + 采集 + 守护回滚）
│   └── deploypulse/          # CLI 客户端（deploy/status/history/rollback/unlock/report）
├── internal/
│   ├── config/               # YAML/Env 配置加载与校验
│   ├── store/                # SQLite 存储层（WAL 模式、建表迁移、DAO）
│   ├── docker/               # Docker Engine SDK 真实封装
│   ├── deploy/               # 7 态状态机、服务互斥锁、重启收敛、蓝绿切流、健康探针
│   ├── nginx/                # upstream 模板渲染、配置校验、原子替换与平滑 reload
│   ├── observability/        # /metrics 采集、观察窗环形采样器、留证报告生成
│   ├── rollback/             # Alertmanager Webhook & Docker OOM 监听、冷却窗口与熔断
│   └── api/                  # HTTP 控制面 REST API 与 Git Webhook
├── demo-app/                 # 可控 4 故障演示服务与多阶段瘦身 Dockerfile
├── deploy/                   # Docker Compose（Nginx、Prometheus、Alertmanager、Grafana）
├── scripts/                  # 零 502 并发压测脚本、故障演练与回归脚本
├── docs/                     # 开发指导、Append-Only ADR（docs/adr/）与原始机测实证
├── Makefile
└── .github/workflows/ci.yml
```

### 2. 7 态状态机契约

```mermaid
stateDiagram-v2
    [*] --> PENDING
    PENDING --> BUILDING: 获取服务互斥锁
    BUILDING --> PRECHECKING: 镜像构建与 SHA-256 校验通过
    PRECHECKING --> SWITCHING: 新槽位启动且探针预检通过
    SWITCHING --> OBSERVING: Nginx 校验重载 + 旧容器排空完成
    OBSERVING --> SUCCEEDED: 观察窗结束无异常
    PENDING --> FAILED: 重启中断/异步前置失败
    BUILDING --> FAILED: 构建或指纹校验失败/重启中断
    PRECHECKING --> FAILED: 探针失败/重启中断(清理新槽位)
    SWITCHING --> FAILED: 切流或排空失败(保底维持健康槽位)
    OBSERVING --> FAILED: 告警或 OOM/Die 触发(留证并自动回滚)
    SUCCEEDED --> [*]
    FAILED --> [*]
```

- **合法迁移与入库前直拒约定（[`ADR-006`](adr/0006-four-table-minimal-columns-and-409-lock-rejection.md)、[`ADR-008`](adr/0008-rollback-7-state-flow-and-no-recursive-rollback.md)）**：7×7 矩阵严格仅包含 10 条合法迁移（`T1`～`T10`）与 39 条非法拒绝（领域白名单 + SQLite CAS `WHERE id=? AND status=?` 双层守卫）；参数非法（`400`）、同服务并发锁冲突（`409`）及 `OPEN` 常规发版（`423`）均于入库前同步拒绝、不落垃圾单。
- **回滚审计约定（[`ADR-008`](adr/0008-rollback-7-state-flow-and-no-recursive-rollback.md)、[`ADR-009`](adr/0009-circuit-breaker-failure-counting-and-open-boundary.md)、[`ADR-010`](adr/0010-atomic-service-lock-handover-on-auto-rollback.md)）**：回滚动作新建独立发布单（`trigger_type = auto_rollback | manual_rollback`，`rollback_of` 指向原单 ID），完整复用 7 态线性路径无捷径（`auto_rollback` 在 `T10` 短事务中初始落盘 `PENDING` 并原子移交锁，任一阶段失败严禁递归并直达 `OPEN`）；原异常单进入 `FAILED` 并通过 `incident_reports.deploy_id` 关联留证报告，保持历史链路线性可追溯。

### 3. SQLite 4 张核心表契约（[`ADR-006`](adr/0006-four-table-minimal-columns-and-409-lock-rejection.md) 冻结终版字段边界，严守仅 4 表）

| 表名 | 字段定义 |
| :--- | :--- |
| `services` | `name`（主键）、`active_slot`（`blue`/`green`）、`stable_deploy_id`（当前稳定单 ID）、`stable_version`、`stable_image_tag`、`stable_image_sha256`、`last_rollback_at`、`consecutive_failures`、`circuit_state`（`CLOSED`/`OPEN`）、`circuit_opened_at`、`updated_at` |
| `deployments` | `id`（主键）、`service_name`、`trigger_type`（`cli`/`webhook`/`manual_rollback`/`auto_rollback`）、`version`、`image_tag`、`image_sha256`、`target_slot`、`container_id`（三方核验容器 ID）、`status`（7 态）、`error_reason`、`rollback_of`、`switched_at`（观察窗起点）、`observation_deadline`（观察窗截止）、`created_at`、`updated_at`、`finished_at` |
| `service_locks` | `service_name`（主键）、`deploy_id`、`holder_pid`、`holder_instance_id`（单次启动随机实例 ID，防 PID 重用）、`acquired_at`、`expires_at` |
| `incident_reports` | `id`（主键）、`service_name`、`deploy_id`、`trigger_source`（`alertmanager`/`docker_oom`/`docker_die`）、`dedup_key`（多源事件持久化幂等键）、`summary`、`report_path`（不含后缀基准路径，映射 `.json`/`.md` 双文件）、`created_at` |

---

## 三、阶段进度与执行清单

### 阶段总览

| 阶段 | 阶段名称 | 前置依赖 | 当前状态 |
| :--- | :--- | :--- | :--- |
| `DP-P0` | 开发环境与工具链校验 | 无 | `[x] 已通过（2026-11-20，宿主普通用户采样与诚实降级边界已验收）` |
| `DP-P1` | 架构设计与接口契约固化 | `DP-P0` | `[ ] 进行中（已建仓并冻结 ADR-001～014，DP-1.2～1.5 契约文件待落盘；P0 出口已通过）` |
| `DP-P2` | 工程脚手架、基础设施与可控 Demo 标靶 | `DP-P1` | `[ ] 待开始` |
| `DP-P3` | 核心发布引擎与无损蓝绿切流 | `DP-P2` | `[ ] 待开始` |
| `DP-P4` | 接入层实现（CLI 与 Git Webhook） | `DP-P3` | `[ ] 待开始` |
| `DP-P5` | 可观测体系、环形留证与防雪崩自动回滚 | `DP-P4` | `[ ] 待开始` |
| `DP-P6` | 单元 / 竞态测试与 4 类故障自动化演练 | `DP-P5` | `[ ] 待开始` |
| `DP-P7` | CI/CD 流水线、实测文档沉淀与开源推送 | `DP-P6` | `[ ] 待开始` |

---

### `DP-P0`：开发环境与工具链校验

**指导要点**：确认宿主机具备真实 Docker Daemon、Docker Compose 及 Linux 系统排障工具；通过 `stat -fc %T /sys/fs/cgroup` 确认 cgroup 版本（`cgroup2fs` 为 v2，`tmpfs` 为 v1），提前明确 OOM 采样路径（v2 对应 `memory.current`、`memory.max`、`memory.events`）。

- [x] `DP-0.1` 检查 `go version`（Go 1.22+）、`git`、`make` 可用。
- [x] `DP-0.2` 检查 `docker info` 与 `docker compose version`，确认当前用户可直接访问 `/var/run/docker.sock`（实测 Compose 为 `5.7.1`，兼容性待后续验证）。
- [x] `DP-0.3` 检查验证与排障工具：`python3`、`curl`、`jq`、`ss`、`lsof`、`strace`、`tcpdump`、`journalctl`（2026-11-20 补齐 `strace 7.3`、`tcpdump 4.99.7`，全部检查命令退出码为 0）。
- [x] `DP-0.4` 记录内核与 cgroup 版本（`uname -r && stat -fc %T /sys/fs/cgroup`），验证容器 `--memory` 限制生效。
- [x] **出口验收（2026-11-20）**：全部工具正常响应，宿主可正常拉起并销毁最小 Docker 容器；依据 `ADR-002` 已留存宿主 `/proc`、cgroup v2 OOM 增量、运行 UID/Capabilities 及权限降级边界证据。宿主普通用户 `CapEff=0`，同 UID 容器四项 `/proc` 可读，root 容器 FD 按 `ADR-013` 标记 `unavailable(EACCES)`。原始探针及最终复核见第五节，不宣称任意 root FD 可读或生产采样器已实现。

---

### `DP-P1`：架构设计与接口契约固化

**指导要点**：14 项核心架构决策已冻结于 [`docs/adr/README.md`](adr/README.md)（`ADR-001`～`ADR-014`）；`DP-1.2`～`DP-1.5` 须严格依据已冻结 ADR 落盘状态迁移矩阵、4 表 DDL 迁移 SQL、REST / Webhook / CLI 契约与 `config.yaml` 模板（进入 `DP-P2` 编码前仍须先通过 `DP-P0` 出口，见 [`ADR-002`](adr/0002-v1-deployment-topology-and-p0-gate.md)）。

- [x] `DP-1.1` 创建本地 `DeployPulse` 仓库与目录结构，初始化 `.gitignore` 与 `README.md` 骨架。
- [ ] `DP-1.2` 固化 7 态状态枚举与合法迁移表（拒绝非法跃迁）。
- [ ] `DP-1.3` 固化 SQLite 4 张表的 DDL 迁移 SQL。
- [ ] `DP-1.4` 固化 REST API（`deploy`/`status`/`history`/`rollback`/`unlock`/`report`）、Git Webhook、Alertmanager Webhook 与 CLI 参数契约。
- [ ] `DP-1.5` 固化 `config.yaml` 示例配置（服务定义、内存上限、探针参数、排空宽限期、观察窗时长、冷却期、熔断阈值）。
- [ ] **出口验收**：目录、状态机、表结构与接口契约清晰无歧义，无契约外多余组件。

---

### `DP-P2`：工程脚手架、基础设施与可控 Demo 标靶

**指导与避坑要点**：
- **SQLite 并发（[`ADR-004`](adr/0004-sqlite-driver-version-and-wal-baseline.md)）**：驱动实际嵌入/链接引擎须满足 `sqlite_version() >= 3.51.3`（启动与单测强断言，防 WAL-reset）；每个新连接生效 `PRAGMA journal_mode=WAL` 与 `PRAGMA busy_timeout=5000`；长耗时 I/O 禁持 DB 事务；状态更新带前置状态条件（`WHERE id=? AND status=?`）并校验 `RowsAffected == 1`。
- **Docker SDK（[`ADR-003`](adr/0003-docker-engine-go-sdk-module-path.md)）**：已显式更新契约为上游官方推荐 `github.com/moby/moby/client`（保留默认 API 版本自动协商，锁定兼容本机 Engine `29.9.3` 的精确版本，禁不受控 `@latest`）；预创建自定义桥接网络（如 `deploypulse-net`）；面向接口抽象便于单测注入替身，生产 100% 走真实 Daemon。
- **可控标靶 `demo-app`**：暴露 `/healthz`、`/api/ping`、`/metrics`（HTTP 状态码计数与耗时 Histogram）；必须捕获 `SIGINT`/`SIGTERM` 并调用 `http.Server.Shutdown(ctx)` 排空在途请求；通过 `FAULT_MODE` 注入 `probe_fail`、`slow`、`error_5xx`、`oom`（周期分配并**逐页写字节**避开延迟分配，突破 `--memory` 触发真实内核 OOMKilled）；编写多阶段瘦身 `Dockerfile` 并记录瘦身前后体积。

- [ ] `DP-2.1` 初始化 `go.mod`，实现配置加载模块与基于 `log/slog` 的结构化 JSON 日志。
- [ ] `DP-2.2` 实现 SQLite 存储层（自动迁移、WAL 模式、4 表 DAO 与带条件的状态更新）。
- [ ] `DP-2.3` 实现 Docker Engine SDK 封装（网络管理、镜像构建与 Inspect、容器启停删查、Logs、Stats、Events）。
- [ ] `DP-2.4` 实现 `demo-app`（`/healthz`、`/api/ping`、`/metrics`、`SIGTERM` 优雅退出及 4 类故障开关）。
- [ ] `DP-2.5` 编写 `demo-app` 多阶段 `Dockerfile`，实测并记录镜像瘦身前后大小。
- [ ] **出口验收**：Go 测试验证 SQLite CRUD 与真实 Docker Daemon 连通，能构建运行 `demo-app` 并手动复现全部 4 类故障。

---

### `DP-P3`：核心发布引擎与无损蓝绿切流

**指导与避坑要点**：
- **SHA-256 指纹**：构建后记录真实镜像摘要（`ImageInspect` 的 `ID`）入库，启动容器及回滚前二次比对，禁止凭可漂移 tag 直接起容器。
- **双槽位预检**：启动非活跃槽位（附带 `--memory` 上限），HTTP/TCP 探针连续通过后方才切流；失败则直接清理新槽位并置 `FAILED`，不影响旧槽位流量。
- **零 502 切流三要素**：
  1. upstream 仅写入当前健康新容器的可达地址（建议取 `deploypulse-net` 内容器 IP），不残留已停旧槽位避免 DNS 解析失败；
  2. 同文件系统渲染候选 upstream 及引用它的完整校验配置 → 在真实 Nginx 容器内执行 `nginx -t -c <candidate-full-config>` → `os.Rename` 原子替换（目录挂载，避开单文件 bind mount 旧 inode 风险）→ `nginx -s reload` 并经实际业务响应确认新 worker 已切换（**磁盘配置、`reload` 命令返回值、当前处理流量的 worker 是三个不同事实**，信号发送成功不等于切换完成）；
  3. 等待排空窗口（通过业务容器在途请求指标与 Nginx 旧 worker 状态检查归零，不隐式依赖未打通的宿主 `/proc`）后再 `ContainerStop` 发 `SIGTERM` 优雅下线，配置须满足不等式 A（[`ADR-007`](adr/0007-timing-inequalities-probe-and-zero-502-thresholds.md)）；超时仍有在途请求不得强杀并虚报成功，按 [`ADR-011`](adr/0011-drain-timeout-keep-old-container-and-active-slot.md) 保旧容器、同步 `active_slot` 为新槽、原单置 `FAILED` 并显式告警无观测风险。首版零 502 验收覆盖 HTTP 持续并发、慢请求与 `keep-alive`（计入全部非 200、连接断开与超时），无限长流 / WebSocket 等划出 v1，不得从有限压测外推。
- **启动收敛 `ReconcileOnStartup()`（[`ADR-012`](adr/0012-switching-crash-recovery-traffic-first-reconciliation.md)）**：锁定「三方核验实测线上流量归属」为第一判据——`PENDING`/`BUILDING`/`PRECHECKING` 清理残留新槽并置 `FAILED(interrupted_by_restart)`；`SWITCHING` 若流量仍在旧槽则保守回退备份并清新槽，若流量已在新槽则严禁删在线新容器，补执行残留旧容器无强杀排空后经 `T7` 续观并重绑持锁；`OBSERVING` 依健康状态与 `observation_deadline` 原地续观（重绑持锁）、收敛或回滚，严禁凭 TTL/PID 盲抢有效锁。

- [ ] `DP-3.1` 实现多阶段镜像构建器 + SHA-256 制品指纹记录与发版 / 回滚前二次校验。
- [ ] `DP-3.2` 实现服务级并发互斥锁（内存锁 + `service_locks` 主键约束），拒绝同服务并发发版。
- [ ] `DP-3.3` 实现 7 态状态机编排引擎，完整落盘状态转换与错误原因。
- [ ] `DP-3.4` 实现 HTTP/TCP 健康探针预检器，预检失败安全清理新槽位。
- [ ] `DP-3.5` 实现 Nginx upstream 渲染、完整配置 `nginx -t` 校验、原子替换、`nginx -s reload` 与旧容器连接排空下线。
- [ ] `DP-3.6` 实现一键回滚流水线（定位上一稳定制品 + SHA-256 校验 + 拉起回切 + 排空异常槽位）。
- [ ] `DP-3.7` 实现控制面启动收敛 `ReconcileOnStartup()`，崩溃重启后自动收敛状态并安全释放僵尸锁。
- [ ] **出口验收**：连续验证 `blue -> green -> blue` 与回滚；发版中途 `kill -9` 强杀控制面再重启，确认状态自动收敛、锁释放且可继续发版。

---

### `DP-P4`：接入层实现（CLI 与 Git Webhook）

**指导要点（[`ADR-014`](adr/0014-control-plane-minimal-access-and-build-allowlist.md)）**：控制面管理 REST API 默认仅绑 `127.0.0.1`（可选单一静态 Bearer Token，绝无账号/RBAC），`POST /webhook/git` 配置 Secret 时强制 HMAC-SHA256 验签，构建上下文、Dockerfile 与允许分支全量静态声明于 `config.yaml` 白名单；`deploypulsed` 通过根 `context.Context` 捕获 `SIGINT`/`SIGTERM` 优雅退出；CLI 为纯 HTTP 薄客户端，支持表格与 `--json` 输出。

- [ ] `DP-4.1` 实现控制面 HTTP Server：REST API（`deploy`/`status`/`history`/`rollback`/`unlock`/`report`）与 `POST /webhook/git`。
- [ ] `DP-4.2` 实现 `deploypulsed` 信号捕获与 Context 优雅退出。
- [ ] `DP-4.3` 实现 `deploypulse` CLI 子命令（`deploy`、`status`、`history`、`rollback`、`unlock`、`report`）。
- [ ] **出口验收**：分别通过 CLI 与 `curl` 模拟 Git Webhook 完成发版、状态查询、历史查看与一键回滚。

---

### `DP-P5`：可观测体系、环形留证与防雪崩自动回滚

**指导与避坑要点**：
- **指标与编排（[`ADR-005`](adr/0005-prometheus-file-sd-service-discovery.md)）**：控制面 `/metrics` 暴露宿主机 / 容器体征（CPU、内存 / Swap、磁盘、FD）与平台指标（发布 / 回滚计数、熔断态）；Prometheus 通过 **`file_sd_configs`**（控制面原子写共享目录 JSON targets，禁挂 `docker.sock`、禁经 Nginx 混采）直抓各业务容器并附带 `service`/`deploy_id`/`version`/`slot`；`deploy/docker-compose.yml` 编排 `Nginx + Prometheus + Alertmanager + Grafana`。
- **观察窗环形采样**：泛型并发安全 `RingBuffer[Snapshot]`（默认保留最近 60s、每秒 1 帧、单容器 `<= 2 MiB`）；新容器启动即开启采样 `/proc/<pid>/status`（VmRSS、Threads）、`/proc/<pid>/fd`、cgroup 内存及 `memory.events`/`memory.events.local`（由 `/proc/<pid>/cgroup` 动态解析，兼容 v2/v1）、容器网络命名空间 socket 状态（`/proc/<pid>/net/tcp` 或 `nsenter` + `ss`；需明确 **`/proc/<pid>/net/tcp` 为该网络命名空间（netns）的 socket 视图，而非某进程独占连接列表**）。环形采样不承诺每次内核 OOM 均有固定帧数或毫秒级延迟，须如实记录采样频率、最后采样时间、缺失原因与事件到达时间；宿主 PID 不可见或容器瞬亡丢帧时必须显式标记 `unavailable`，禁止填零伪造。
- **双通道监听与留证（[`ADR-013`](adr/0013-post-observing-incident-scope-and-immutable-succeeded.md)）**：通道 A 接收 `POST /webhook/alertmanager`（5xx / P99 告警）；通道 B 提前订阅 Docker Container `oom` / `die` Events（非 OOM 意外死亡归类 `docker_die`，严禁仅凭退出码 `137` 误标 `docker_oom`）。触发时先冻结环形帧 + 拉取退前 200 行日志 + `ContainerInspect`（`OOMKilled` 为主证据）+ cgroup OOM 事件，再清理容器；输出同源 JSON + Markdown 报告落盘入库。v1 自动回滚仅作用于 `OBSERVING` 观察窗内，窗外异常严守 `SUCCEEDED` 终态不可变，仅完整留证与打点。
- **防雪崩（[`ADR-008`](adr/0008-rollback-7-state-flow-and-no-recursive-rollback.md)、[`ADR-009`](adr/0009-circuit-breaker-failure-counting-and-open-boundary.md)、[`ADR-010`](adr/0010-atomic-service-lock-handover-on-auto-rollback.md)）**：逐条校验告警 `status`、标签（`service` / `deploy_id` / `version` / `slot`）、`startsAt >= switched_at` 与 `fingerprint`，持久化 `dedup_key` 去重；冷却期内只抑回滚不抑留证且照常 `+1` 计数；`T10` 单短事务原子移交锁至新建 `PENDING` 的 `auto_rollback` 单；`auto_rollback` 任一阶段失败禁递归直达 `OPEN`；`OPEN` 拒绝常规发版与自动回滚（`423`），允许人工 `manual_rollback` 紧急止血但维持 `OPEN` 直至人工 `deploypulse unlock <service>` 解锁。

- [ ] `DP-5.1` 实现 Go `/metrics` 采集模块（宿主机 / 容器体征 + 平台状态指标）。
- [ ] `DP-5.2` 编写 `deploy/docker-compose.yml`、`prometheus.yml`、`alerts.yml`、`alertmanager.yml` 与 Grafana 预置面板。
- [ ] `DP-5.3` 实现并发安全的观察窗环形采样守护（周期采集 `/proc`、FD、cgroup、socket 快照）。
- [ ] `DP-5.4` 实现 Alertmanager Webhook（含版本 / 时间滞后过滤与去重）及 Docker `oom` / `die` Events 双通道监听。
- [ ] `DP-5.5` 实现故障留证报告生成器（汇总环形快照、容器日志、OOM 状态与 cgroup 事件，输出 JSON + Markdown 并入库）。
- [ ] `DP-5.6` 实现冷却窗口、连续失败熔断锁定与 `unlock` 人工恢复。
- [ ] **出口验收**：Grafana 展示真实监控指标；注入 OOM 后自动生成含崩溃前 `/proc` & socket 时间线和 `OOMKilled=true` 的留证报告，并自动回滚至上一稳定版。

---

### `DP-P6`：单元 / 竞态测试与 4 类故障自动化演练

- [ ] `DP-6.1` 补齐核心单元测试（7 态状态机、并发互斥锁、重启收敛、SHA-256 校验、Ring Buffer 并发读写、冷却与熔断状态机）。
- [ ] `DP-6.2` 执行 `go vet ./...` 与 `go test -v -race ./...`，确保 0 告警、0 竞态。
- [ ] `DP-6.3` 编写并发压测脚本 `scripts/bench_zero_502.py`，在持续并发请求下执行蓝绿切换，验证非 200（502 / 503 / 断连 / 超时）响应数为 **0**。
- [ ] `DP-6.4` 编写端到端演练脚本 `scripts/e2e_drill.sh`，自动验收 6 大场景：
  - [ ] 场景 1：启动探针失败 → 预检拦截不切流，旧服务无中断；
  - [ ] 场景 2：接口慢响应 → Prometheus P99 告警 → 留证 + 自动回滚；
  - [ ] 场景 3：5xx 异常 → Prometheus 5xx 告警 → 留证 + 自动回滚；
  - [ ] 场景 4：容器 OOM → 环形快照留证 + Docker OOM 捕获 → 自动回滚；
  - [ ] 场景 5：冷却期抑制 + 连续 3 次失败熔断锁定 `OPEN` + `unlock` 恢复；
  - [ ] 场景 6：发版中途 `kill -9` 控制面重启 → 状态自动收敛不死锁。
- [ ] **出口验收**：压测与 6 大演练场景全部自动跑通，留存真实终端输出与留证报告样本。

---

### `DP-P7`：CI/CD 流水线、实测文档沉淀与开源交付

- [ ] `DP-7.1` 完善 `Makefile`（`build`、`vet`、`test`、`race`、`compose-up`、`drill`、`clean`）。
- [ ] `DP-7.2` 编写 `.github/workflows/ci.yml`（集成 `go vet`、`go test -race`、多阶段镜像构建、SHA-256 校验与端到端回归），确认 Actions 绿灯。
- [ ] `DP-7.3` 完善 `README.md`（架构图、状态机、关键权衡、一键复现步骤及真实实测数据：镜像瘦身对比、零 502 压测、OOM 留证摘录，严禁编造）。
- [ ] `DP-7.4` 推送公开代码至 `github.com/moshe-233/DeployPulse`。
- [ ] **出口验收**：全新 clone 仓库按 README 一键可复现，GitHub Actions 全绿。

---

## 四、首轮技术调研结论与阶段一已冻结架构决策（ADR-001～ADR-014）

> **阶段一收口状态（2026-11-20）**：2026-11-19 首轮调研暴露的全部待决项与阶段一定界议题（`Q01`～`Q14`）已由人工逐条拍板，并全部冻结为 Append-Only 架构决策记录（总索引见 **[`docs/adr/README.md`](adr/README.md)**）。**注意**：ADR 冻结不代表 `DP-1.2`～`DP-1.5` 契约文件已落盘，也不代表 `DP-P0` 出口或任何后续压测指标已通过实测。

### 1. 调研风险与对应已冻结 ADR 映射

| 主题 | 调研事实与风险（含上游官方文档溯源） | 已冻结架构决策（Append-Only ADR） |
| :--- | :--- | :--- |
| **基线治理与部署形态** | `deploypulsed` 需读取宿主 `/proc` 与 cgroup；能连 Docker Daemon 不等于能做宿主采样；原始 P0 机测证据须永久可审计且与外部《纠偏清单》双同步。 | [`ADR-001`](adr/0001-baseline-evidence-and-checklist-sync.md)（基线干净 + 4 份原始实证保留 + 双清单同步）；[`ADR-002`](adr/0002-v1-deployment-topology-and-p0-gate.md)（冻结 v1 为宿主机原生 `deploypulsed` + Compose 四组件、`NG-A1~A6` / `NG-V1~V9` 与进 `DP-P2` 前强过 `DP-P0` 门禁）。 |
| **Docker SDK 路径** | 原契约指定 `github.com/docker/docker/client` + `WithAPIVersionNegotiation()`；当前 [Docker 官方 SDK 文档](https://docs.docker.com/reference/api/engine/sdk/) 推荐 `github.com/moby/moby/client`，[新客户端参考](https://pkg.go.dev/github.com/moby/moby/client#WithAPIVersionNegotiation) 说明新版默认协商、原选项为 deprecated no-op；[旧路径 v28.5.2 的文档](https://pkg.go.dev/github.com/docker/docker@v28.5.2%2Bincompatible/client) 仍展示旧接口但未验证与本机 Engine `29.9.3`（API `1.56` / 最低 `1.40`）兼容性。 | [`ADR-003`](adr/0003-docker-engine-go-sdk-module-path.md)（显式更新契约采用 `github.com/moby/moby/client`、保留默认自动协商、锁定兼容版本禁 `@latest`，`DP-2.3` 实测验收）。 |
| **Nginx 校验、排空与切流门槛** | [Nginx 命令行文档](https://nginx.org/en/docs/switches.html) 说明普通 `nginx -t` 仅校验正式配置引用的文件；单文件 bind mount 存在 rename 后旧 inode 风险；[Nginx 控制文档](https://nginx.org/en/docs/control.html) 描述旧 worker 继续处理旧客户端——**磁盘配置、`reload` 命令返回值、当前处理流量的 worker 是三个不同事实**；[Docker stop 文档](https://docs.docker.com/reference/cli/docker/container/stop/) 说明宽限期结束会 `SIGKILL`。 | [`ADR-007`](adr/0007-timing-inequalities-probe-and-zero-502-thresholds.md)（冻结排空链不等式 A、探针门槛与零 502 In/Out-of-Scope 流量及压测门槛）；[`ADR-011`](adr/0011-drain-timeout-keep-old-container-and-active-slot.md)（`S6` 排空超时保旧不强杀、同步 `active_slot` 为新槽、显式告警无观测风险）。 |
| **OOM 采样、发现与作用域** | [内核 cgroup v2 文档](https://docs.kernel.org/admin-guide/cgroup-v2.html) 定义 `memory.current`、`memory.max`、`memory.events`（层级计数）与 `memory.events.local`（本级计数）；本机为 cgroup v2 + `systemd` 驱动；`/proc/<pid>/net/tcp` 为**网络命名空间（netns）socket 视图**，非某进程独占连接列表；环形采样不保证固定帧数或毫秒级延迟；`OOMKilled=true` 为主证据，退出码 `137` 单独不足以判定 OOM；容器退出后 cgroup 可能消失。 | [`ADR-005`](adr/0005-prometheus-file-sd-service-discovery.md)（Prometheus `file_sd_configs` 原子直采禁混采禁挂 `docker.sock`）；[`ADR-013`](adr/0013-post-observing-incident-scope-and-immutable-succeeded.md)（启动即采、区分 `docker_oom`/`docker_die`、`/proc` 不可见标 `unavailable` 禁填零、v1 自动回滚限 `OBSERVING` 窗内、`SUCCEEDED` 终态不可变）。 |
| **SQLite、4 表扩展与重启一致性** | 参考 [SQLite WAL](https://www.sqlite.org/wal.html) 与 [PRAGMA busy_timeout](https://sqlite.org/pragma.html#pragma_busy_timeout)：`busy_timeout` 为连接级设置；部分旧版 SQLite 存在 WAL-reset 问题（`3.51.3` 及回补版修复）；原 4 表缺观察窗起点、容器三方核验、稳定单指针、去重键与实例 ID；PID / TTL 单独不足以安全抢锁。 | [`ADR-004`](adr/0004-sqlite-driver-version-and-wal-baseline.md)（`sqlite_version() >= 3.51.3` 强断言 + 全连接 PRAGMA + 短事务 CAS）；[`ADR-006`](adr/0006-four-table-minimal-columns-and-409-lock-rejection.md)（4 表 6 项最小补列 + `docker_die` + 锁冲突入库前直拒 `409`）；[`ADR-012`](adr/0012-switching-crash-recovery-traffic-first-reconciliation.md)（三方核验实测线上流量归属优先、`S10c`/`S10d` 续观重绑持续持锁）。 |
| **回滚、防雪崩与接入安全面** | 人工回滚刚成功的稳定版需从历史选上一合格制品；[Alertmanager Webhook](https://prometheus.io/docs/alerting/latest/configuration/#webhook_config) 提供 `status`/`labels`/`startsAt`/`fingerprint`，仅时间过滤不足以隔离窗口旧样本；[Prometheus 查询函数](https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) 要求保留 `le` 标签；无流量 `NaN` 不可写成健康。 | [`ADR-007`](adr/0007-timing-inequalities-probe-and-zero-502-thresholds.md)（自洽观察链不等式 B：`safety_margin=25s`，`60s > 50s`）；[`ADR-008`](adr/0008-rollback-7-state-flow-and-no-recursive-rollback.md)（7 态无捷径、`auto_rollback` 任一阶段失败直达 `OPEN`）；[`ADR-009`](adr/0009-circuit-breaker-failure-counting-and-open-boundary.md)（全路径失败计数、`T9` 按 `trigger_type` 分支、`OPEN` 放行应急 `manual_rollback`）；[`ADR-010`](adr/0010-atomic-service-lock-handover-on-auto-rollback.md)（`T10` 锁原子移交）；[`ADR-014`](adr/0014-control-plane-minimal-access-and-build-allowlist.md)（`127.0.0.1` 最小访问面与构建静态白名单）。 |

### 2. 阶段一定界验收基线摘要（直通 `DP-P1` 契约与 `DP-P6` 回归测试）

- **范围与 Non-Goals**：架构硬红线 `NG-A1`～`NG-A6` + 首版平台/协议边界 `NG-V1`～`NG-V9`（详见 `ADR-002`）。
- **状态机与 I/O 定界**：覆盖 CLI（6 子命令）、管理 REST API、`POST /webhook/git`、`POST /webhook/alertmanager`、Docker Events、Prometheus 指标与同源 JSON+MD 留证报告 7 大边界；7×7 矩阵严格为 10 条合法迁移（`T1`～`T10`）+ 39 条非法拒绝（详见 `ADR-006`、`ADR-008`～`ADR-010`、`ADR-014`）。
- **可证伪验收场景矩阵（`S1`～`S12`，全部为待实测验收红线）**：涵盖正常零 502 蓝绿切流（`S1`）、探针预检拦截（`S2`）、P99/5xx 告警回滚（`S3`/`S4`）、真 OOM 与非 OOM `docker_die` 留证（`S5a`/`S5b`）、排空超时保旧（`S6`）、无流量 `NaN`/滞后过滤/多源去重（`S7a`～`S7c`）、`/proc` 不可见或瞬亡诚实降级（`S8a`/`S8b`）、冷却计数/熔断 `OPEN`/无稳定版/人工回滚/禁递归回滚（`S9a`～`S9f`）、4 断点 `kill -9` 重启收敛与禁盲抢锁（`S10a`～`S10e` + 双槽皆坏）、并发 `409` 与 SHA-256 篡改拦截（`S11a`/`S11b`）及 Nginx 损坏候选配置拦截（`S12`）。

---

## 五、环境核验与实测记录（DP-P0）

**核验日期**：初测 2026-11-19，宿主补测 2026-11-20（Asia/Shanghai） · **当前结论**：**DP-P0 出口已通过**（缺失工具已补齐；宿主采样及权限降级边界已实测）。以下第 1～4 小节保留 2026-11-19 历史事实，第 5 小节记录最新补测，历史失败不覆盖删除。

### 1. 工具链与宿主机实测结果

| 清单项 | 实测结果 | 判定 |
| :--- | :--- | :--- |
| `DP-0.1` | Go `1.27.4-X:nodwarf5` (linux/amd64) · Git `2.56.1` · GNU Make `4.4.1` | 通过 |
| `DP-0.2` | 直连 `unix:///var/run/docker.sock` 成功；Docker Engine `29.9.3`（API `1.56`，最低 `1.40`，`systemd` 驱动，`Module: github.com/moby/moby/v2`，`containerd v2.4.2`，`runc 1.5.3`）；Docker Compose `5.7.1` | 通过（Compose 非 2.x，兼容性待后续栈验证） |
| `DP-0.3` | Python `3.14.10` · curl `8.23.0` · jq `1.8.2` · ss `iproute2-7.3.0` · lsof `4.99.7` · journalctl `systemd 262`；**`strace`、`tcpdump` 缺失** | 未通过 |
| `DP-0.4` | 内核 `7.3.4-1-cachyos` · `/sys/fs/cgroup` 为 `cgroup2fs`（v2）· `MemoryLimit=true`、`SwapLimit=true` · 32 MiB 限制实测触发真实 OOM | 通过 |

### 2. 真实容器与内存限制验证

- **测试镜像**：`busybox:1.37.0`（digest `sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec`）。
- **容器约束**：`--memory 32m --memory-swap 32m --cpus 0.5 --pids-limit 32 --network none --read-only --cap-drop ALL`。
- **最小容器验证**：成功输出 `DEPLOYPULSE_P0_OK`、`memory.max=33554432`、`memory.swap.max=0`，自动销毁通过。
- **OOM 限制验证**：容器内运行 BusyBox `awk` 持续分配字符串，真实 `docker inspect` 终态为 `Status=exited`、`OOMKilled=true`、`ExitCode=137`。所有带 `deploypulse.purpose=p0-preflight` 标签的临时测试容器已清理，镜像保留在本地缓存。（该一次性 Docker CLI 探针仅用于 P0 环境检查，不构成 `DP-2.3` SDK 封装或 `DP-2.4` Demo 实现。）

### 3. 已知失败与未验证边界

- **宿主 `/proc/<pid>` 访问受阻**：2026-11-19 两次探测分别针对 `docker inspect` 返回的宿主 PID `147425`（见 `container-probe-initial.json`）与 `147892`（见 `container-probe.json`），读取 `/proc/<pid>/{status,fd,net/tcp,cgroup}` 均返回 `ENOENT`（`memory_samples: []`，原因疑似执行隔离 / PID 命名空间差异，待宿主侧对照确认）。后续必须在真实控制面运行环境解决并验证宿主采样，禁止以假快照替代。
- **未验证边界**：本轮未验证宿主 cgroup 路径与 OOM 后 `memory.events` 增量、崩溃前 `/proc` & socket 时间线（因此 `DP-5.3` / `DP-5.5` 未通过）、**普通用户宿主采样权限**、cgroup v1、Go Docker SDK、Nginx 蓝绿切流、SQLite 并发、完整监控栈与 CI 流水线。
- **远端仓库状态**：`github.com/moshe-233/DeployPulse` 只读查询返回 `404`（仅表示当前连接未找到或无权访问该地址，不能据此绝对断言远端不存在）；当前仅完成本地独立仓库初始化（默认分支 `main`），未配置未经验证的远端、未公开推送（属于 `DP-P7`）。

### 4. 原始机测证据（2026-11-19）

- [工具命令与输出](verification/2026-11-19/environment.json)
- [初次 `/proc` 不可见的探测](verification/2026-11-19/container-probe-initial.json)
- [内存限制与 OOM 完整结果](verification/2026-11-19/container-probe.json)
- [一次性检查源程序](verification/2026-11-19/container_probe.py)（保留用于解释实测过程，不作为生产控制面或已完成通用预检脚本）

### 5. 宿主权限与 OOM 补测（2026-11-20，第一阶段前置收尾）

**本轮范围**：完成既定 `DP-P0` 环境前置核验和文档同步；`SDLC` 阶段一的范围/ADR 冻结成果保持不变。`DP-1.2`～`DP-1.5` 正式契约留在后续详细设计工作，尚未进入 `DP-P2` 编码。

- **执行上下文已区分**：本轮宿主探针以 UID/GID `1000`、`CapEff=0` 运行，PID namespace 为 `pid:[4026531836]`；沙盒进程的 PID namespace 为 `pid:[4026533113]`。真实宿主可以读取 Docker 返回的 PID，不能再将历史沙盒 `ENOENT` 推断成宿主 `/proc` 全部不可读。上述 namespace 数字仅是本次观测值。
- **工具链复核**：已有工具、Docker Engine `29.9.3` / API `1.56`、Compose `5.7.1` 均正常响应；本轮初次探针仍记录 `strace`、`tcpdump` 缺失。用户随后在本机完成安装，最终宿主复核确认 `strace 7.3`（包 `7.3-1`）、`tcpdump 4.99.7`（包 `4.99.7-2.1`），全部工具命令退出码为 0。最终结果追加至 `environment-final.json`，不覆盖初次缺失记录；代理未获取密码或修改 sudo 策略。
- **宿主权限矩阵**（普通用户观测，未授予新增 Linux Capabilities）：

  | 容器进程身份 | `/proc/<pid>/status` | `fd` | `net/tcp` | `cgroup` | cgroup v2 内存与事件计数 |
  | :--- | :--- | :--- | :--- | :--- | :--- |
  | root（`0:0`） | 可读 | `unavailable`，`EACCES` | 可读 | 可读 | 可读 |
  | 同 UID（`1000:1000`） | 可读 | 可读 | 可读 | 可读 | 可读 |

- **真实 OOM 与清理**：两组各采得 490 帧 `memory_samples`；均记录 Docker `oom` / `die` Events、最终 `OOMKilled=true` / `ExitCode=137`，且 `memory.events` 与 `memory.events.local` 的 `oom_kill` 均从 `0` 增至 `1`。两组最小容器启动/销毁与临时资源清理均通过。不可读 FD 与退出后的 `/proc` 明确记录 `unavailable` 和 errno，不填零。
- **探针边界**：使用固定 digest 的 BusyBox，在 32 MiB / 禁 Swap / 无网络 / 只读根文件系统 / 全部丢弃容器 capabilities 的约束下触发真实 OOM。分配内存的子进程被内核杀死后，轻量父 shell 保留 2 秒以捕获 cgroup 事件，再以该子进程退出码退出；本结果不证明 PID 1 瞬亡时同样能采到末帧。10 ms 为请求采样间隔，490 帧仅为本次结果，不能外推固定频率或延迟保证。
- **P0 实测运行权限基线**：宿主普通用户 UID `1000`、已有 Docker socket 访问权限、`CapEff=0`，不额外授予 Linux Capabilities；同 UID 容器的四项 `/proc` 可完整读取。root 容器的 FD 按 `ADR-013` 记为 `unavailable(EACCES)`，不会阻断已验证的 status / netns socket / cgroup 采样，也不宣称 root FD 可读。此处明确的是本机 P0 可行运行与降级边界，不新增“只支持同 UID 容器”的产品限制。若以后要求读取任意 root 容器 FD，须另行实测最小权限，不能借本次结果默认授予权限；额外 capabilities / `nsenter` 均未验收。
- **阶段边界**：一次性 Docker CLI 探针不构成生产 Docker SDK、Demo、环形采样器或 `DP-P5` / `DP-P6` 验收；Compose 四组件兼容性、无损切流、SQLite 并发与 CI 均仍待对应阶段验证。
- **清单双同步**：外部《运维开发-能力与项目补全纠偏清单.md》新增本轮阶段状态和证据指针；其功能总表仍全部未完成，与仓库细分进度粒度不同，不代表功能验收差异。

**原始补测证据（只增不删）**：

- [普通用户观测 root 容器](verification/2026-11-20/host-root-container.json)
- [普通用户观测同 UID 容器](verification/2026-11-20/host-uid-aligned-container.json)
- [本轮一次性宿主探针源码](verification/2026-11-20/host_probe.py)（拒绝覆盖同名证据文件；每次复测需使用新输出文件名）
- [安装后工具、资源清理与 P0 出口最终复核](verification/2026-11-20/environment-final.json)
- [本轮最终复核源程序](verification/2026-11-20/environment_verify.py)（保留用于解释验收过程，重新运行须使用新输出路径）

**第一阶段前置收尾检查**：

- [x] `ADR-001`～`ADR-014` 已冻结，本轮未改动任何已采纳 ADR。
- [x] 2026-11-19 的 4 份原始机测证据与初始提交 `438dc1e` 一致；新增 2026-11-20 实测证据。
- [x] 真实宿主普通用户 / root 容器与同 UID 容器的访问边界、cgroup OOM 增量已留证，测试容器已清理。
- [x] 安装并验证 `strace -V`、`tcpdump --version` 退出码均为 0。
- [x] 明确本机普通用户、零新增 capability 的采样基线；root FD / 退出后 `/proc` 按 `ADR-013` 诚实降级。
- [x] 全部工具补齐后复核 `DP-P0` 出口，最终证据 `p0_gate_pass=true`。
- [x] 仓库与外部清单已同步，第二阶段详细设计尚未开始。

**提交后检查**：本次收尾提交须包含以上实测证据与状态更新，随后执行 `git status --porcelain` 核验干净 Git 基线；最终提交号与检查结果以本轮交付记录为准。
