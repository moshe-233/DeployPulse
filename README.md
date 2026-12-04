# DeployPulse

面向非 Kubernetes 单机与轻量容器托管场景的自动化发布、故障留证与防雪崩回滚平台。

v1 采用宿主机原生单实例 `deploypulsed` 配合 Docker Compose 四组件（Nginx、Prometheus、Alertmanager、Grafana），技术栈为 Go、Docker Engine SDK、SQLite、Python/Bash 与 GitHub Actions。

## 当前阶段与文档入口

**当前处于 SDLC 阶段五（发布与交付）。** 阶段四全量 28/28 实栈验收、横切检查（`C01`～`C08`）、Docker Engine SDK 集成与多阶段镜像校验均已通过并归档至 [2026-12-04 阶段四验收总览](docs/verification/2026-12-04/stage4-acceptance-summary.json)；阶段五聚焦交付文档、一键复现核验与发布准备（远端推送仍须用户单独授权）。

| 内容 | 唯一入口 |
| :--- | :--- |
| 产品目标、范围边界、验收标准与环境实测证据 | [阶段一：需求与验收](docs/spec/stage1-scope-and-acceptance.md) |
| 架构设计、模块边界、技术契约与当前交付状态 | [阶段二：架构与契约](docs/spec/stage2-architecture-and-contracts.md) |
| 关键架构决策与变更理由 | [ADR 索引](docs/adr/README.md) |
| AI 协作红线、代码边界与验证命令 | [AGENTS.md](AGENTS.md) |
| 原始探针输出与实测报告 | [验证证据目录](docs/verification/) |

## SDLC 阶段划分

项目按以下六个阶段推进；各阶段支持反馈迭代，单元测试与代码审查贯穿每次变更，无需等全部编码结束后再集中验证。

| 阶段 | 核心交付 |
| :--- | :--- |
| 一 · 需求与范围 | 明确业务目标、Non-Goals、质量门槛与可自动验证的验收场景 |
| 二 · 架构与设计 | 确定模块职责、状态机、数据模型、接口与配置设计，落盘可校验契约 |
| 三 · 实现与单测 | 按既定契约拆解任务，代码实现与单元测试同步交付 |
| 四 · 验证与审查 | 持续执行静态检查、竞态测试、集成验收与人工代码审查 |
| 五 · 发布与交付 | 汇总压测与故障演练证据，完善 CI、运行文档与一键复现入口 |
| 六 · 运行与维护 | 监控诊断与故障复盘，将线上缺陷转化为回归测试并反哺设计 |

> **状态维护原则**：本页仅标识当前所处阶段，整个阶段完成后再推进；具体产物进度统一在当前阶段文档的交付表中维护。文档职责划分见 [ADR-018](docs/adr/0018-sdlc-only-document-structure.md)，日常研发与协作以仓内 SDLC 文档及生效 ADR 为准。

## 开发与验证

每个 Git 工作树需独立启用本地路径门禁钩子。当前阶段可直接运行以下命令：

```bash
git config extensions.worktreeConfig true
git config --worktree core.hooksPath .githooks
git config --show-origin --get core.hooksPath
python3 .githooks/tests/test_pre_commit.py -v
git status --short
```

待阶段二 `go.mod` 与 Go 源码落盘后，通过 `go vet ./...` 与 `go test -v -race ./...` 执行静态检查与竞态测试，并如实记录输出。独立工作树创建、候选合并验证、人工审查及安全清场流程见[协议 D](.agents/protocols/safe-exec-and-handoff.md)。

宿主环境实测证据与验证边界见阶段一文档，后续测试产物统一归档至 `docs/verification/`。计划公开仓库地址为 `github.com/moshe-233/DeployPulse`，仅在发布交付阶段经用户明确授权后执行远端推送。
