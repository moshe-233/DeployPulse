# ADR-025：GitHub Webhook 的外部源码准备

- **状态**：`Accepted for controlled main candidate`（人工于 `2026-11-22` 裁决；尚未提交 `main`）
- **Superseding**：[ADR-014](0014-control-plane-minimal-access-and-build-allowlist.md) 中未定义的源码准备责任
- **关联裁决**：`R07 = A`

## 决策

v1 只支持 GitHub `push` webhook。外部同步流程负责把目标提交准备到配置白名单目录；DeployPulse 负责 HMAC 验签、repository/ref/SHA 路由、工作树洁净性检查、目标提交一致性证明和发布入库，不执行网络 fetch、pull、checkout，也不接受请求携带任意目录或命令。

构建必须从已验证的准确提交生成稳定快照，拒绝脏工作树和并发改写。源码未就绪、提交不一致或白名单不匹配必须返回明确拒绝/可重试结果，不得构建其他提交内容。

## 验收边界

契约测试覆盖目标 SHA、ref、repository、脏工作树、并发修改、重复 delivery、删除分支和非 push 事件；不把 webhook 接收成功等同于源码已自动同步。
