# DeployPulse

面向非 Kubernetes 单机与轻量容器托管场景的容器化服务自动化发布、可观测留证与防雪崩回滚平台。

v1 使用宿主原生单实例 `deploypulsed` 与 Compose 四组件（Nginx、Prometheus、Alertmanager、Grafana），技术栈为 Go、Docker Engine SDK、SQLite、Python/Bash 与 GitHub Actions。

## 当前阶段与阅读入口

**当前处于 SDLC 阶段二：架构设计与契约准备，尚未通过阶段二出口。** 阶段一范围与验收基线、宿主环境验证已完成；具体产物状态见阶段二交付表。

| 要了解的内容 | 唯一入口 |
| :--- | :--- |
| 产品目标、范围、验收标准与环境证据 | [阶段一：需求与验收](docs/spec/stage1-scope-and-acceptance.md) |
| 架构、模块边界、技术契约与当前产物状态 | [阶段二：架构与契约](docs/spec/stage2-architecture-and-contracts.md) |
| 关键决策及变更理由 | [ADR 索引](docs/adr/README.md) |
| AI 协作边界与验证命令 | [AGENTS.md](AGENTS.md) |
| 原始命令输出和实测报告 | [验证证据目录](docs/verification/) |

## SDLC 工作方式

采用需求、设计、实现、验证、交付和运行维护的常见生命周期分工；阶段可反馈迭代，单元测试和审查贯穿变更，不要求等全部编码完才验证。

| 阶段 | 交付重点 |
| :--- | :--- |
| 一 · 需求与范围 | 明确目标、Non-Goals、质量要求与可验证验收场景 |
| 二 · 架构与设计 | 确定模块、数据、接口、配置和验证设计，交付可校验契约 |
| 三 · 实现与单测 | 按已确定契约拆当次任务，代码与有效测试一起交付 |
| 四 · 验证与审查 | 持续执行静态/竞态/集成检查、验收场景和人工审查 |
| 五 · 发布与交付 | 汇总真实压测/故障演练证据，完成 CI、运行说明与可复现交付 |
| 六 · 运行与维护 | 观测、诊断和复盘，将缺陷转为回归测试，将需求变化反馈到设计 |

这里只维护当前阶段；产物状态仅记当前阶段文档的交付表。完成整个阶段后再更新本页，详细实施任务按当次工作范围制定。文档职责见 [ADR-018](docs/adr/0018-sdlc-only-document-structure.md)，协作依据以仓库内 SDLC 文档与有效 ADR 为准。

## 开发与验证

每个工作树单独启用门禁；以下命令当前可运行：

```bash
git config extensions.worktreeConfig true
git config --worktree core.hooksPath .githooks
git config --show-origin --get core.hooksPath
python3 .githooks/tests/test_pre_commit.py -v
git status --short
```

产品 Go 模块落盘后，使用 `go vet ./...` 与 `go test -v -race ./...`，按实际输出记录结果。工作树创建、候选合并验证、人工审查与安全清场见[协议 D](.agents/protocols/safe-exec-and-handoff.md)，只在对应步骤具备前提时执行。

宿主环境证据与产品验证边界见阶段一，后续实测结果归档于验证证据目录。计划公开仓库为 `github.com/moshe-233/DeployPulse`，公开推送在发布交付时单独执行。
