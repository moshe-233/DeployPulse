# ADR-001：仓库基线与验证证据管理

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q01`
- **作用范围**：仓库基线、`docs/verification/`、官方技术依据。
- **不可变声明**：后续改变本裁决须新增 Superseding ADR 并经人工审批。

## 依据

设计和验收结论需要能够追溯至实际命令、原始输出和对应版本。摘要不能替代原始实测数据，环境探针结果也不能直接证明产品能力。

## 裁决

1. 原始环境探针、JSON、日志和实测脚本保存在 `docs/verification/`，后续验证追加记录；禁止编造、删弱或用摘要替代原始数据。
2. 每次验证记录执行日期、上下文、命令、退出码和真实输出；通过、失败、未执行分别记录。子项通过不等于阶段出口通过。
3. 修改前记录 HEAD、暂存、未暂存和未跟踪文件基线；保留用户已有工作。合并按[协议 D](../../.agents/protocols/safe-exec-and-handoff.md)检查候选结果并经人工审查。
4. [阶段一](../spec/stage1-scope-and-acceptance.md)引用环境与验收依据，[阶段二](../spec/stage2-architecture-and-contracts.md)引用正式契约与官方技术来源；运行兼容性以本项目实测为准。
5. `AGENTS.md` 只维护常驻协作约束，保持少于 60 行；ADR 记录关键决策，具体阶段产物按 ADR-018 管理。

## 验证基线

2026-11-19 环境初测保留四份原始文件：

- [environment.json](../verification/2026-11-19/environment.json)：工具链及 Docker Engine 原始输出。
- [container-probe-initial.json](../verification/2026-11-19/container-probe-initial.json)：首次容器采样结果。
- [container-probe.json](../verification/2026-11-19/container-probe.json)：后续采样及真实 OOM 结果。
- [container_probe.py](../verification/2026-11-19/container_probe.py)：当时使用的环境探测脚本。

初测中 `/proc` 读取失败和空采样数组须按原样解释；不能从 `OOMKilled=true / ExitCode=137` 推断生产采样或回滚已实现。宿主补测及当前验证边界见阶段一环境基线。
