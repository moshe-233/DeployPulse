# DeployPulse

面向非 Kubernetes 单机 / 轻量容器托管场景（中小企业、边缘节点、测试预发环境）的容器化服务自动化发布、可观测留证与防雪崩回滚平台。

> **当前状态**：已完成首轮技术调研、P0 环境与宿主采样权限验收、仓库目录骨架（`DP-1.1`）以及 **SDLC 阶段一范围定界与架构决策冻结（[`ADR-001`～`ADR-014`](docs/adr/README.md)）**，**尚未实现可运行的发布控制面或业务代码**。`DP-P0` 出口已于 2026-11-20 通过（工具已补齐，真实宿主非 root `/proc` 与 cgroup OOM 增量已留证；root 容器 FD 按已冻结规则降级为 `unavailable`），`DP-1.2`～`DP-1.5` 正式契约文件待固化。

## 核心能力与首版（v1）边界

- **技术栈**：Go / 官方 Docker Engine SDK（`github.com/moby/moby/client`，见 [`ADR-003`](docs/adr/0003-docker-engine-go-sdk-module-path.md)） / Nginx / SQLite（WAL，`>= 3.51.3`） / Prometheus（`file_sd_configs`）+ Alertmanager + Grafana / Python & Bash / GitHub Actions
- **首版运行形态（[`ADR-002`](docs/adr/0002-v1-deployment-topology-and-p0-gate.md)）**：Linux + cgroup v2 宿主机原生运行 `deploypulsed` + Docker Compose 运行基础设施四组件（Nginx、Prometheus、Alertmanager、Grafana）。
- **发布控制面与无损切流**：CLI / Git Webhook 触发发布，多阶段镜像构建与 SHA-256 二次校验，7 态状态机、服务级互斥锁与重启三方核验收敛；健康探针预检、Nginx 目录挂载完整候选配置校验（`nginx -t -c`）、原子替换、平滑 `reload` 与旧容器连接排空下线（v1 仅覆盖 HTTP/1.1 并发短连、有界慢请求与 `keep-alive`）。
- **可观测留证与防雪崩回滚**：宿主机 / 容器体征与业务 5xx / P99 指标直采；容器启动即开启环形滚动采样（`/proc`、FD、cgroup v2、netns socket），结合 Alertmanager Webhook 与 Docker `oom`/`die` Events 生成同源 JSON + Markdown 留证报告；具备滞后告警过滤、持久化幂等去重、冷却窗口、连续失败熔断锁定（`OPEN`）与人工 `unlock` 机制（v1 自动回滚仅作用于 `OBSERVING` 观察窗内）。
- **明确不做（Non-Goals）**：复杂 Web 管理后台、多机分布式调度、MySQL / Redis / Kafka、用户登录与 RBAC 权限系统、全容器化 `deploypulsed`、cgroup v1 验收、WebSocket / 无限长流无损切流、按权重灰度与同槽多副本。

## 7 态发布状态机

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

> 参数非法（`400`）、同服务并发锁冲突（`409`）及 `OPEN` 常规发版（`423`）均于入库前同步拒绝、不落垃圾单（[`ADR-006`](docs/adr/0006-four-table-minimal-columns-and-409-lock-rejection.md)）。回滚动作创建独立发布单（`trigger_type = auto_rollback | manual_rollback`，通过 `rollback_of` 指向原单），严守 7 态 10 合法边无捷径，原异常单终态保持 `FAILED` 并关联留证报告（[`ADR-008`](docs/adr/0008-rollback-7-state-flow-and-no-recursive-rollback.md)）。

## 目录规划

```text
DeployPulse/
├── cmd/
│   ├── deploypulsed/         # 控制面守护进程（API/Webhook + 状态机 + 采集 + 自动回滚）
│   └── deploypulse/          # CLI 客户端（deploy/status/history/rollback/unlock/report）
├── internal/
│   ├── config/               # 配置加载与静态不等式校验
│   ├── store/                # SQLite 存储层（WAL 模式、迁移与 4 表 DAO）
│   ├── docker/               # Docker Engine SDK（moby/client）真实封装
│   ├── deploy/               # 7 态状态机、服务互斥锁、重启收敛、蓝绿切流、健康探针
│   ├── nginx/                # upstream 渲染、配置校验、原子替换、reload 与连接排空
│   ├── observability/        # /metrics 采集、file_sd、观察窗环形采样器、留证报告生成
│   ├── rollback/             # Alertmanager Webhook & Docker OOM/Die 监听、冷却与熔断
│   └── api/                  # REST API 与 Git Webhook
├── demo-app/                 # 可控 4 故障标靶服务与多阶段瘦身 Dockerfile
├── deploy/                   # Docker Compose（Nginx、Prometheus、Alertmanager、Grafana）
├── scripts/                  # 零 502 压测与端到端故障演练脚本
├── docs/
│   ├── adr/                  # Append-Only 架构决策记录（ADR-001～ADR-014）
│   ├── verification/         # 原始机测实证归档（只增不删）
│   └── development-guide.md  # 开发指导、架构契约与分阶段执行清单
└── .github/workflows/        # CI 流水线（待 DP-P7 实现）
```

> 当前代码与配置目录仅以 `.gitkeep` 占位，`go.mod`、`Makefile`、Dockerfile、Compose 与 CI 将在通过 `DP-P0`/`DP-P1` 门禁后按阶段落地。

## 项目文档与当前进度

- [架构决策索引（ADR-001～ADR-014）](docs/adr/README.md)：阶段一全部 14 项已拍板不可变架构决策（Append-Only）。
- [开发指导与执行清单](docs/development-guide.md)：架构契约、工程红线、`DP-P0`～`DP-P7` 分阶段进度清单、首轮调研结论与 P0 原始实测记录。
- [协作约束](AGENTS.md)：面向研发与自动化协作的常驻硬红线及受保护路径纪律。

**已验证前提（2026-11-20 补测）**：本机 Docker Daemon（`29.9.3` / `cgroup v2`）连通正常，32 MiB 禁 Swap 容器可复现真实 OOM。宿主 UID `1000` / `CapEff=0` 对 root 容器的 `status`、`net/tcp`、cgroup 可读，`fd` 返回 `EACCES`；同 UID 容器的四项均可读。两组均采得非空内存时间线与 cgroup `oom_kill +1`，证据见开发指导第五节。该结果不等于生产环形 OOM 留证已实现；零 502 切流、自动回滚、镜像瘦身与 CI 均待对应阶段实测。

计划公开仓库：`github.com/moshe-233/DeployPulse`（当前仅本地初始化，推送属于 `DP-P7`）。
