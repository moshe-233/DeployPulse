# AGENTS.md

> DeployPulse 常驻研发与 AI 协作规约。开始工作前请先阅读 [README](README.md) 确认当前 SDLC 阶段，再查阅[阶段一需求](docs/spec/stage1-scope-and-acceptance.md)或[阶段二设计](docs/spec/stage2-architecture-and-contracts.md)，按需检索 [ADR 索引](docs/adr/README.md)。严禁跨越当前会话指定的阶段或写集合实现。

## 1. 工具链与验证命令
*(Go 相关命令自阶段二初始化 `go.mod` 起生效)*
- **启用当前工作树门禁钩子**：先执行 `git config extensions.worktreeConfig true`，再执行 `git config --worktree core.hooksPath .githooks`（每个工作树需单独配置）。
- **门禁钩子自测**：`python3 .githooks/tests/test_pre_commit.py -v`
- **依赖与静态检查**：`go mod download` · `go vet ./...`
- **单包竞态测试（开发首选）**：`go test -v -race ./internal/<pkg>/...`
- **全量竞态测试**：`go test -v -race ./...`

## 2. 架构与协作边界
- **包级依赖约束**：
  - `cmd/deploypulse` 是纯 HTTP 薄客户端，严禁导入 `github.com/moby/moby/client`、SQLite 驱动或 `internal/store`。
  - `internal/config` 严禁反向导入 `internal/deploy`、`internal/store`、`internal/docker`、`internal/api`。
  - `internal/store` 与 `internal/docker` 严禁反向导入 `internal/deploy`、`internal/api`。
  - 生产代码必须直连真实 Docker Engine SDK（`github.com/moby/moby/client`，禁止封装 CLI 或使用 Mock），严格遵守 7 态 10 边状态机、SQLite 4 张核心表（`sqlite_version() >= 3.51.3`，全连接启用 WAL 与 `busy_timeout >= 5000`）及 `ADR-002` Non-Goals 边界。
- **受保护路径**：以 [.githooks/protected-paths](.githooks/protected-paths) 为准；所有非 `main` 分支（含 `ai/stage2-contracts`）及 detached HEAD 禁止提交受保护路径的任何变更。ADR 保持 Append-Only，证据只增不删。
- **共享契约受控变更**：首次冻结与后续调整均须经人工验收，在主工作树 `main` 独立受控提交；候选准备与回同步见[协议 D](.agents/protocols/safe-exec-and-handoff.md)。严禁绕过门禁或随功能合并夹带契约变更。
- **依赖与工作树隔离**：未经当前会话明确批准，禁止新增 `go.mod` 依赖，严禁使用 `@latest`。自阶段二起，普通研发在独立 `git worktree` 的 `ai/*` 分支推进；主工作树固定为 `main`，仅承接受控变更及已验收的集成。临时草稿仅放 `.scratch/`，不合入 `main`。
- **阶段与单一进度源**：统一遵循 SDLC 流程（见 [ADR-018](docs/adr/0018-sdlc-only-document-structure.md)）。`README.md` 仅标识当前阶段；交付状态仅在当前阶段文档维护，并关联 `docs/verification/` 中的实测证据。

## 3. 核心工程纪律
1. **实证优先与基线保护**：引用存量代码须附 `path/to/file:line`，禁止编造或外推未实测指标。动手前先记录 HEAD、暂存、未暂存与未跟踪文件基线；清理临时改动时只撤销本任务引入的差异，保留用户原有改动，禁用整文件 `git checkout/restore` 或 `git reset --hard`。
2. **按比例验证与两轮熔断**：核心领域逻辑与缺陷修复先写失败测试再做最小实现；适配层完成后运行 `go vet` 与 `go test -race`。同一问题连续 2 轮修改未收敛时立即停止叠加改动，保留失败现场与证据进行交接；仅撤销能明确归属本任务的改动。`main` 分支默认检查必须全绿；未实现功能的测试组织策略在阶段二裁决前不默认采用待审提案，也严禁将失败测试伪装为通过。
3. **错误与断言完整性**：严禁吞错，不可读的 `/proc` 数据须显式标记 `unavailable`（禁止填 `0` 伪造）；禁止删减或弱化既有测试断言，因合法需求变更调整断言时须在提交说明中单列 `Modified Assertions` 供人工审查。
4. **最小改动与单一事实源（SSOT）**：保持相邻代码风格，禁止夹带无关重构。接口签名、DDL、配置与 Schema 以代码和正式定义为唯一事实源，不在 Markdown 文档中手写重复副本。

## 4. 按需任务协议
- 勘探与选型：[investigate-and-design.md](.agents/protocols/investigate-and-design.md) · 排障与重构：[surgical-change.md](.agents/protocols/surgical-change.md)
- 代码审查与测试强化：[audit-and-harden.md](.agents/protocols/audit-and-harden.md) · 物理隔离与合并交接：[safe-exec-and-handoff.md](.agents/protocols/safe-exec-and-handoff.md)
