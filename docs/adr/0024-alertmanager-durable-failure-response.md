# ADR-024：Alertmanager 持久化失败响应

- **状态**：`Accepted for controlled main candidate`（人工于 `2026-11-22` 裁决；尚未提交 `main`）
- **Superseding**：[ADR-014](0014-control-plane-minimal-access-and-build-allowlist.md) 中未定义的 Alertmanager 持久化失败响应边界
- **关联裁决**：`R06 = A`

## 决策

Alertmanager webhook 对已处理、重复、`resolved`、旧版本、逐条非法或被过滤的项目返回 HTTP `200` 并给出逐项摘要。对必须处理但报告文件或 SQLite 事务无法可靠持久化的项目，返回 HTTP `503`，让上游重试；混合批次只要存在未完成的可处理项目，整个请求返回 `503`。已经完成的项目依靠持久化 `dedup_key`、唯一约束和 CAS 保证重试不会重复留证、计数或回滚。

`unavailable` 表示采样或证据读取不可用，不等于持久化失败，不能因此吞掉错误或伪造成功。

## 验收边界

必须注入报告写入后 DB 失败、DB 写入后响应失败、批次部分完成以及相同批次重试，并检查四表、短事务和持久化去重语义。
