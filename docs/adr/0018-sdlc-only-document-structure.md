# ADR-018：基于 SDLC 生命周期的文档结构与职责划分

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **作用范围**：`README.md`、`AGENTS.md`、`docs/spec/`、`.agents/protocols/` 与 `docs/adr/README.md`
- **关联决策**：[ADR-001](0001-baseline-and-evidence.md)、[ADR-015](0015-methodology-sdlc-and-doc-tiering-alignment.md)、[ADR-017](0017-repository-local-progress-source.md)
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。

## 决策内容

1. **按 SDLC 六阶段组织研发活动**：项目生命周期划分为六个阶段——**需求与范围、架构与设计、实现与单测、验证与审查、发布与交付、运行与维护**。各阶段支持反馈迭代，单元测试与代码审查贯穿每次变更。
2. **明确核心文档职责**：
   - `README.md`：维护项目概览、当前所处 SDLC 阶段与全局阅读导航。
   - `docs/spec/stage1-scope-and-acceptance.md`：维护业务目标、Non-Goals、质量门槛、`S1～S13` 验收场景与宿主机环境基线。
   - `docs/spec/stage2-architecture-and-contracts.md`：维护模块职责边界、状态机与事务一致性设计、接口与配置约束、待裁决事项及当前阶段二契约交付状态表。
3. **单一交付状态表**：在任一时刻，仅由当前所处阶段的文档维护一份交付物状态表，填入实际落盘文件路径与验证记录；具体研发子任务在进入对应阶段时按当次授权范围拆解。
4. **代码与正式契约为唯一事实源（SSOT）**：Go 接口签名、SQL DDL、OpenAPI/JSON Schema 与配置文件以实际落盘的源码和定义为唯一事实源；阶段文档负责阐述边界与关联产物链接，不在 Markdown 中手写重复的代码签名或表结构副本。
5. **继承既有架构决策**：`ADR-002`～`ADR-014` 冻结的产品拓扑、7 态 10 边状态机、4 张核心表、时序不等式与验收红线持续有效。宿主机环境前置验证归入阶段一可行性基线，正式代码与接口契约归入阶段二交付物。
6. **阶段二出口标准**：要求阶段二所有契约产物实际落盘且通过编译/校验、关键未决设计完成裁决、需求与验收场景可完整追溯，并经人工审查通过（注：契约可编译不代表业务功能已完成）。
7. **主分支门禁与待决测试策略**：`main` 分支默认检查保持全绿，“通过”、“失败”与“未执行”须如实分别记录。[ADR-016](0016-review-gates-and-nondestructive-recovery.md) 目前仍为 `Proposed`；未实现功能的测试组织方式须在阶段二出口前由人工正式裁决。

## 仓内文档导航表

| 要查阅的内容 | 唯一入口文档 |
| :--- | :--- |
| 项目概览、当前所处阶段与全局导航 | [README.md](../../README.md) |
| 业务目标、Non-Goals、质量要求、`S1～S13` 验收场景与宿主环境基线 | [阶段一：需求与验收](../spec/stage1-scope-and-acceptance.md) |
| 模块职责、状态机、数据与接口契约、配置不等式与阶段二交付状态 | [阶段二：架构与契约](../spec/stage2-architecture-and-contracts.md) |
| 历次关键架构决策背景、方案权衡与验收标准 | [ADR 索引](README.md) |
| 原始环境探针输出与实测报告归档 | `docs/verification/` |
| AI 协作边界、验证命令与按需任务协议 | [AGENTS.md](../../AGENTS.md) |
