# AGENTS.md

> DeployPulse 常驻协作规约。先读 [README](README.md) 的当前 SDLC 阶段，再读当次相关的[阶段一需求](docs/spec/stage1-scope-and-acceptance.md)或[阶段二设计](docs/spec/stage2-architecture-and-contracts.md)，按需查 [ADR 索引](docs/adr/README.md)。严禁跨当前会话指定的阶段与写集合越界实现。

## 1. 工具链与验证命令
*(Go 命令自 SDLC 阶段二初始化 `go.mod` 起生效)*
- **启用当前工作树路径门禁钩子**：`git config extensions.worktreeConfig true` 后执行 `git config --worktree core.hooksPath .githooks`；每个工作树分别启用。
- **门禁自身回归**：`python3 .githooks/tests/test_pre_commit.py -v`
- **依赖 / 静态检查**：`go mod download` · `go vet ./...`
- **单包测试（首选）**：`go test -v -race ./internal/<pkg>/...`
- **全量竞态测试**：`go test -v -race ./...`

## 2. 架构与边界不变量
- **包级依赖边界**：
  - `cmd/deploypulse` 为纯 HTTP 薄客户端，禁导入 `github.com/moby/moby/client`、SQLite 驱动与 `internal/store`。
  - `internal/config` 禁反向导入 `internal/deploy`、`internal/store`、`internal/docker`、`internal/api`。
  - `internal/store` 与 `internal/docker` 禁反向导入 `internal/deploy`、`internal/api`。
  - 生产路径必须直连真实 Docker Engine SDK（`github.com/moby/moby/client`，禁 CLI 包装/Mock），严守 7 态 10 边、SQLite 4 表（`sqlite_version() >= 3.51.3` + 连接级 WAL/`busy_timeout >= 5000`）与 `ADR-002` Non-Goals。
- **受保护只读路径**：`ai/*` 分支严禁修改 `AGENTS.md`、`CLAUDE.md`、`.agents/protocols/`、`.githooks/`、`docs/adr/`（Append-Only，变更须新增 `Superseding` ADR 并经人工审批）、`docs/spec/` 及 `docs/verification/`（只增不删）。
- **依赖与隔离红线**：未经当前会话显式批准禁增 `go.mod` 依赖、禁 `@latest`；阶段二起所有研发改动必须在独立 `git worktree` 的 `ai/*` 分支推进，草稿仅放 `.scratch/` 不进 `main`。
- **阶段与证据**：仅使用 SDLC；README 记录当前阶段，产物状态仅维护于当前阶段文档并关联 `docs/verification/` 实证。协作依据以仓库内 SDLC 文档与有效 ADR 为准；文档组织见 [ADR-018](docs/adr/0018-sdlc-only-document-structure.md)。

## 3. 核心工程纪律
1. **证据重于推测**：引用存量代码必附 `path/to/file:line`；禁编造或外推未实测指标。修改前记录暂存、未暂存与未跟踪文件基线；临时探针仅撤销本任务引入的差异，保留用户原有工作，禁用整文件 `checkout/restore` 或 `reset --hard` 作通用清场。
2. **按比例验证与熔断**：核心领域逻辑与 Bugfix 先锁红灯再做最小实现；适配层实现后跑 `vet`/`test -race`。连续 2 轮未收敛即停止叠加修改、保留失败证据与交接；仅在能明确归属时撤销本任务差异，否则保留现场说明。主分支默认检查全绿，待实现测试策略作为阶段二未决项裁决，不默认采用提案或将失败记为通过。
3. **断言与错误完整性**：禁吞错或填 `0` 伪造不可读 `/proc` 数据（须标 `unavailable`）；禁删弱既有测试断言，合法需求变更须单列 `Modified Assertions` 独立审查段。
4. **最小 Diff 与 SSOT**：遵循相邻风格，禁夹带无关重构；接口/DDL/配置以代码与 Schema 为唯一事实源，禁手写双份 Markdown 契约。

## 4. 按需动态任务协议
- 勘探选型：[investigate-and-design.md](.agents/protocols/investigate-and-design.md) · 故障重构：[surgical-change.md](.agents/protocols/surgical-change.md)
- 审查质保：[audit-and-harden.md](.agents/protocols/audit-and-harden.md) · 隔离交接：[safe-exec-and-handoff.md](.agents/protocols/safe-exec-and-handoff.md)
