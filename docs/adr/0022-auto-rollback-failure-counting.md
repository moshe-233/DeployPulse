# ADR-022：自动回滚失败的连续失败计数

- **状态**：`Accepted for controlled main candidate`（人工于 `2026-11-22` 裁决；尚未提交 `main`）
- **Superseding**：[ADR-009](0009-circuit-breaker-failure-counting-and-open-boundary.md) 与 [ADR-010](0010-atomic-service-lock-handover-on-auto-rollback.md) 中未限定 `trigger_type` 的计数表述
- **关联裁决**：`R04 = A`

## 决策

自动回滚单在 `T2/T4/T6/T8/T10` 任一失败边失败时，保留锁移交事务中继承的 `consecutive_failures` 数值，直接将服务置为 `OPEN`，释放或按失败路径处置锁，并禁止递归创建第二个自动回滚单。自动回滚成功仍不清零计数；常规发布和人工回滚沿用既有 `T8/T10` 加一规则，人工 `unlock` 才能清零。

## 验收边界

矩阵测试必须区分原常规单计数与自动回滚单失败的计数，不允许把“直接 OPEN”解释成再次加一。该计数规则不改变 T10 的单事务锁移交。
