# ADR-015：代码同源契约（SSOT）与研发协作门禁

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **作用范围**：正式代码契约、常驻规约、任务协议、Git 门禁钩子与独立工作树
- **关联决策**：[ADR-001](0001-baseline-and-evidence.md)、[ADR-017](0017-repository-local-progress-source.md)、[ADR-018](0018-sdlc-only-document-structure.md)（[ADR-016](0016-review-gates-and-nondestructive-recovery.md) 仍为 `Proposed`）
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。
- **后续决策**：[ADR-019](0019-human-controlled-shared-contract-changes.md) 已获人工验收，替代第 4 项的路径提交边界并补充第 6 项的合并检查；其余决策保持有效。

## 背景与依据

接口签名、数据结构与配置约束需要在业务编码前先行明确，并由编译器或 Schema 校验器自动校验。同时，协作规约、阶段交付进度、代码契约与实测证据应当各司其职，避免多处重复维护导致文档与代码脱节。

## 决策内容

| 内容类别 | 唯一事实源（SSOT）与维护边界 |
| :--- | :--- |
| **正式技术契约** | Go 接口与类型定义、SQL DDL、OpenAPI/JSON Schema、配置结构体与 `config.yaml` 样例；不在 Markdown 文档中手写重复的函数签名或表字段副本。 |
| **协作规约与决策** | `AGENTS.md`、`CLAUDE.md`、`.agents/protocols/`、`.githooks/`、`docs/adr/`；常驻规约保持精简稳定，不记录动态进度。 |
| **SDLC 阶段文档** | `README.md` 提供全局导航；阶段一文档维护需求范围与验收标准，阶段二文档维护架构设计与契约交付状态（详见 [ADR-018](0018-sdlc-only-document-structure.md)）。 |
| **实测证据与临时草稿** | 实测证据归档在 `docs/verification/`（只增不删）；临时草稿与跨会话交接卡放在 `.scratch/` 或 `.agent/`，由 `.gitignore` 忽略。 |

1. **契约先行（Contract-First）**：阶段二交付最小 `go.mod`、领域接口与类型、SQL DDL、Schema、配置样例及测试设计，所有契约产物必须可通过编译或格式校验（注：契约编译通过仅代表设计完成，不代表业务功能已实现）。
2. **代码与测试同步交付**：阶段三按模块交付实现代码与配套单元测试；核心领域逻辑与缺陷修复先写失败测试断言再做最小实现，适配层完成后运行静态检查与 `-race` 竞态测试。
3. **主分支默认全绿**：`main` 分支的默认检查必须保持全绿。尚未实现功能的验收测试组织方案须在阶段二出口前明确裁决；在 [ADR-016](0016-review-gates-and-nondestructive-recovery.md) 获人工正式采纳前，不将其构建标签方案作为默认执行要求。
4. **物理工作树隔离与路径门禁**：自阶段二起，所有研发改动必须在独立 `git worktree` 的 `ai/*` 分支上推进；根规约、任务协议、钩子、ADR、阶段规格及验证证据均受 `.githooks/pre-commit` 保护。每个新建工作树须单独启用并校验门禁钩子。
5. **非破坏性回退与两轮熔断**：测试或命令失败时先保留命令、退出码、日志与差异；回退时仅撤销本任务可明确归属的改动，严禁覆盖用户原有工作。同一问题连续 2 轮修改仍未收敛时立即停止叠加修改并转入交接。
6. **候选合并树验证**：分支合入 `main` 前，须在 `--no-ff --no-commit` 生成的候选合并树上依次检查变更范围、受保护路径、`Modified Assertions`、全部适用测试及人工代码走查（完整流程见[协议 D](../../.agents/protocols/safe-exec-and-handoff.md)）。
7. **集成演练与可复现交付**：阶段四/五通过零 502 压测、六类故障演练及真实制品数据完成集成验收，并交付 Makefile、CI 流水线、运行文档与一键复现入口；运行维护期暴露的缺陷统一转化为回归测试。

## 核验边界

- `AGENTS.md` 控制在 60 行以内，`CLAUDE.md` 引用 `@AGENTS.md`，四份任务协议、可执行的 `.githooks/pre-commit` 及 `.githooks/tests/test_pre_commit.py` 回归测试均已就位。
- Git pre-commit 钩子仅在暂存提交环节生效，不能替代操作系统级权限隔离或人工合并审查。
- Go 工具链验证命令自阶段二 `go.mod` 落盘起生效；门禁钩子自测通过仅证明 Git 提交防护正常，不代表产品功能测试通过。
