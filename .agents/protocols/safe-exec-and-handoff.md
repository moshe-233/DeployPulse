# 协议 D：环境安全与多智能体物理隔离 (SAFE_EXEC_AND_HANDOFF)

1. **预检先行与非交互式 Shell**：破坏性或迁移命令执行前先用其支持的 `--dry-run` 或只读方式预览影响；无预览能力时先说明具体范围。按命令能力使用非交互参数，不把 `--yes` 当作授权。退出前仅清理本任务创建且可明确归属的临时文件与后台进程，保留用户既有 `.scratch/` 内容、失败证据与交接材料。
2. **物理工作区隔离**：严禁在同一个 Git 工作树（working tree）中并行运行多个具有写权限的 Agent。每一个并发 Agent 必须运行在独立的 `git worktree` 物理隔离目录中（`git worktree add ../wt-<task> -b ai/<task>`）。
3. **结构化交接状态卡**：跨会话进行任务交接时，在仓库中写入 `.agent/HANDOFF.md`（已由 `.gitignore` 忽略，不进入 `main`），仅包含以下五项：`基础提交号 (Base Commit)`、`已验证通过的命令及退出码 (Verified Commands & Exit Codes)`、`已修改文件清单 (Modified Files)`、`已知脆弱区域 (Known Fragile Areas)`、`下一步可被证伪的目标 (Next Falsifiable Objective)`。

## 候选合并验证与清场

以下为阶段二起的人工主终端流程；将 `task-name` 换成实际任务名。创建任务前先确认 `main` 已提交且工作区干净。在新工作树重复启用钩子；旧工作树须先同步规约后再执行新流程。

```bash
# 2. 从已审查的 main 创建独立任务工作树
git worktree add ../DeployPulse-wt-task-name -b ai/task-name main
git -C ../DeployPulse-wt-task-name config --worktree core.hooksPath .githooks
```

任务分支完成并提交后，回到 `main` 所在工作树并确认当前分支为 `main`。用下列命令同时检查被忽略文件；普通 `git status` 为空仍可能有被忽略的本地内容被合并覆盖。将适合入库的改动单独提交，其余内容（含忽略文件）移出保全，禁止直接删除；必须等输出为空才准备候选合并结果。逐步检查，任一步失败都停止后续命令：

```bash
git status --porcelain=v1 -uall --ignored=matching
```

```bash
# 3. 生成候选合并树，尚不创建合并提交
git merge --no-ff --no-commit ai/task-name
git diff --cached --stat
git diff --cached -- AGENTS.md CLAUDE.md docs/ .agents/ .githooks/

# 4. 在该候选结果上验证（Go 命令自 go.mod 落盘起生效）
python3 .githooks/tests/test_pre_commit.py -v
go vet ./...
go test -v -race ./...
```

阶段五演练脚本落地后，也须在此候选结果上、合并提交之前运行集成验收：

```bash
python3 scripts/bench_zero_502.py
bash scripts/e2e_drill.sh
```

未实现测试的处理方式以阶段二最终采纳的策略为准；不得将失败测试伪装为通过或默认采纳待审提案。人工检查受保护路径、`Modified Assertions`、状态机/锁/资源释放与协议 C 后，才能执行下面的合并提交。失败时保留任务分支和证据；需中止候选合并时，仅在确认合并前干净且之后没有用户新增改动后执行 `git merge --abort`。

```bash
# 5. 仅在所有适用门禁及人工审查通过后创建合并提交
git commit
git merge-base --is-ancestor ai/task-name main
git status --porcelain=v1 -uall
git -C ../DeployPulse-wt-task-name status --porcelain=v1 -uall
```

仅当合并提交成功、祖先检查退出 `0` 且两个工作树状态均为空后清场；若工作树内有需保留的忽略文件，先移出保存。安全删除命令失败时保留现场，禁止加 `--force` 或 `-D`：

```bash
git worktree remove ../DeployPulse-wt-task-name
git branch -d ai/task-name
```
