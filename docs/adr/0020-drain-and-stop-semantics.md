# ADR-020：排空边界与容器停止语义

- **状态**：`Accepted for controlled main candidate`（人工于 `2026-11-22` 裁决；尚未提交 `main`）
- **Superseding**：[ADR-007](0007-timing-inequalities-probe-and-zero-502-thresholds.md) 的 worker 时限约束与 [ADR-011](0011-drain-timeout-keep-old-container-and-active-slot.md) 的停止细节
- **关联裁决**：`R02 = A`

## 决策

1. 保留 S6 的自然完成承诺。`drain_timeout` 只决定控制面何时把排空判为失败，不决定 Nginx worker 何时强制关闭连接。
2. 省略 Nginx `worker_shutdown_timeout`，不以配置值触发 worker 强退。排空超时仍保留旧容器、保持新槽接流、同步 `active_slot`、进入 `T8 FAILED` 并报告无观察窗保护风险。
3. 确认旧请求已排空后，控制面通过真实 Docker SDK 发送 `SIGTERM`，在 `docker_stop_timeout` 指定的控制面等待上限内观察退出。该字段不得调用带正宽限期的 `ContainerStop`，不得授权 Engine 升级 `SIGKILL`。
4. S6 的 20 秒慢请求属于故障注入，代理、应用与客户端超时必须允许它自然返回 200；正常请求预算仍由 `max_request_duration` 表示。

## 验收边界

- 配置校验只保留 `0 < max_request_duration < app_shutdown_timeout < drain_timeout < docker_stop_timeout`。
- `S6` 必须证明没有 SIGKILL、旧请求自然完成、`T8` 持久化确认过的 `switched_at`、`active_slot=new`、`stable_*` 不变和目标槽残留拒单。
- 本 ADR 不声称 Nginx、Docker 或完整 S6 运行验收已通过；候选仅冻结接口语义。
