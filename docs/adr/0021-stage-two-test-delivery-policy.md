# ADR-021：阶段二测试交付策略

- **状态**：`Accepted for controlled main candidate`（人工于 `2026-11-22` 裁决；尚未提交 `main`）
- **关联提案**：[ADR-016](0016-review-gates-and-nondestructive-recovery.md) 保持 `Proposed`，其 `acceptance_pending` 标签方案不采纳
- **关联裁决**：`R03 = A`

## 决策

1. `main` 的默认 `go vet ./...` 与 `go test -v -race ./...` 必须保持全绿。
2. 阶段二只提交可运行的类型、DDL、Schema、生成一致性和契约测试；尚未实现的业务场景在 `contracts/acceptance.json` 标记为 `not_executed`，不以空包、跳过或人为失败冒充通过。
3. 阶段三新增业务测试必须先真实 RED，再与最小实现一起转为 GREEN 并进入受控候选；不得使用 `acceptance_pending` 构建标签延长红灯寿命。
4. “通过”“失败”“未执行”必须在验证记录中保持三个不同状态。未执行的 S1-S13 不能满足阶段二出口。

## 影响

实现分支可以准备断言和失败现场，但不能把未实现业务红灯提交到默认门禁。契约冻结、实现和测试的边界由 `contracts/implementation-order.json` 维护。
