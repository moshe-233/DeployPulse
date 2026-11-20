# DeployPulse 开发指导与执行清单

> **目标仓库**：`github.com/moshe-233/DeployPulse`
> **项目定位**：面向非 K8s 单机 / 轻量容器托管场景（中小企业、边缘节点、测试预发环境）的容器化服务自动化发布与可观测回滚平台。
> **核心技术栈**：Go / Docker SDK / Nginx / Prometheus + Alertmanager + Grafana / SQLite / Python / Bash / GitHub Actions
> **上位依据与同步关系**：本地《运维开发-能力与项目补全纠偏清单.md》（与本仓库清单同步更新；若存在差异必须明确说明；个人简历材料保留在本地资料库，不纳入本仓库）。

---

## 一、工程红线与范围边界

- **明确不做**：复杂 Web 管理后台、多机分布式调度、MySQL / Redis / Kafka、用户登录与权限系统。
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
    PENDING --> FAILED: 锁冲突/参数错误/重启中断
    BUILDING --> FAILED: 构建或指纹校验失败/重启中断
    PRECHECKING --> FAILED: 探针失败/重启中断(清理新槽位)
    SWITCHING --> FAILED: 切流失败(保底维持旧槽位)
    OBSERVING --> FAILED: 告警或 OOM 触发(生成留证并自动回滚)
    SUCCEEDED --> [*]
    FAILED --> [*]
```

- **回滚审计约定**：回滚动作新建一条独立发布单（`trigger_type = auto_rollback | manual_rollback`，`rollback_of` 指向原异常单 ID），原异常单进入 `FAILED` 并通过 `incident_reports.deploy_id` 关联留证报告，保持历史链路线性可追溯。

### 3. SQLite 4 张核心表契约

| 表名 | 字段定义 |
| :--- | :--- |
| `services` | `name`（主键）、`active_slot`（`blue`/`green`）、`stable_version`、`stable_image_tag`、`stable_image_sha256`、`last_rollback_at`、`consecutive_failures`、`circuit_state`（`CLOSED`/`OPEN`）、`circuit_opened_at`、`updated_at` |
| `deployments` | `id`（主键）、`service_name`、`trigger_type`（`cli`/`webhook`/`manual_rollback`/`auto_rollback`）、`version`、`image_tag`、`image_sha256`、`target_slot`、`status`（7 态）、`error_reason`、`rollback_of`、`created_at`、`updated_at`、`finished_at` |
| `service_locks` | `service_name`（主键）、`deploy_id`、`holder_pid`、`acquired_at`、`expires_at` |
| `incident_reports` | `id`（主键）、`service_name`、`deploy_id`、`trigger_source`（`alertmanager`/`docker_oom`）、`summary`、`report_path`、`created_at` |

---

## 三、阶段进度与执行清单

### 阶段总览

| 阶段 | 阶段名称 | 前置依赖 | 当前状态 |
| :--- | :--- | :--- | :--- |
| `DP-P0` | 开发环境与工具链校验 | 无 | `[ ] 进行中（缺 strace / tcpdump）` |
| `DP-P1` | 架构设计与接口契约固化 | `DP-P0` | `[ ] 已建仓，契约待固化（P0 出口未通过）` |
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
- [ ] `DP-0.3` 检查验证与排障工具：`python3`、`curl`、`jq`、`ss`、`lsof`、`strace`、`tcpdump`、`journalctl`（当前缺 `strace`、`tcpdump`）。
- [x] `DP-0.4` 记录内核与 cgroup 版本（`uname -r && stat -fc %T /sys/fs/cgroup`），验证容器 `--memory` 限制生效。
- [ ] **出口验收**：上述工具全部正常响应，且宿主机可正常拉起并销毁最小 Docker 容器。

---

### `DP-P1`：架构设计与接口契约固化

**指导要点**：固化目录、状态迁移矩阵、4 表 DDL、REST / Webhook / CLI 契约与 `config.yaml` 模板，并同步落定第四节列出的调研待决项（观察窗时间语义、重启交叉核验、排空超时边界与告警身份）。

- [x] `DP-1.1` 创建本地 `DeployPulse` 仓库与目录结构，初始化 `.gitignore` 与 `README.md` 骨架。
- [ ] `DP-1.2` 固化 7 态状态枚举与合法迁移表（拒绝非法跃迁）。
- [ ] `DP-1.3` 固化 SQLite 4 张表的 DDL 迁移 SQL。
- [ ] `DP-1.4` 固化 REST API（`deploy`/`status`/`history`/`rollback`/`unlock`/`report`）、Git Webhook、Alertmanager Webhook 与 CLI 参数契约。
- [ ] `DP-1.5` 固化 `config.yaml` 示例配置（服务定义、内存上限、探针参数、排空宽限期、观察窗时长、冷却期、熔断阈值）。
- [ ] **出口验收**：目录、状态机、表结构与接口契约清晰无歧义，无契约外多余组件。

---

### `DP-P2`：工程脚手架、基础设施与可控 Demo 标靶

**指导与避坑要点**：
- **SQLite 并发**：每个新连接生效 `PRAGMA journal_mode=WAL` 与 `PRAGMA busy_timeout=5000`；状态更新带前置状态条件（`WHERE id=? AND status=?`）并校验 `RowsAffected == 1`。
- **Docker SDK**：按契约使用 `github.com/docker/docker/client` 并带 `client.WithAPIVersionNegotiation()`（见第四节路径差异说明）；预创建自定义桥接网络（如 `deploypulse-net`）；面向接口抽象便于单测注入替身，生产 100% 走真实 Daemon。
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
  3. 等待排空窗口（检查旧连接归零或达到 `drain_timeout`）后再 `ContainerStop` 发 `SIGTERM` 优雅下线；超时仍有在途请求不得强杀并虚报零错误成功。首版零 502 验收覆盖 HTTP 持续并发、慢请求与 `keep-alive`（计入全部非 200、连接断开与超时），无限长流 / WebSocket 等须另行明确，不得从有限压测外推。
- **启动收敛 `ReconcileOnStartup()`**：扫描所有非终态单——`PENDING`/`BUILDING`/`PRECHECKING` 清理残留新槽位并置 `FAILED(interrupted_by_restart)`；`SWITCHING` 遵循 Nginx 三事实分离原则，对照磁盘配置、容器状态与**实际流量验证**恢复健康指向并同步 `active_slot`（不可仅读磁盘文件断言已生效）；`OBSERVING` 依健康状态与剩余观察期续观、收敛或回滚，确认旧流程结束后释放锁。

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

**指导要点**：控制面暴露 REST API 与 `POST /webhook/git`（解析 Push 分支与 Commit SHA，支持可选 HMAC-SHA256 验签）；`deploypulsed` 通过根 `context.Context` 捕获 `SIGINT`/`SIGTERM` 优雅退出；CLI 支持表格与 `--json` 输出。

- [ ] `DP-4.1` 实现控制面 HTTP Server：REST API（`deploy`/`status`/`history`/`rollback`/`unlock`/`report`）与 `POST /webhook/git`。
- [ ] `DP-4.2` 实现 `deploypulsed` 信号捕获与 Context 优雅退出。
- [ ] `DP-4.3` 实现 `deploypulse` CLI 子命令（`deploy`、`status`、`history`、`rollback`、`unlock`、`report`）。
- [ ] **出口验收**：分别通过 CLI 与 `curl` 模拟 Git Webhook 完成发版、状态查询、历史查看与一键回滚。

---

### `DP-P5`：可观测体系、环形留证与防雪崩自动回滚

**指导与避坑要点**：
- **指标与编排**：控制面 `/metrics` 暴露宿主机 / 容器体征（CPU、内存 / Swap、磁盘、FD）与平台指标（发布 / 回滚计数、熔断态）；Prometheus 直接抓取各业务容器（避免经 Nginx 混合计数）；`deploy/docker-compose.yml` 编排 `Nginx + Prometheus + Alertmanager + Grafana`（含配置与预置面板）。
- **观察窗环形采样**：泛型并发安全 `RingBuffer[Snapshot]`（如保留最近 60s、每秒 1 帧）；容器启动 / 进入观察窗后采样 `/proc/<pid>/status`（VmRSS、Threads）、`/proc/<pid>/fd`、cgroup 内存及 `memory.events`（由 `/proc/<pid>/cgroup` 动态解析，兼容 v2/v1）、容器网络命名空间 socket 状态（`/proc/<pid>/net/tcp` 或 `nsenter` + `ss`；需明确 **`/proc/<pid>/net/tcp` 为该网络命名空间（netns）的 socket 视图，而非某进程独占连接列表**）。环形采样不承诺每次内核 OOM 均有固定帧数或毫秒级延迟，须如实记录采样频率、最后采样时间、缺失原因与事件到达时间；宿主 PID 不可见时必须显式标记不可用，禁止填零伪造。
- **双通道监听与留证**：通道 A 接收 `POST /webhook/alertmanager`（5xx / P99 告警）；通道 B 提前订阅 Docker Container `oom` / `die` Events。触发时先冻结环形帧 + 拉取退前 200 行日志 + `ContainerInspect`（`OOMKilled` 为主证据）+ cgroup OOM 事件，再清理容器；输出 JSON + Markdown 报告落盘入库。
- **防雪崩**：逐条校验告警 `status`、标签（`service` / `deploy_id` / `version` / `slot`）、`startsAt` 与 `fingerprint`，过滤滞后告警并对多渠道事件去重；冷却期内只留证不重复回滚；连续失败达阈值或无可用稳定制品时置 `circuit_state = OPEN`，仅人工 `deploypulse unlock <service>` 解锁。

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

## 四、首轮技术调研结论与 P1 待固化项

> 以下为 2026-11-19 首轮调研结论，作为 `DP-P1` 契约固化与后续实现的输入，**不代表 `DP-1.2`～`DP-1.5` 已完成**。

| 主题 | 调研事实与风险（含上游官方文档溯源） | 待在 DP-P1 / P2 固化的决策 |
| :--- | :--- | :--- |
| **部署形态** | `deploypulsed` 需读取宿主 `/proc` 与 cgroup，建议首版采用「宿主机运行 `deploypulsed` + Compose 运行四组件」；能连 Docker Daemon 不等于能做宿主采样。 | 明确宿主机运行权限要求；全容器化方案待验证宿主 PID / netns / cgroup 挂载后再决定是否支持，当前不宣称为已支持能力。 |
| **Docker SDK 路径** | 原契约指定 `github.com/docker/docker/client` + `WithAPIVersionNegotiation()`；当前 [Docker 官方 SDK 文档](https://docs.docker.com/reference/api/engine/sdk/) 推荐 `github.com/moby/moby/client`，[新客户端参考](https://pkg.go.dev/github.com/moby/moby/client#WithAPIVersionNegotiation) 说明新版默认协商、原选项为 deprecated no-op；[旧路径 v28.5.2 的文档](https://pkg.go.dev/github.com/docker/docker@v28.5.2%2Bincompatible/client) 仍展示旧接口但未验证与本机 Engine `29.9.3`（API `1.56` / 最低 `1.40`）兼容性。 | 当前保留原契约不动，禁止不受控 `go get ...@latest`；DP-P1/P2 显式评估并冻结兼容版本，实测 Ping/Build/Inspect/Stop/Logs/Stats/Events，若切换官方新路径须同步更新契约并保留自动协商语义。 |
| **Nginx 校验与排空** | [Nginx 命令行文档](https://nginx.org/en/docs/switches.html) 说明普通 `nginx -t` 仅校验正式配置引用的文件；单文件 bind mount 存在 rename 后旧 inode 风险；[Nginx 控制文档](https://nginx.org/en/docs/control.html) 描述旧 worker 继续处理旧客户端——**磁盘配置、`reload` 命令返回值、当前处理流量的 worker 是三个不同事实**，重启恢复必须对照实际流量验证；[Docker stop 文档](https://docs.docker.com/reference/cli/docker/container/stop/) 说明宽限期结束会 `SIGKILL`。 | 统一目录挂载与 `nginx -t -c <候选完整配置>`；明确 `drain_timeout`、业务最长请求耗时、Nginx worker 退出、应用 `Shutdown` 超时与 Docker stop 超时关系；排空超时仍有在途请求时保留旧容器并记失败（不新增顶层状态、不强杀报成功）；首版验收覆盖 HTTP 持续并发、慢请求与 `keep-alive`（计入全部非 200、断连、超时），无限长流 / WebSocket 边界须另行明确。 |
| **OOM 采样与证据** | [内核 cgroup v2 文档](https://docs.kernel.org/admin-guide/cgroup-v2.html) 定义 `memory.current`、`memory.max`、`memory.events`（层级计数）与 `memory.events.local`（本级计数）；本机为 cgroup v2 + `systemd` 驱动；`/proc/<pid>/net/tcp` 为**网络命名空间（netns）socket 视图**，非某进程独占连接列表；环形采样不保证固定帧数或毫秒级延迟；`OOMKilled=true` 为主证据，退出码 `137` 单独不足以判定 OOM；容器退出后 cgroup 可能消失。 | 从 `/proc/<pid>/cgroup` 动态解析路径（禁硬编码 `docker/<id>`）；新容器启动即订阅 Events 并采样，记录采样频率、最后采样时间、缺失原因与事件到达时间；宿主 PID 不可见时显式标不可用禁填零；先冻结快照 / Inspect / Logs 再移除容器；多源 OOM 信号去重；cgroup v1 另行适配验证。 |
| **SQLite 与重启一致性** | 参考 [SQLite WAL](https://www.sqlite.org/wal.html) 与 [PRAGMA busy_timeout](https://sqlite.org/pragma.html#pragma_busy_timeout)：`busy_timeout` 为连接级设置；部分旧版 SQLite 存在 WAL-reset 问题（`3.51.3` 及回补版修复）；现 4 表尚无独立观察窗起点（`switched_at` / `observation_deadline`），`updated_at` 可能被其他更新覆盖；PID / TTL 单独不足以安全抢锁。 | 确保连接池全连接应用 PRAGMA 并核验驱动实际嵌入的 SQLite 版本；长耗时步骤不持 DB 事务；在 4 表内明确观察窗起点 / 截止时间，以及磁盘 Nginx 配置、容器 Labels、DB 记录三方交叉核验字段（覆盖 rename 后 reload 前与 reload 后 DB 提交前崩溃）。 |
| **回滚目标与观测时序** | 人工回滚刚成功的稳定版需从历史选上一合格制品（不可把当前 stable 误当上一版）；[Alertmanager Webhook](https://prometheus.io/docs/alerting/latest/configuration/#webhook_config) 提供 `status`/`labels`/`startsAt`/`fingerprint`，仅凭时间过滤不能可靠隔离 PromQL 窗口中的上一版样本；[Prometheus 查询函数](https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) 说明经典 Histogram 分位数聚合须保留 `le` 标签；无流量 `NaN` 不可写成健康。 | 明确 `stable_*` 推进与历史回滚选型规则、连续失败计数增减 / 清零、冷却期与无稳定版直接 `OPEN` 规则；告警携带 `service`/`deploy_id`/`version`/`slot`；明确动态槽位 Prometheus target 发现方式与 P99 无流量处理；观察窗须覆盖 scrape + 告警 `for` + `group_wait` + 投递处理耗时。 |

---

## 五、环境核验与实测记录（DP-P0）

**核验日期**：2026-11-19（Asia/Shanghai） · **结论**：**DP-P0 出口未通过**（缺 `strace`、`tcpdump`，本轮未安装系统软件）。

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
