# DeployPulse 开发指导与执行清单

> **仓库地址**：`github.com/moshe-233/DeployPulse`
> **项目定位**：面向非 K8s 单机 / 轻量容器托管场景（中小企业、边缘节点、测试预发环境）的容器化服务自动化发布与可观测回滚平台。
> **核心技术栈**：Go / Docker SDK / Nginx / Prometheus + Alertmanager + Grafana / SQLite / Python / Bash / GitHub Actions
> **上位依据**：本地《运维开发-能力与项目补全纠偏清单.md》。个人简历依据保留在本地资料库，不纳入本仓库。

---

## 一、开发红线与开工协作模板（必读）

### 1. 严禁跑偏边界
- **明确不做**：复杂 Web 管理后台、多机分布式调度、MySQL/Redis/Kafka、用户登录与权限系统。
- **工程红线（禁止降级成玩具）**：
  1. **真实 Docker Engine API**：必须使用 Go 官方 Docker SDK 管控镜像与容器，禁止用 shell 壳子或假数据替代。
  2. **真无损蓝绿切流（零 502）**：必须做到「临时配置原子写入 + `nginx -t` 校验 + `nginx -s reload` 平滑重载 + 旧容器连接排空后 `SIGTERM` 优雅退出」，禁止强杀旧容器导致 502。
  3. **真 OOM 留证**：容器 OOM 退出后 `/proc/<pid>` 会立刻消失，必须在发布观察窗内提前进行**环形滚动采样**，结合退出后容器日志、退出状态与宿主机 cgroup OOM 记录汇总留证。
  4. **防死循环与防误杀**：自动回滚必须具备**冷却窗口 + 连续失败熔断锁定**，并过滤上一版本遗留的滞后告警。
  5. **重启不死锁**：控制面异常退出重启后，必须能自动收敛未完成的发布状态并释放服务级锁。

### 2. 新对话开干提示词（复制即用）
```text
请先阅读 `docs/development-guide.md`。
本次仅推进阶段【填写：DP-P0 ~ DP-P7】，严格遵守文档中的架构契约、避坑要点与防偏红线，不擅自降级为 Mock 或扩写无关功能；完成后按阶段出口验收标准自测，并同步勾选已完成项。
```

---

## 二、阶段进度总览

| 阶段 | 阶段名称 | 前置依赖 | 状态 |
| :--- | :--- | :--- | :--- |
| `DP-P0` | 开发环境与工具链校验 | 无 | `[ ] 进行中（缺 strace / tcpdump）` |
| `DP-P1` | 架构设计与接口契约固化 | `DP-P0` | `[ ] 已建仓，契约待固化（P0 出口未通过）` |
| `DP-P2` | 工程脚手架、基础设施与可控 Demo 标靶 | `DP-P1` | `[ ] 待开始` |
| `DP-P3` | 核心发布引擎与无损蓝绿切流 | `DP-P2` | `[ ] 待开始` |
| `DP-P4` | 接入层实现（CLI 与 Git Webhook） | `DP-P3` | `[ ] 待开始` |
| `DP-P5` | 可观测体系、环形留证与防雪崩自动回滚 | `DP-P4` | `[ ] 待开始` |
| `DP-P6` | 单元/竞态测试与 4 类故障自动化演练 | `DP-P5` | `[ ] 待开始` |
| `DP-P7` | CI/CD 流水线、实测文档沉淀与开源推送 | `DP-P6` | `[ ] 待开始` |

---

## 三、分阶段开发指导与执行清单（按软件开发顺序）

### `DP-P0`：开发环境与工具链校验

**开发指导**
- 先验证宿主机具备真实 Docker Daemon、Docker Compose v2 以及 Linux 系统观测/排障工具。
- 务必检查宿主机 cgroup 版本（`stat -fc %T /sys/fs/cgroup`）：`cgroup2fs` 为 v2，`tmpfs` 为 v1，提前明确后续 OOM 采样读取的宿主机 cgroup 文件路径（v2 对应 `memory.current`、`memory.max`、`memory.events`）。

**执行清单**
- [x] `DP-0.1` 检查 `go version`（建议 Go 1.22+）、`git`、`make` 可正常使用。
- [x] `DP-0.2` 检查 `docker info` 与 `docker compose version`，确认当前用户可直接访问 `/var/run/docker.sock`。
- [ ] `DP-0.3` 检查验证与排障工具：`python3`、`curl`、`jq`、`ss`、`lsof`、`strace`、`tcpdump`、`journalctl`。
- [x] `DP-0.4` 记录宿主机内核版本与 cgroup 版本（`uname -r && stat -fc %T /sys/fs/cgroup`），验证容器 `--memory` 限制生效。
- [ ] **出口验收**：上述工具全部正常响应，且宿主机可正常拉起并销毁一个最小 Docker 容器。

---

### `DP-P1`：架构设计与接口契约固化

**开发指导**

1. **推荐仓库目录结构**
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
│   ├── nginx/                # upstream 模板渲染、nginx -t 校验、原子替换与平滑 reload
│   ├── observability/        # /metrics 采集、观察窗环形采样器、留证报告生成
│   ├── rollback/             # Alertmanager Webhook & Docker OOM 监听、冷却窗口与熔断
│   └── api/                  # HTTP 控制面 REST API 与 Git Webhook
├── demo-app/                 # 可控 4 故障演示服务与多阶段瘦身 Dockerfile
├── deploy/                   # Docker Compose（Nginx、Prometheus、Alertmanager、Grafana）
├── scripts/                  # 零 502 并发压测脚本、4 场景故障演练与回归脚本
├── Makefile
└── .github/workflows/ci.yml
```

2. **7 态状态机契约**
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
- **状态机审计说明**：回滚动作本身创建一条新的发布单（`trigger_type = auto_rollback | manual_rollback`，字段 `rollback_of` 指向异常发布单 ID），原异常单进入 `FAILED` 并关联故障留证报告 ID，历史链路完全线性可追溯。

3. **SQLite 4 张核心表契约**
- `services`：`name`（主键）、`active_slot`（`blue`/`green`）、`stable_version`、`stable_image_tag`、`stable_image_sha256`、`last_rollback_at`、`consecutive_failures`、`circuit_state`（`CLOSED`/`OPEN`）、`circuit_opened_at`、`updated_at`。
- `deployments`：`id`（主键）、`service_name`、`trigger_type`（`cli`/`webhook`/`manual_rollback`/`auto_rollback`）、`version`、`image_tag`、`image_sha256`、`target_slot`、`status`（7 态）、`error_reason`、`rollback_of`、`created_at`、`updated_at`、`finished_at`。
- `service_locks`：`service_name`（主键）、`deploy_id`、`holder_pid`、`acquired_at`、`expires_at`。
- `incident_reports`：`id`（主键）、`service_name`、`deploy_id`、`trigger_source`（`alertmanager`/`docker_oom`）、`summary`、`report_path`、`created_at`。

**执行清单**
- [x] `DP-1.1` 创建本地 `DeployPulse` 仓库与目录结构，初始化 `.gitignore` 与 `README.md` 骨架。
- [ ] `DP-1.2` 固化 7 态状态枚举与合法迁移表（拒绝非法跃迁）。
- [ ] `DP-1.3` 固化 SQLite 4 张表的 DDL 迁移 SQL。
- [ ] `DP-1.4` 固化 REST API（`deploy`/`status`/`history`/`rollback`/`unlock`/`report`）、Git Webhook、Alertmanager Webhook 与 CLI 参数契约。
- [ ] `DP-1.5` 固化 `config.yaml` 示例配置（服务定义、内存上限、探针参数、排空宽限期、观察窗时长、冷却期、熔断阈值）。
- [ ] **出口验收**：目录、状态机、表结构与接口契约清晰无歧义，无契约外多余组件。

---

### `DP-P2`：工程脚手架、基础设施与可控 Demo 标靶

**开发指导与避坑要点**
1. **SQLite 并发配置**：打开数据库后立即执行 `PRAGMA journal_mode=WAL;` 与 `PRAGMA busy_timeout=5000;`；状态机状态更新统一带前置状态条件（`WHERE id=? AND status=?`），防止竞态写脏。
2. **Docker SDK 真实封装**：
   - 使用 `github.com/docker/docker/client`，初始化必带 `client.WithAPIVersionNegotiation()`。
   - 预创建自定义桥接网络（如 `deploypulse-net`），保证 Nginx 与蓝绿业务容器互通。
   - 抽象接口便于单元测试注入 Mock，但生产运行时 100% 调用真实 Docker Daemon。
3. **先建可控 Demo 标靶服务（`demo-app`）**：
   - 暴露 `/healthz`（健康探针）、`/api/ping`（业务接口）、`/metrics`（Prometheus 指标：HTTP 状态码计数与耗时 Histogram）。
   - **关键点**：必须监听 `SIGINT`/`SIGTERM` 并调用 `http.Server.Shutdown(ctx)` 排空在途请求，否则无法实现切流零 502！
   - 通过环境变量控制 4 类故障：
     - `FAULT_MODE=probe_fail`：`/healthz` 返回 500 或延迟超时；
     - `FAULT_MODE=slow`：`/api/ping` 固定注入高延迟（如 800ms~1500ms）；
     - `FAULT_MODE=error_5xx`：`/api/ping` 按比例返回 500；
     - `FAULT_MODE=oom`：启动后周期申请内存并**逐页写入字节**（避免 Linux 延迟分配导致 RSS 不涨），突破容器 `--memory` 上限触发真实内核 OOMKilled。
   - 编写多阶段瘦身 `Dockerfile`（`golang:alpine` 构建静态二进制 → `alpine`/`scratch` 运行），记录瘦身前后体积对比。

**执行清单**
- [ ] `DP-2.1` 初始化 `go.mod`，实现配置加载模块与基于 `log/slog` 的结构化 JSON 日志模块。
- [ ] `DP-2.2` 实现 SQLite 存储层（自动迁移、WAL 模式、4 张表完整 DAO 与带条件的状态更新）。
- [ ] `DP-2.3` 实现 Docker Engine SDK 客户端封装（网络管理、镜像构建与 Inspect、容器启停删查、Logs、Stats、Events）。
- [ ] `DP-2.4` 实现 `demo-app`：含 `/healthz`、`/api/ping`、`/metrics`、`SIGTERM` 优雅退出及 4 种故障模式开关。
- [ ] `DP-2.5` 为 `demo-app` 编写多阶段 `Dockerfile`，实测并记录镜像瘦身前后大小。
- [ ] **出口验收**：通过 Go 测试验证 SQLite CRUD 与真实 Docker Daemon 连通，能构建并运行 `demo-app`，手动切 4 种故障模式均可真实复现。

---

### `DP-P3`：核心发布引擎与无损蓝绿切流

**开发指导与避坑要点**
1. **构建与 SHA-256 指纹校验**：镜像构建完成后提取镜像真实摘要（`ImageInspect` 的 `ID` 即 `sha256:...` 或构建产物二进制 SHA-256）写入 `deployments.image_sha256`；每次启动容器及回滚前二次比对，防止镜像被覆盖漂移。
2. **蓝绿双槽位与探针预检**：
   - 当前活跃槽位为 `blue` 时，本次启动 `<service>-green`（附带容器内存上限如 `128m`）；
   - 执行 HTTP/TCP 探针（如每 1s 一次，连续 3 次 200 才放行），探针失败直接清理新槽位并置 `FAILED`，**旧槽位流量丝毫不受影响**。
3. **零 502 无损切流三要素（红线重点）**：
   - **避坑（Nginx Upstream DNS 陷阱）**：生成的 upstream 配置**只写当前待切换的新健康容器地址**（推荐从 `ContainerInspect` 提取容器在 `deploypulse-net` 中的 IP，或确保容器运行后再写容器名），不要保留已停旧容器条目，否则 `nginx -t` 会因域名无法解析报错。
   - **原子替换 + 校验重载**：渲染至 `upstream.conf.tmp` → `nginx -t` 校验 → `os.Rename` 原子替换正式配置 → `nginx -s reload` 平滑重载（旧 worker 处理完存量请求再退出）。
   - **连接排空（Connection Drain）**：`reload` 之后先等待排空窗口（轮询检查旧容器活跃连接归零或等待 `drain_timeout`），再调用 `ContainerStop` 发 `SIGTERM` 优雅停止并清理旧容器。
4. **控制面重启异常态收敛（红线重点）**：
   - `deploypulsed` 启动时优先运行 `ReconcileOnStartup()` 扫描所有非终态发布单：
     - `PENDING`/`BUILDING`/`PRECHECKING`：尚未动流量 → 清理残留新槽位容器，标为 `FAILED(interrupted_by_restart)`，释放锁。
     - `SWITCHING`：读磁盘当前生效的 Nginx upstream 并与 Docker 实际容器状态比对 → 确保 Nginx 指向健康槽位并同步 `active_slot`，标记原单 `FAILED`，释放锁。
     - `OBSERVING`：检查当前活跃容器健康状态与剩余观察期 → 健康则恢复观察或收敛成功，异常则触发回滚收敛并释放锁。

**执行清单**
- [ ] `DP-3.1` 实现多阶段镜像构建器 + SHA-256 制品指纹记录与发版/回滚前二次校验。
- [ ] `DP-3.2` 实现服务级并发互斥锁（内存锁 + SQLite `service_locks` 主键约束），同服务并发发版拒绝冲突请求。
- [ ] `DP-3.3` 实现 7 态状态机编排引擎，完整落盘每个状态转换与错误原因。
- [ ] `DP-3.4` 实现 HTTP/TCP 健康探针预检器，预检失败安全清理新槽位。
- [ ] `DP-3.5` 实现 Nginx upstream 动态渲染、`nginx -t` 校验、原子替换、`nginx -s reload` 与旧容器连接排空下线。
- [ ] `DP-3.6` 实现一键回滚流水线（读取上一稳定版本 + 校验 SHA-256 + 拉起回切 + 排空异常槽位）。
- [ ] `DP-3.7` 实现控制面启动收敛 `ReconcileOnStartup()`，确保异常崩溃重启后自动收敛状态并释放僵尸锁。
- [ ] **出口验收**：连续发版验证 `blue -> green -> blue` 与回滚正常；发版中途 `kill -9` 强杀控制面再重启，确认状态自动收敛、锁释放且可继续正常发版。

---

### `DP-P4`：接入层实现（CLI 与 Git Webhook）

**开发指导要点**
- 控制面暴露 REST API 与 `POST /webhook/git`（解析 Push 事件分支/Commit SHA，支持可选 HMAC-SHA256 Secret 验签）。
- `deploypulsed` 根 `context.Context` 监听 `SIGINT`/`SIGTERM`，实现 HTTP Server 与后台协程优雅退出。
- `deploypulse` CLI 支持格式化表格与 `--json` 输出，便于自动化脚本断言结果。

**执行清单**
- [ ] `DP-4.1` 实现控制面 HTTP Server：REST API（`deploy`/`status`/`history`/`rollback`/`unlock`/`report`）与 `POST /webhook/git`（含验签与分支匹配）。
- [ ] `DP-4.2` 实现 `deploypulsed` 信号捕获与 Context 优雅退出。
- [ ] `DP-4.3` 实现 `deploypulse` CLI 全部子命令（`deploy`、`status`、`history`、`rollback`、`unlock`、`report`）。
- [ ] **出口验收**：分别使用 CLI 命令与 `curl` 模拟 Git Webhook 请求完成发版、查状态、看历史和一键回滚。

---

### `DP-P5`：可观测体系、环形留证与防雪崩自动回滚

**开发指导与避坑要点**
1. **指标采集与可观测栈**：
   - 控制面 `/metrics` 暴露宿主机/容器体征（CPU、内存/Swap、磁盘、FD）与平台指标（发布计数、回滚计数、熔断态）；业务 5xx 与 P99 延迟由 `demo-app` 暴露并由 Prometheus 抓取。
   - `deploy/docker-compose.yml` 一键编排 `Nginx + Prometheus + Alertmanager + Grafana`（含 `prometheus.yml`、`alerts.yml`、`alertmanager.yml` 与 Grafana Provisioning 面板 JSON）。
2. **真 OOM 留证：观察窗环形采样器（Ring Buffer，红线重点）**：
   - 实现泛型固定容量并发安全环形队列 `RingBuffer[Snapshot]`（例如保留最近 60 秒、每秒 1 帧）。
   - 容器进入 `OBSERVING` 后每秒采样：
     - 从 `ContainerInspect` 获取容器宿主机 `Pid`；
     - 读 `/proc/<pid>/status`（VmRSS、Threads）与 `/proc/<pid>/fd` 句柄数；
     - 读对应 cgroup 内存用量及 `memory.events`（兼容 v2/v1）；
     - 读容器网络命名空间 socket 状态（解析 `/proc/<pid>/net/tcp` 或 `nsenter -t <pid> -n ss -tan` 汇总连接态计数）。
3. **双通道异常监听与留证报告**：
   - 通道 A：`POST /webhook/alertmanager` 接收 Prometheus 告警（5xx、P99 慢响应）；
   - 通道 B：后台订阅 Docker Daemon Container Events（`oom`、`die`），毫秒级捕捉瞬间 OOM；
   - 触发时冻结环形快照 + 拉取容器退出前 200 行 `ContainerLogs` + `ContainerInspect`（`OOMKilled`/`ExitCode`）+ cgroup OOM 事件，生成 JSON + Markdown 留证报告落盘并入库索引。
4. **防死循环与防滞后误杀（红线重点）**：
   - 比对告警 `startsAt` 与当前版本 `deployed_at`（或版本标签），丢弃上一版本滞后到达的告警；
   - 冷却窗口（`cooldown`）内只留证不重复触发回滚；
   - 连续失败达到阈值（如 3 次）或无可用历史稳定版时进入 `circuit_state = OPEN` 熔断锁定，停止自动回滚，仅人工 `deploypulse unlock <service>` 后解锁。

**执行清单**
- [ ] `DP-5.1` 实现 Go `/metrics` 采集模块（宿主机/容器 CPU、内存/Swap、磁盘、FD + 平台状态指标）。
- [ ] `DP-5.2` 编写 `deploy/docker-compose.yml` 及 `prometheus.yml`、`alerts.yml`（5xx/P99/OOM 规则）、`alertmanager.yml`（降噪 + Webhook）、Grafana 预置面板。
- [ ] `DP-5.3` 实现并发安全的观察窗环形采样守护（周期采集 `/proc`、FD、cgroup、`ss` 快照）。
- [ ] `DP-5.4` 实现 Alertmanager Webhook（带版本/时间戳防滞后误杀校验）与 Docker Container `oom`/`die` Events 双通道监听。
- [ ] `DP-5.5` 实现故障留证报告生成器（汇总环形快照、容器日志、OOM 状态、cgroup OOM 事件，输出 JSON + Markdown 落盘并入库）。
- [ ] `DP-5.6` 实现冷却窗口与连续失败熔断锁定（及 `unlock` 人工恢复机制）。
- [ ] **出口验收**：Grafana 显示真实监控指标；注入 OOM 后自动产出含崩溃前 `/proc` & `ss` 时间线和 `OOMKilled=true` 的留证报告，并自动回滚到上一稳定版。

---

### `DP-P6`：单元/竞态测试与 4 类故障自动化演练

**执行清单**
- [ ] `DP-6.1` 补齐核心单元测试（7 态状态机、并发互斥锁、重启收敛、SHA-256 校验、Ring Buffer 并发读写、冷却与熔断状态机）。
- [ ] `DP-6.2` 执行 `go vet ./...` 与 `go test -v -race ./...`，确保 0 告警、0 竞态。
- [ ] `DP-6.3` 编写 Python/Bash 并发压测脚本 `scripts/bench_zero_502.py`，在持续并发请求下执行蓝绿切换，验证非 200（502/503/断连）响应数为 **0**。
- [ ] `DP-6.4` 编写一键端到端故障演练脚本 `scripts/e2e_drill.sh`，自动化验收以下 6 个场景：
  - [ ] 场景 1：启动探针失败 → 预检拦截不切流，旧服务无中断；
  - [ ] 场景 2：接口慢响应 → Prometheus P99 告警 → 留证 + 自动回滚；
  - [ ] 场景 3：5xx 异常 → Prometheus 5xx 告警 → 留证 + 自动回滚；
  - [ ] 场景 4：容器 OOM → 环形快照留证 + Docker OOM 捕获 → 自动回滚；
  - [ ] 场景 5：冷却期抑制 + 连续 3 次失败熔断锁定 `OPEN` + `unlock` 恢复；
  - [ ] 场景 6：发版中途 `kill -9` 控制面重启 → 状态自动收敛不死锁。
- [ ] **出口验收**：压测与 6 大演练场景全部自动跑通，保存真实终端输出与留证报告样本。

---

### `DP-P7`：CI/CD 流水线、实测文档沉淀与开源交付

**执行清单**
- [ ] `DP-7.1` 完善 `Makefile`（`build`、`vet`、`test`、`race`、`compose-up`、`drill`、`clean`）。
- [ ] `DP-7.2` 编写 `.github/workflows/ci.yml`（集成 `go vet`、`go test -race`、多阶段镜像构建、SHA-256 校验与端到端回归测试），确认 Actions 绿灯。
- [ ] `DP-7.3` 完善 `README.md`：包含系统架构图、7 态状态机图、关键设计权衡、一键复现步骤及**真实实测结果**（镜像瘦身对比、零 502 压测结果、OOM 留证报告摘录，严禁编造数据）。
- [ ] `DP-7.4` 推送公开代码至 `github.com/moshe-233/DeployPulse`。
- [ ] **出口验收**：全新 clone 仓库按 README 一键可复现，GitHub Actions 全绿。

---

## 四、本项目同步沉淀的面试能力与简历核对

### 配套实操沉淀（边写边记）
- [ ] 亲手用 `ss` / `lsof` / `tcpdump` 在切流压测期间抓一次连接迁移与排空过程，能口述“为何普通 `docker stop` 会 502”。
- [ ] 亲手核验 `/proc/<pid>/status`、`/proc/<pid>/fd` 与 `/sys/fs/cgroup/.../memory.events`，能讲清容器 OOM Killer 触发与生前环形采样留证原理。
- [ ] 能手写 5xx 比率与 P99 延迟（`histogram_quantile`）PromQL，讲清 Alertmanager 分组降噪与滞后告警防误回滚机制。

### 简历逐项核对（100% 对齐才可投递）
- [ ] 核对「声明式发布控制面与无损切流」：Go + Docker SDK、Git Webhook/CLI、多阶段 Dockerfile 瘦身、SHA-256 校验、SQLite、7 态状态机、服务级互斥锁、重启态收敛、探针预检 + Nginx 平滑 reload + 连接排空蓝绿切流。
- [ ] 核对「可观测留证与防雪崩回滚」：Go 指标采集（主机/容器体征 + 5xx/P99）、Prometheus + Grafana、Alertmanager Webhook、观察窗环形采样守护、冷却窗口 + 连续失败熔断锁定、汇总日志/cgroup OOM/崩溃前 `/proc` & `ss` 快照自动回滚。
- [ ] 核对「故障注入与自动化验收」：Python/Bash 脚本 + Docker Compose 编排 4 类故障场景、GitHub Actions 集成 `go vet`/`go test -race`/端到端回归、零 502 实测结果。


---

## 五、执行记录

### 2026-11-19：首轮调研与本地建仓

- 本轮按“先调研然后创建仓库”执行；未推进 DP-P2～DP-P7，所有阶段出口保持未勾选。
- 本地独立仓库：`DeployPulse/`，目录与 README 骨架已建立。
- 已核验 DP-0.1 / DP-0.2 / DP-0.4；DP-0.3 缺少 `strace`、`tcpdump`，故 DP-P0 尚未通过。Compose 实际响应为 5.7.1，未将其标称为 v2，也未验证完整 Compose 栈。
- 真实 Docker 最小容器启动 / 销毁成功；32 MiB、禁用 Swap 的内存限制测试得到 `OOMKilled=true`、退出码 137，测试容器均已删除。此结果仅证明环境限制生效，不代表平台 OOM 留证 / 自动回滚已经实现。
- 当前执行环境无法读取 Docker Inspect 返回宿主 PID 的 `/proc`；后续必须在实际控制面运行环境解决并验证，不能以假快照替代。
- 调研发现当前官方 Docker SDK 推荐路径与本文指定路径存在差异，尚未改动原契约；Nginx 候选完整配置校验、排空超时、观察窗持久化和回滚目标等仍需在 DP-P1 固化。
- GitHub 地址只读查询返回 404，本轮仅创建本地仓库，未创建远端、未公开推送；DP-7.4 未完成。
- 调研与原始验收证据：[技术调研](research/2026-11-19-feasibility.md)、[P0 核验](verification/2026-11-19-p0.md)、[进度](progress.md)。
