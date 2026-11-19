# DeployPulse

面向非 Kubernetes 单机 / 轻量容器托管场景的容器化服务自动发布、可观测留证与回滚平台。

**当前状态：完成首轮技术调研与本地仓库初始化，尚未实现可运行的发布平台。**
DP-P0 的工具检查尚缺 `strace`、`tcpdump`；DP-P1 仅完成目录与 README 骨架准备，完整契约尚未验收。

## 项目范围

核心栈：Go、官方 Docker Engine SDK、Nginx、SQLite、Prometheus、Alertmanager、Grafana，以及用于验收的 Python / Bash 和 GitHub Actions。

- CLI / Git Webhook 触发发布，七态状态机与服务级互斥，异常重启自动收敛。
- 真实镜像构建、SHA-256 校验、探针预检、蓝绿切流与连接排空。
- 观察窗提前滚动采样，结合告警、Docker OOM 事件与容器退出状态形成故障证据。
- 冷却窗口、连续失败熔断、人工解锁与可审计的回滚发布单。

范围排除：复杂 Web 管理后台、多机调度、MySQL / Redis / Kafka、登录与权限系统。

## 文档入口

- [开发指导与执行清单](docs/development-guide.md)：原始架构契约的仓库内同步副本。
- [本轮进度](docs/progress.md)：完成项、阻塞项和下一步。
- [技术调研](docs/research/2026-11-19-feasibility.md)：官方资料、实现风险与待固化问题。
- [环境核验](docs/verification/2026-11-19-p0.md)：实际工具版本、Docker 与内存限制测试结果。

## 目录

```text
cmd/deploypulsed/        控制面守护进程
cmd/deploypulse/         CLI
internal/config/        配置
internal/store/         SQLite
internal/docker/        真实 Docker SDK 封装
internal/deploy/        状态机、锁、健康预检、重启收敛
internal/nginx/         配置校验、原子替换、重载、排空
internal/observability/ 指标、环形采样、留证
internal/rollback/      异常监听、冷却、熔断
internal/api/           REST 与 Webhook
demo-app/               四类可控故障标靶
deploy/                 Compose 与观测栈配置
scripts/                后续压测与故障演练脚本
.github/workflows/      后续 CI
docs/                   契约、调研与验收证据
```

上述代码目录当前使用 `.gitkeep` 保留。`go.mod`、`Makefile`、Dockerfile、Compose 和 CI 工作流将在对应阶段实现；此时没有构建、启动或一键演练命令。

## 已取得的实测证据

2026-11-19，在真实本地 Docker Daemon 上验证：

- 最小 BusyBox 容器启动、执行、销毁成功。
- `memory.max=33554432`、`memory.swap.max=0`；受限内存分配触发 `OOMKilled=true`、退出码 `137`。
- 测试容器已删除；拉取的 `busybox:1.37.0` 镜像保留在本地缓存。

这些结果只证明开发环境的容器运行与内存限制能力。零 502 切流、平台自动回滚、环形留证、镜像瘦身和 GitHub Actions 均尚未验证。

计划远端为 `github.com/moshe-233/DeployPulse`。本轮建立本地独立 Git 仓库，公开推送属于 DP-P7。
