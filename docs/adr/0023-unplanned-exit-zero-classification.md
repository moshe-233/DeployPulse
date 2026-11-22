# ADR-023：非计划 exit 0 的容器故障分类

- **状态**：`Accepted for controlled main candidate`（人工于 `2026-11-22` 裁决；尚未提交 `main`）
- **Superseding**：[ADR-013](0013-post-observing-incident-scope-and-immutable-succeeded.md) 的非零退出限制，并澄清 [ADR-012](0012-switching-crash-recovery-traffic-first-reconciliation.md) 的异常退出边界
- **关联裁决**：`R05 = A`

## 决策

任何非计划容器退出，包括 exit 0，均按异常退出处理。只有 `ContainerInspect.OOMKilled == true` 才能归类为 `docker_oom`；已证明 `OOMKilled == false` 的非计划退出归类为 `docker_die`。计划中的 SIGTERM、生命周期记录的停止意图和已归属的清理动作必须在分类前排除，不能从 exit 0 本身推断“计划停止”。

观察窗内按 T10 处理；`SUCCEEDED` 终态和 S6 已切流但无观察窗的 `FAILED` 单只留证打点，不扩大自动回滚范围。

## 验收边界

对照用例必须覆盖计划 TERM、非计划 exit 0、非 OOM exit 137 和真实 OOM，并保留 Inspect、事件和日志证据。
