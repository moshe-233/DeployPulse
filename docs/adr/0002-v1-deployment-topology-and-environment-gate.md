# ADR-002：首版（v1）运行拓扑、Non-Goals 边界与环境准入门禁

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q02`
- **作用范围**：整体架构范围、运行拓扑、宿主环境准入门禁、`internal/observability`
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。

## 一、背景与依据

1. 控制面 `deploypulsed` 需要直接读取宿主机上业务容器进程的 `/proc/<pid>/{status,fd,net/tcp,cgroup}` 与宿主机 cgroup v2 `memory.events` / `memory.events.local`，并对 Nginx 配置挂载目录执行原子文件替换。
2. 2026-11-19 环境初测事实（见 `docs/verification/2026-11-19/environment.json` 与 `container-probe.json`）：
   - **已验证项**：Linux 内核 `7.3.4-1-cachyos`、`cgroup2fs`（cgroup v2）、Docker Engine `29.9.3`（`systemd` cgroup 驱动），以及 32 MiB 禁 Swap 容器真实触发 `OOMKilled=true / ExitCode=137`。
   - **当时未通过项**：宿主机缺少 `strace` 与 `tcpdump`；前序沙盒读取宿主机容器 PID `147425`/`147892` 的 `/proc/<pid>/*` 均报 `ENOENT`（`memory_samples: []`）；真实宿主机（无 `hidepid`、init PID 命名空间）下普通用户（非 root、`CapEff=0`）读取 root 容器进程 `/proc/<pid>/{fd,net/tcp}` 的权限边界尚未实测；Docker Compose `5.7.1` 四组件联调与 cgroup v1 均未实测。
3. 为防止后续迭代过度设计，需在架构层面明确冻结全周期永久禁区（`NG-A1`～`NG-A6`）与首版范围边界（`NG-V1`～`NG-V9`）。

## 二、决策内容

### 2.1 首版（v1）运行拓扑

- v1 唯一支持的部署拓扑为：**Linux 宿主机原生运行单实例 `deploypulsed` 守护进程 + Docker Compose 运行基础设施四组件（Nginx、Prometheus、Alertmanager、Grafana）**。
- **全容器化运行 `deploypulsed`**、**非 Linux 宿主机（macOS/Windows）** 与 **cgroup v1 兼容性承诺**均不在 v1 范围内；v1 仅以 Linux + cgroup v2（`cgroup2fs`）作为验收基线（代码中通过 `/proc/<pid>/cgroup` 动态解析路径，但不宣称 cgroup v1 已验收）。

### 2.2 Non-Goals 边界

- **架构永久禁区（`NG-A1`～`NG-A6`，整个 SDLC 全周期禁止）**：
  - `NG-A1`：不做 Web 管理后台或前端工程（可视化仅复用 Grafana Provisioning 预置面板，运维操作入口仅限 CLI 与 REST API）。
  - `NG-A2`：不做多机集群编排或引入外部服务发现组件（Kubernetes/Swarm/Nomad/Consul/etcd）。
  - `NG-A3`：不引入外部重型数据库或消息中间件（MySQL/PostgreSQL/Redis/Kafka/RabbitMQ/NATS）。
  - `NG-A4`：不做用户账号登录、RBAC 权限树或多租户系统。
  - `NG-A5`：不新增契约外的第 8 个顶层状态（如 `DRAINING`/`ROLLING_BACK`/`CANCELLED`）或第 5 张核心业务表。
  - `NG-A6`：生产代码严禁通过 Shell 包装 Docker CLI，严禁用 Mock 或填 `0` 替代真实运行机制（仅单元测试允许注入接口替身）。
- **首版功能与协议边界（`NG-V1`～`NG-V9`，v1 不做）**：
  - `NG-V1`：控制面 `deploypulsed` 不做全容器化部署。
  - `NG-V2`：不承诺非 Linux 宿主机及 cgroup v1 兼容性。
  - `NG-V3`：零 502 无损切流不覆盖无限长流及非 HTTP/1.1 协议（WebSocket、gRPC 双向长流、SSE、L4 裸 TCP/UDP、HTTP/3 QUIC）。
  - `NG-V4`：不做按权重金丝雀灰度、A/B 路由或同槽位多副本扩缩容（每个托管服务的 `blue`/`green` 槽位严格 `<= 1` 个容器实例，全量原子切流）。
  - `NG-V5`：不做远端镜像仓库 Push/Pull 鉴权、镜像签名（Cosign）或多架构交叉构建。
  - `NG-V6`：不做有状态业务数据或数据库 Schema 的自动迁移与回滚。
  - `NG-V7`：不做熔断 `OPEN` 定时自动半开/自动恢复、多级审批流或 IM 通知插件。
  - `NG-V8`：不做 Nginx 业务 TLS 终结、ACME 自动证书管理或 WAF。
  - `NG-V9`：不做多实例 `deploypulsed` 双活高可用（按单机单守护进程设计，启动时通过单实例文件锁防双开）。

### 2.3 环境准入门禁

- 允许在宿主机环境补测完成前，先行编写阶段二设计文档与 ADR。
- **进入阶段三基础模块编码前，必须在真实宿主机上完成以下环境准入验证**：
  1. 安装并确认 `strace`、`tcpdump` 正常可用（退出码 `0`）。
  2. 在真实宿主机命名空间下实测业务容器 `/proc/<pid>/{status,fd,net/tcp,cgroup}` 与 cgroup v2 `memory.events`/`memory.events.local` 采样，明确宿主机普通用户运行 `deploypulsed` 的权限边界（遇到 `EACCES` 时如实标记 `unavailable` 或确定受控权限策略），并归档原始探针 JSON 证据。

## 三、方案权衡

| 候选方案 | 改动影响半径 | 潜在失效模式 | 回退成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：宿主机原生 `deploypulsed` + Compose 四组件；编码前先在真实宿主机完成环境准入与 `/proc` 权限实测 | 明确全项目部署拓扑与前置准入条件，避免容器特权挂载耦合 | 宿主机普通用户读取 root 容器 `/proc/<pid>/fd` 会触发 `EACCES`，需在环境基线中实测验证并配合 `unavailable` 降级或非 root 容器 UID 对齐 | 低（后续版本若需支持全容器化，可另立 ADR 扩展，不影响核心编排逻辑） |
| **方案 B（否决）**：全容器化运行 `deploypulsed`（`pid: host` + 特权挂载） | 涉及 Compose 编排、宿主机路径映射、安全边界与 Nginx 配置共享 | 容器需同时开启 `pid: host` 并挂载 `/sys/fs/cgroup`、`docker.sock` 与 Nginx 目录，权限面过大且缺乏实测验证 | 高（需重写部署编排与宿主机路径解析逻辑） |
| **方案 C（否决）**：跳过 `strace`/`tcpdump` 与宿主机 `/proc` 权限实测，直接进入编码 | 破坏阶段准入与实证原则 | 将 OOM 采样权限问题遗留到实现或集成阶段才暴露，导致后期返工 | 高（后期需重构采样与权限处理模型） |

## 四、验收标准

1. **Non-Goals 约束检查**：全周期任意提交中，`go.mod` 与 `deploy/docker-compose.yml` 均不得出现 MySQL、PostgreSQL、Redis、Kafka、Consul 或前端工程依赖；顶层状态枚举严格为 7 个，SQLite 核心业务表严格为 4 张。
2. **宿主环境准入检查（进入阶段三编码前必过）**：
   - `strace -V` 与 `tcpdump --version` 退出码均为 `0`。
   - 宿主机真实探针输出非空 `memory_samples`（`len >= 1`），正确解析 cgroup v2 路径及 OOM 后 `memory.events`/`memory.events.local` 的 `oom_kill` 增量，并记录运行用户 UID 与 Capabilities。
   - 支撑验收场景 **`S5`（真 OOM 采样留证）** 与 **`S8`（`/proc` 不可见或无权限时标记 `unavailable`）**。

## 五、记录当日的未实测边界

- 截至 `2026-11-20` 本文立项时，`strace`/`tcpdump` 安装状态、宿主机非 root 用户（UID `1000`、`CapEff=0`）读取 root 容器 `/proc/<pid>/{fd,net/tcp}` 权限、宿主机 cgroup v2 OOM 事件增量已于同日补测闭环（详见[阶段一环境基线](../spec/stage1-scope-and-acceptance.md#环境基线)）；Docker Compose `5.7.1` 四组件联调仍待后续实现阶段实测，cgroup v1 不纳入 v1 支持范围。
