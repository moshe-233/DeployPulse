# ADR-001：仓库基线与验证证据管理

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q01`
- **作用范围**：仓库基线、`docs/verification/`、官方技术参考边界
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。

## 背景与依据

架构设计与验收结论必须能追溯到实际执行的命令、原始输出与对应软件版本。文字摘要不能替代原始实测数据，一次性的宿主机环境探针结果也不能直接等同于产品业务功能已完成。

## 决策内容

1. **原始证据只增不删**：所有环境探针、JSON 报告、日志与验证脚本统一归档在 `docs/verification/`，后续实测按日期追加记录；严禁编造、删减或仅用文字摘要替代原始数据。
2. **如实记录验证上下文**：每次验证须完整记录执行日期、运行上下文（宿主机或受限沙盒）、执行命令、退出码与真实输出；严格区分“通过”、“失败”与“未执行”，局部子项通过不得记为阶段出口通过。
3. **保护工作区基线**：动手修改前先记录 `HEAD`、暂存区、未暂存区及未跟踪文件基线，保留用户已有工作；分支合并须按[协议 D](../../.agents/protocols/safe-exec-and-handoff.md)在候选合并树上完成验证并通过人工审查。
4. **明确文档引用边界**：[阶段一文档](../spec/stage1-scope-and-acceptance.md)负责引用宿主环境证据与验收标准，[阶段二文档](../spec/stage2-architecture-and-contracts.md)负责关联正式契约与官方技术文档；上游官方文档仅作设计依据，实际运行兼容性以本项目实测为准。
5. **精简常驻规约**：`AGENTS.md` 仅维护常驻协作约束（控制在 60 行以内）；关键技术裁决记入 ADR，阶段交付进度统一按 [ADR-018](0018-sdlc-only-document-structure.md) 维护。

## 初始验证基线

2026-11-19 环境初测已归档以下 4 份原始文件：

- [environment.json](../verification/2026-11-19/environment.json)：工具链与 Docker Engine 原始探测输出。
- [container-probe-initial.json](../verification/2026-11-19/container-probe-initial.json)：首次容器采样原始结果。
- [container-probe.json](../verification/2026-11-19/container-probe.json)：后续容器采样及真实内核 OOM 探测结果。
- [container_probe.py](../verification/2026-11-19/container_probe.py)：环境初测探测脚本。

初测在沙盒命名空间内出现的 `/proc` 读取失败（`ENOENT`）与空采样数组（`memory_samples: []`）须按原貌保留说明；不得仅凭探针触发 `OOMKilled=true / ExitCode=137` 推断生产采样器或自动回滚已实现。2026-11-20 宿主机补测结果及最新验证边界见[阶段一环境基线](../spec/stage1-scope-and-acceptance.md#环境基线)。
