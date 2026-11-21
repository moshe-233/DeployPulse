# 协议 D：环境安全与多智能体物理隔离 (SAFE_EXEC_AND_HANDOFF)

1. **操作预检与非交互执行**：执行破坏性或迁移类命令前，先用 `--dry-run` 或只读命令预览影响范围；不支持预览时须事先说明影响面。命令行优先使用非交互参数，不得将 `--yes` 视为越权许可。任务退出前，仅清理本任务创建且归属明确的临时文件与后台进程，保留用户原有的 `.scratch/` 内容、失败证据及交接材料。
2. **工作树物理隔离**：严禁在同一个 Git 工作树（working tree）中并行运行多个带写权限的 Agent。每个并发写任务必须在独立的 `git worktree` 中执行（如 `git worktree add ../wt-<task> -b ai/<task>`）。
3. **跨会话交接卡**：跨会话交接时，在 `.agent/HANDOFF.md`（已由 `.gitignore` 忽略，不进 `main`）中仅记录五项核心信息：`基础提交号 (Base Commit)`、`已验证通过的命令及退出码 (Verified Commands & Exit Codes)`、`已修改文件清单 (Modified Files)`、`已知脆弱区域 (Known Fragile Areas)`、`下一步可证伪目标 (Next Falsifiable Objective)`。

## 共享契约受控变更

共享定义与普通实现分开存放；新增或迁移共享定义时同步更新[保护清单](../../.githooks/protected-paths)。首次冻结与后续变更均按以下三步执行：

1. **提出候选**：确认确需改约后，提供基于 `main` SHA 的完整差异（含新增文件）、修改原因、影响及验证结果；候选补丁保存在任务 `.scratch/`，不提交到开发分支。涉及兼容性、数据迁移或冻结断言时补充相应说明；独立工作可继续。
2. **验收与提交**：人工明确批准后，在主工作树 `main` 仅应用已批准差异，适用检查全绿后独立提交；仅获暂存授权时不得提交。只有候选内容、影响或验证结论实质变化时才重新验收，无关主线变化不重复审批。
3. **同步与复验**：保留补丁与证据，仅清理本任务的候选差异，在干净任务工作树中用 `git rebase main` 同步；核对受保护文件与 `main` 一致并复验。契约冲突或旧分支含契约提交时停止自动处理，交人工确认。

钩子只限制提交，不能代替人工验收；快进与变基不保证触发钩子，功能合并须按下节验证。

## 候选合并验证与安全清场

自阶段二起，人工主终端按以下流程创建分支、验证候选合并树并完成清场（将 `task-name` 替换为实际任务名）。任何一步失败均须停止后续步骤，保留现场排查。

### 1. 创建独立任务工作树

确认 `main` 已提交且工作区干净后，创建独立工作树并启用门禁钩子（已有旧工作树需先同步最新规约）：

```bash
git worktree add ../DeployPulse-wt-task-name -b ai/task-name main
git config extensions.worktreeConfig true
git -C ../DeployPulse-wt-task-name config --worktree core.hooksPath .githooks
```

### 2. 检查主工作树基线（含被忽略文件）

任务分支开发并提交完毕后，切回 `main` 所在工作树并确认当前分支为 `main`。使用以下命令同时检查未跟踪与被忽略文件（普通 `git status` 为空时，被忽略的本地文件仍可能在合并时被同名文件覆盖）：

```bash
git status --porcelain=v1 -uall --ignored=matching
```

将应入库的改动先行提交，其余本地文件（含被忽略文件）移出工作区妥善保存，严禁直接删除。**必须确认上述命令输出完全为空后，方可继续。**

### 3. 生成候选合并树并执行门禁验证

检查整个候选合并树相对当前 `main` 的暂存差异；受保护路径须零差异，否则停止合并并转入受控流。Go 命令自 `go.mod` 落盘起生效：

```bash
git merge --no-ff --no-commit ai/task-name
git diff --cached --stat
.githooks/pre-commit --check-integration

python3 .githooks/tests/test_pre_commit.py -v
go vet ./...
go test -v -race ./...
```

进入阶段五演练脚本落地后，还须在正式提交合并前运行端到端压测与故障演练：

```bash
python3 scripts/bench_zero_502.py
bash scripts/e2e_drill.sh
```

> **注意**：未实现功能的测试组织方式以阶段二最终裁决为准，严禁将失败测试伪装为通过或默认套用待审提案。若验证失败，保留任务分支与证据；确需中止候选合并时，仅在确认合并前基线干净且期间无新增用户改动的前提下执行 `git merge --abort`。

### 4. 人工审查、提交合并与工作树清场

完成受保护路径、`Modified Assertions`、状态机/锁/资源释放及[协议 C](audit-and-harden.md) 人工审查后，提交合并并验证两边工作树状态；候选内容变化须重新验证：

```bash
git commit
git merge-base --is-ancestor ai/task-name main
git status --porcelain=v1 -uall
git -C ../DeployPulse-wt-task-name status --porcelain=v1 -uall
```

仅当合并提交成功、`merge-base` 校验返回 `0` 且两个工作树均无未处理改动时（若任务工作树内有需保留的忽略文件，先移出保存），执行安全清场。若删除命令报错则保留现场排查，**严禁追加 `--force` 或 `-D` 强删**：

```bash
git worktree remove ../DeployPulse-wt-task-name
git branch -d ai/task-name
```
