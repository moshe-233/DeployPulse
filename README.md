# DeployPulse

面向非 Kubernetes 单机 / 轻量容器托管场景（中小企业、边缘节点、测试预发环境）的容器化服务自动化发布、可观测留证与防雪崩回滚平台。

> **当前状态**：已完成首轮技术调研、P0 基础环境部分核验与仓库目录骨架创建（`DP-1.1`），**尚未实现可运行的发布控制面或业务代码**。`DP-P0` 尚缺 `strace` / `tcpdump`，`DP-P1` 契约待固化。

## 核心能力与边界

- **技术栈**：Go / 官方 Docker Engine SDK / Nginx / SQLite / Prometheus + Alertmanager + Grafana / Python & Bash / GitHub Actions
- **发布控制面与无损切流**：CLI / Git Webhook 触发发布，多阶段镜像构建与 SHA-256 校验，7 态状态机、服务级互斥锁与重启态收敛；健康探针预检、Nginx 完整候选配置校验、原子替换、平滑 `reload` 与旧容器连接排空下线。
- **可观测留证与防雪崩回滚**：宿主机 / 容器体征与业务 5xx / P99 指标采集；观察窗内环形滚动采样（`/proc`、FD、cgroup、socket），结合 Alertmanager Webhook 与 Docker OOM/Die 事件生成 JSON + Markdown 留证报告；具备滞后告警过滤、冷却窗口、连续失败熔断锁定（`OPEN`）与人工解锁机制。
- **明确不做**：复杂 Web 管理后台、多机分布式调度、MySQL / Redis / Kafka、用户登录与权限系统。

## 7 态发布状态机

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

> 回滚动作创建独立发布单（`trigger_type = auto_rollback | manual_rollback`，通过 `rollback_of` 指向原异常单），原异常单进入 `FAILED` 并关联故障留证报告。

## 目录规划

```text
DeployPulse/
├── cmd/
│   ├── deploypulsed/         # 控制面守护进程（API/Webhook + 状态机 + 采集 + 自动回滚）
│   └── deploypulse/          # CLI 客户端（deploy/status/history/rollback/unlock/report）
├── internal/
│   ├── config/               # 配置加载与校验
│   ├── store/                # SQLite 存储层（WAL 模式、迁移与 4 表 DAO）
│   ├── docker/               # Docker Engine SDK 真实封装
│   ├── deploy/               # 7 态状态机、服务互斥锁、重启收敛、蓝绿切流、健康探针
│   ├── nginx/                # upstream 渲染、配置校验、原子替换、reload 与连接排空
│   ├── observability/        # /metrics 采集、观察窗环形采样器、留证报告生成
│   ├── rollback/             # Alertmanager Webhook & Docker OOM 监听、冷却与熔断
│   └── api/                  # REST API 与 Git Webhook
├── demo-app/                 # 可控 4 故障标靶服务与多阶段瘦身 Dockerfile
├── deploy/                   # Docker Compose（Nginx、Prometheus、Alertmanager、Grafana）
├── scripts/                  # 零 502 压测与 6 场景端到端故障演练脚本
├── docs/                     # 开发指导、契约、调研与实测记录
└── .github/workflows/        # CI 流水线（待 DP-P7 实现）
```

> 当前代码与配置目录仅以 `.gitkeep` 占位，`go.mod`、`Makefile`、Dockerfile、Compose 与 CI 将按阶段逐步落地。

## 项目文档与当前进度

- [开发指导与执行清单](docs/development-guide.md)：架构契约、工程红线、`DP-P0`～`DP-P7` 分阶段进度清单、首轮调研结论与环境实测记录。
- [协作约束](AGENTS.md)：面向研发与自动化协作的核心契约及验收纪律。

**已验证前提（2026-11-19）**：本机 Docker Daemon（29.9.3 / cgroup v2）连通正常，32 MiB 禁 Swap 容器可复现真实 `OOMKilled=true`（退出码 `137`）。该结果仅验证宿主机容器资源限制能力；零 502 切流、环形 OOM 留证、自动回滚、镜像瘦身与 CI 均待对应阶段实现后实测。

计划公开仓库：`github.com/moshe-233/DeployPulse`（当前仅本地初始化，推送属于 `DP-P7`）。
