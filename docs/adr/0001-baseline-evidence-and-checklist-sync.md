# ADR-001：干净 `main` 基线、P0 原始机测证据保留与外部清单双同步规则

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q01`（来源：`D-S1`）
- **作用范围**：仓库基线治理、`docs/development-guide.md`、`docs/verification/2026-11-19/`、`AGENTS.md`
- **不可变声明**：本文档遵循 Append-Only 纪律，一经采纳不可直接覆盖修订；后续变更须新增 `Superseding` ADR。

---

## 一、背景与事实依据

1. 在 2026-11-19 首轮调研建仓（初始提交 `438dc1e`）后，工作区曾以未提交状态合并精简多份阶段文档（10 处未提交改动：`3M + 7D`），导致 4 份原始机测实证文件被整批删除：
   - `docs/verification/2026-11-19/environment.json`（含工具完整 `stdout/stderr/exit_code` 及 Docker Engine `29.9.3` 返回的 `"Module": "github.com/moby/moby/v2"`、`containerd v2.4.2`、`runc 1.5.3`）
   - `docs/verification/2026-11-19/container-probe-initial.json`（初次宿主 PID `147425` 读取 `/proc` 报 `ENOENT` 原文）
   - `docs/verification/2026-11-19/container-probe.json`（二次宿主 PID `147892` 报 `ENOENT`、`memory_samples: []` 及真实 `OOMKilled=true / ExitCode=137` 完整 `inspect`）
   - `docs/verification/2026-11-19/container_probe.py`（72 行一次性环境探测脚本）
2. 同时，摘要合并过程中遗漏了 `438dc1e:docs/research/2026-11-19-feasibility.md` 中的 11 条上游官方文档链接、6 项关键工程语义（Nginx 三事实分离、零 502 覆盖流量模型边界、`/proc/<pid>/net/tcp` 为 netns 视图、环形采样不承诺固定帧数且须记元信息、普通用户宿主采样权限未测项、GitHub 404 严谨口径），以及 `438dc1e:docs/development-guide.md:6` 的上位外部清单指针（而 `d9a4818:AGENTS.md:19` / 现 `AGENTS.md:20` 仍要求双清单同步）。
3. 依据 SDLC 协作规范，进入阶段二建 `worktree` 前，`main` 必须保持干净且原始机测证据可审计追溯。

---

## 二、最终裁决（冻结不变量）

1. **单入口指引 + 原始机测证据永久保留**：
   - 保留合并精简后的单入口文档 `docs/development-guide.md`（不恢复已整合的 `docs/progress.md`、`docs/research/2026-11-19-feasibility.md`、`docs/verification/2026-11-19-p0.md`）；
   - 无损恢复并永久保留 `docs/verification/2026-11-19/` 下全部 4 份原始机测证据，在 `docs/development-guide.md` 第五节以相对路径引用；后续任何阶段的实测 JSON/日志证据均遵守「只增不删」审计纪律。
2. **遗漏语义与溯源链接完整补回**：
   - 全部 6 项工程语义与 11 条上游官方文档链接均已回填至 `docs/development-guide.md`（已在基线提交 `d9a4818` 落盘验收）。
3. **上位外部清单双同步契约**：
   - 恢复 `docs/development-guide.md` 顶部上位依据指向本地《`运维开发-能力与项目补全纠偏清单.md`》；
   - 每次阶段子项或出口验收变更时，同步更新仓库内 `docs/development-guide.md` 与外部《纠偏清单》，若存在差异必须显式说明；个人简历材料仍保留在本地资料库，不纳入本仓库。
4. **文档四分层演进**：
   - `AGENTS.md` 作为常驻根规约严格控制在 `< 60` 行；
   - 不可变架构裁决统一沉淀在受保护的 `docs/adr/`（Append-Only），与动态阶段进度及原始实测证据物理分层。

---

## 三、备选方案与三维权衡表

| 方案 | 改动影响半径 | 潜在失效模式 | 回滚成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：单入口 `docs/development-guide.md` + 恢复 4 份原始实证 + 补回语义/链接/外部清单同步 + 拆出 `docs/adr/` | 仅影响 `docs/`、`AGENTS.md`、`README.md`；零代码影响 | 需人工/流程保证仓库清单与外部清单同步，偶发漏同步需审计核查 | 极低（纯文档 Commit `d9a4818` 可单条 `git revert`） |
| **方案 B（否决）**：整批回滚 10 处改动回到 `438dc1e` 多文件结构 | 恢复 3 份分散 Markdown，增加后续同步面 | 进度与调研散落 4 个文件，长上下文下极易出现多处进度漂移 | 低（`git checkout`） |
| **方案 C（否决）**：删除原始 JSON 仅留文本摘要，并取消外部清单同步 | 最小化仓库文件数 | 丧失原始命令输出与错误栈的可审计性，违反证据驱动纪律且与用户外部总表脱节 | 中（需从旧 Commit 找回被删实证） |

---

## 四、可证伪验收锚点

1. `git log --oneline -n 2` 包含独立干净的 Q01 基线提交 `d9a4818`（`docs: restore P0 raw evidence and consolidate clean baseline (Q01)`），提交后 `git status --porcelain` 为空。
2. `docs/verification/2026-11-19/` 下 4 个文件全部存在且与 `438dc1e` 逐字节一致（`git diff 438dc1e d9a4818 -- docs/verification/2026-11-19/` 为空）。
3. `docs/development-guide.md` 顶部含上位外部清单同步说明，第四节含 11 条上游官方文档链接，第五节含 4 份原始实证相对链接、`Module: github.com/moby/moby/v2` 与 PID `147425`/`147892` `ENOENT` 记录，且 `DP-P0` 出口与 `DP-1.2`～`DP-1.5` 均未误勾选。

---

## 五、未实测假设显式声明

- 本 ADR 仅解决文档基线卫生与证据可追溯问题，**不代表 `DP-P0` 出口已通过**，亦不代表任何业务代码、SDK 连通或压测指标已实测。
- 外部《运维开发-能力与项目补全纠偏清单.md》位于仓库外本地路径，其同步动作需在后续每次阶段验收时由协同流程显式执行并核验差异。
