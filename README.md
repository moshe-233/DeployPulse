# DeployPulse

面向非 Kubernetes 单机与轻量容器托管场景的自动化发布、故障留证与防雪崩回滚平台。

v1 采用宿主机原生单实例 `deploypulsed` 配合 Docker Compose 四组件（Nginx、Prometheus、Alertmanager、Grafana），技术栈为 Go、Docker Engine SDK（`github.com/moby/moby/client`）、SQLite（WAL）、Python/Bash 与 GitHub Actions。

---

## 当前阶段与验收状态

**当前处于 SDLC 阶段六（运行与维护）。** 阶段一至阶段五全部出口标准均已达成，全部 **28/28** 真机实栈验收场景（`S1～S13`）、横切约束（`C01～C08`）、真实 Docker Engine SDK 集成、多阶段镜像校验与 GitHub Actions CI 均已全绿通过并归档至 [2026-12-04 阶段四验收总览](docs/verification/2026-12-04/stage4-acceptance-summary.json)。

### 核心架构拓扑

```mermaid
flowchart LR
  CLI["deploypulse CLI (纯 HTTP 薄客户端)"] -->|"127.0.0.1:9080 /v1/*"| Daemon["deploypulsed (宿主机控制面)"]
  Git["GitHub Push Webhook"] -->|"172.30.0.1:9081 HMAC-SHA256"| Daemon
  AM["Alertmanager"] -->|"172.30.0.1:9081 CIDR 门禁"| Daemon
  Daemon -->|"Docker Engine SDK"| Docker["Docker Daemon (blue / green 容器)"]
  Daemon -->|"原子切换 + nginx -t / reload"| Nginx["Nginx (127.0.0.1:8080)"]
  Daemon -->|"SQLite WAL 4 核心表 + 报告 JSON/MD"| Store[("SQLite + reports/")]
  Daemon -->|"file_sd targets.json"| Prom["Prometheus (9090)"]
  Prom -->|"抓取业务与 /metrics"| Daemon
  Prom -->|"P99 / 5xx 规则"| AM
  Prom --> Grafana["Grafana (3000)"]
```

### 2026-12-04 真机实栈验收摘要

| 验收维度 | 实测指标与结果 | 归档证据 |
| :--- | :--- | :--- |
| **`S1` 零 502 蓝绿切换压测** | 50 并发、`29,167` 请求、`0` 个 502、`0` 非 200、`0` 超时、`12.00%` 慢请求（2s）、2 次完整切换（`v1→v2→v3`）与 Nginx worker 代际演进 | [s1-summary.json](docs/verification/2026-12-04/s1-summary.json) · [worker 时间线](docs/verification/2026-12-04/s1-worker-generations-timeline.jsonl) |
| **`S2`～`S13` 全量矩阵（28/28）** | 探针拦截、P99/5xx 告警回滚、真实内核 OOM vs `SIGKILL`/panic/`exit 0`、20s 排空超时、零流量/误报过滤/去重、`/proc` 降级与瞬退、冷却/无基线/禁递归/窗口后故障、全状态 `kill -9` 崩溃恢复与镜像防篡改全绿 | [stage4-acceptance-summary.json](docs/verification/2026-12-04/stage4-acceptance-summary.json) |
| **Grafana & 控制面 `/metrics`** | Grafana 真实查询 3 序列 / 27 采样点 / 0 缺失；控制面暴露全部 16 项契约指标（宿主机 `403` CIDR 拒绝，容器网段 `200`） | [control-plane-metrics.prom](docs/verification/2026-12-04/control-plane-metrics.prom) · [crosscutting-summary.json](docs/verification/2026-12-04/crosscutting-summary.json) |
| **多阶段镜像与 SDK 集成** | `demo-app` 多阶段镜像 `9.20 MiB`（较单阶段 `490.83 MiB` 缩减 **`98.13%`**）；真实 Docker Engine `29.10.1 / API 1.57` 集成测试全绿 | `make image-verify docker-integration` |

---

## 快速上手与一键验证

完整单机部署、`systemd` 托管、CLI 操作与故障排障请直接阅读 **[快速上手与单机运维手册](docs/operations/quickstart-and-runbook.md)**。

### 本地与 CI 复现命令

```bash
# 1. 新工作树启用本地路径门禁钩子（每个工作树独立执行）
git config extensions.worktreeConfig true
git config --worktree core.hooksPath .githooks

# 2. 一键执行无 Docker 依赖的全部本地门禁（vet / build / thin-client / race / hooks / infra / contracts）
make verify-local

# 3. 真实 Docker Engine SDK 集成与多阶段镜像体积校验
make docker-integration image-verify

# 4. 真实四组件栈全量演练（需先按运维手册临时放行 172.30.0.0/24 -> 172.30.0.1:9081）
make drill
make drill-matrix
```

---

## 文档导航（SSOT）

| 内容 | 唯一入口 |
| :--- | :--- |
| 单机部署、CLI 使用、演练复现与故障排障 | [快速上手与单机运维手册](docs/operations/quickstart-and-runbook.md) |
| 产品目标、范围边界、验收标准与环境实测基线 | [阶段一：需求与验收](docs/spec/stage1-scope-and-acceptance.md) |
| 架构设计、模块边界、技术契约与契约交付台账 | [阶段二：架构与契约](docs/spec/stage2-architecture-and-contracts.md) |
| 关键架构决策（ADR-001 ～ ADR-025） | [ADR 索引](docs/adr/README.md) |
| 原始探针输出与阶段四全量实测证据 | [验证证据目录](docs/verification/) |
| 版本变更日志 | [CHANGELOG.md](CHANGELOG.md) |
| AI 协作红线、代码边界与验证命令 | [AGENTS.md](AGENTS.md) |

---

## SDLC 阶段划分

| 阶段 | 核心交付 | 状态 |
| :--- | :--- | :--- |
| 一 · 需求与范围 | 业务目标、Non-Goals、质量门槛与 `S1～S13` 验收场景 | 已完成 |
| 二 · 架构与设计 | 模块职责、7 态 10 边状态机、4 表 DDL、OpenAPI/Schema 契约 | 已完成 |
| 三 · 实现与单测 | 控制面、Docker/Nginx/SQLite/观测适配器、CLI 与单元测试 | 已完成 |
| 四 · 验证与审查 | 竞态测试、28/28 真机实栈验收、横切验证与只增证据归档 | 已完成 |
| 五 · 发布与交付 | 运维手册、CI 与一键复现核验、发布清单与授权推送 | 已完成 |
| 六 · 运行与维护 | 线上监控诊断、故障复盘与回归反哺 | **当前阶段** |

> 状态维护原则与文档职责划分见 [ADR-018](docs/adr/0018-sdlc-only-document-structure.md)。

---

## 开源许可

本项目采用 [Apache License 2.0](LICENSE) 开源许可协议。
