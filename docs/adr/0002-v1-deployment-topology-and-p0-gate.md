# ADR-002：首版（v1）运行拓扑、Non-Goals 硬边界与 `DP-P0` 出口准入门禁

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q02`（来源：`D-S2` + `D-NFR-01`）
- **作用范围**：整体架构范围边界、运行拓扑、`DP-P0` 环境验收门禁、`internal/observability`
- **不可变声明**：本文档遵循 Append-Only 纪律，一经采纳不可直接覆盖修订；后续变更须新增 `Superseding` ADR。

---

## 一、背景与事实依据

1. `deploypulsed` 需要读取宿主机容器 PID 的 `/proc/<pid>/{status,fd,net/tcp,cgroup}` 与宿主机 cgroup v2 `memory.events` / `memory.events.local`，并原子操作 Nginx 挂载配置目录（`docs/development-guide.md:146, 176, 224`）。
2. 2026-11-19 `DP-P0` 实测（见 `docs/verification/2026-11-19/environment.json` 与 `container-probe.json`）：
   - 已验证：Linux 内核 `7.3.4-1-cachyos`、`cgroup2fs`（v2）、Docker Engine `29.9.3`（`systemd` cgroup 驱动）、32 MiB 禁 Swap 容器真实触发 `OOMKilled=true / ExitCode=137`；
   - **未通过项**：`strace`、`tcpdump` 缺失（`DP-0.3` 未通过，2026-11-20 只读 `command -v` 复核仍缺失）；前序沙盒读取宿主 PID `147425`/`147892` 的 `/proc/<pid>/*` 全部报 `ENOENT`（`memory_samples: []`）；本机真实宿主机（无 `hidepid`、init PID 命名空间）下**普通用户（非 root、`CapEff=0`）读取 root 容器进程的 `/proc/<pid>/fd`、`/proc/<pid>/net/tcp` 及 `nsenter` 权限边界尚未实测**；Docker Compose `5.7.1` 与 cgroup v1 均未实测。
3. 为彻底封堵 AI 与后续迭代中的过度设计，须在阶段一冻结架构红线（`NG-A1`～`NG-A6`）与首版平台/协议边界（`NG-V1`～`NG-V9`）。

---

## 二、最终裁决（冻结不变量）

### 2.1 首版（v1）运行拓扑冻结
- 冻结首版唯一支持的部署拓扑为：**「Linux 宿主机原生运行 `deploypulsed` 守护进程 + Docker Compose 运行基础设施四组件（Nginx、Prometheus、Alertmanager、Grafana）」**。
- **全容器化运行 `deploypulsed`**、**非 Linux 宿主机（macOS/Windows）** 与 **cgroup v1 验收承诺** 明确划出 v1 范围；v1 仅以 Linux + cgroup v2（`cgroup2fs`）为验收基线（代码中仅保留 `/proc/<pid>/cgroup` 动态路径解析抽象，不宣称 cgroup v1 已验收）。

### 2.2 Non-Goals 完整边界冻结（全程禁止越界）
- **架构明确不做（硬红线 `NG-A1`～`NG-A6`，`DP-P1`～`DP-P7` 全程禁止）**：
  - `NG-A1` 复杂 Web 管理后台 / 前端工程（可视化只复用 Grafana Provisioning 面板，运维入口仅限 CLI 与 REST API）；
  - `NG-A2` 多机分布式调度与集群编排（K8s/Swarm/Nomad/Consul/etcd）；
  - `NG-A3` 重型外部数据库与消息中间件（MySQL/PostgreSQL/Redis/Kafka/RabbitMQ/NATS）；
  - `NG-A4` 用户账号登录、RBAC 权限树与多租户系统；
  - `NG-A5` 契约外第 8 态（如 `DRAINING`/`ROLLING_BACK`/`CANCELLED`）与契约外第 5 张核心业务表；
  - `NG-A6` 生产路径 Shell 包装 Docker CLI 或用 Mock/填零数据替代真实机制（单元测试允许接口替身）。
- **首版平台/协议/运行形态明确不做（`NG-V1`～`NG-V9`）**：
  - `NG-V1` 全容器化运行 `deploypulsed`；
  - `NG-V2` 非 Linux 宿主机及 cgroup v1 验收承诺；
  - `NG-V3` 无限长流与非 HTTP/1.1 协议无损切流（WebSocket、gRPC 双向长流、SSE、裸 TCP/UDP、HTTP/3 QUIC）；
  - `NG-V4` 金丝雀按权重灰度、A/B 路由与同槽位多副本扩缩容（严格每服务 `blue`/`green` 各 ≤1 实例全量原子切流）；
  - `NG-V5` 远端镜像仓库 Push/Pull 鉴权流、镜像签名（Cosign）与多架构交叉构建；
  - `NG-V6` 有状态业务数据与数据库 Schema 自动迁移/回滚；
  - `NG-V7` 熔断 `OPEN` 定时自动半开/自动恢复、多级审批流与 IM 通知插件生态；
  - `NG-V8` Nginx 业务 TLS 终结、ACME 自动证书管理与 WAF；
  - `NG-V9` 多实例 `deploypulsed` Active-Active 高可用（按单机单守护进程设计，配合单实例锁防双开）。

### 2.3 `DP-P0` 出口与阶段推进门禁
- **允许**在 `DP-P0` 尚未补齐前先完成纯设计/契约性质的 `DP-P1` 文档与 ADR 固化；
- **严格禁止在 `DP-P0` 出口未通过前进入 `DP-P2` 编码阶段**：进入 `DP-P2` 前必须在真实宿主机上完成：① 安装并验证 `strace`、`tcpdump` 正常响应（通过 `DP-0.3`）；② 在真实宿主机运行态补跑容器 `/proc/<pid>/{status,fd,net/tcp,cgroup}` 与 cgroup v2 `memory.events`/`memory.events.local` 采样探针，明确并验证 `deploypulsed` 宿主机最小运行权限（如非 root 用户遇 `EACCES` 时的最小 Linux Capabilities 或受控提权边界），留存真实探针 JSON 证据并正式验收通过 `DP-P0` 出口。

---

## 三、备选方案与三维权衡表

| 方案 | 改动影响半径 | 潜在失效模式 | 回滚成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：宿主机原生 `deploypulsed` + Compose 四组件；先冻 `DP-P1` 契约，进 `DP-P2` 前强闭环 `DP-P0` 与宿主 `/proc` 权限实测 | 锁定全项目部署边界与前置门禁，减少容器特权耦合 | 若宿主机普通用户读 root 容器 `/proc/<pid>/fd` 报 `EACCES`，需在 P0 实测阶段显式确定最小权限策略（如 `CAP_SYS_PTRACE`/`CAP_DAC_READ_SEARCH` 或非 root 容器 UID 对齐） | 低（v2 扩展全容器化仅需新立 ADR，不破坏核心编排逻辑） |
| **方案 B（否决）**：全容器化运行 `deploypulsed`（`pid: host` + 特权挂载） | 影响 Compose、挂载路径、安全面与 Nginx 文件共享 | 容器内 `pid: host` + 挂载 `/sys/fs/cgroup` + `docker.sock` + Nginx 目录大幅扩大权限面，且目前零实测依据 | 高（需重写部署编排与路径解析） |
| **方案 C（否决）**：豁免 `strace`/`tcpdump` 与宿主 `/proc` 实测，直接带病放行 `DP-P0` | 破坏阶段出口门禁纪律 | 将高危 OOM 采样权限问题拖延至 `DP-P5`/`DP-P6` 才暴雷，违背 `AGENTS.md:19`“子项部分通过不等于阶段出口通过” | 高（后期返工采样架构） |

---

## 四、可证伪验收锚点

1. **Non-Goals 机械防偏**：代码仓 `DP-P1`～`DP-P7` 任意提交中，`go.mod` 与 `deploy/docker-compose.yml` 均不得出现 MySQL/PostgreSQL/Redis/Kafka/Consul/前端工程依赖；核心状态枚举严格 = 7，SQLite 业务表严格 = 4。
2. **`DP-P0` 准入强检查（进入 `DP-P2` 前必过）**：
   - `strace -V` 与 `tcpdump --version` 均退出码 `0`；
   - 宿主机真实探针输出非空 `memory_samples`（`len >= 1`）、解析出真实 cgroup v2 路径及 OOM 后 `memory.events`/`memory.events.local` 增量，并明确记录运行用户 UID/Capabilities；
   - 关联场景 **`S5`（真 OOM 采样）** 与 **`S8`（`/proc` 不可见/无权限时诚实标 `unavailable`）**。

---

## 五、未实测假设显式声明

- **截至 2026-11-20 尚未实测**：`strace`/`tcpdump` 安装状态（仍缺失）、真实宿主机非 root（UID 1000、`CapEff=0`）读取 root 容器 `/proc/<pid>/{fd,net/tcp}` 及 `nsenter` 权限表现、宿主 cgroup v2 OOM 后 `memory.events` 增量、Docker Compose `5.7.1` 运行四组件兼容性、cgroup v1 行为。上述项均须在进入 `DP-P2` 前（或对应 `DP-P5` 栈验阶段）如实补测并落盘原始 JSON 证据。
