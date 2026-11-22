# ADR-011：排空超时保留旧容器不强杀与 `active_slot` 同步策略

- **状态**：`Accepted`
- **替代指向**：R02 的排空与停止机制由 [ADR-020](0020-drain-and-stop-semantics.md) supersede；`active_slot` 与 S6 失败处置继续有效。
- **日期**：`2026-11-20`
- **对应议题**：`Q11`
- **作用范围**：`internal/nginx`（Nginx 切流与排空）、`internal/deploy`（`T8`、状态机）、`demo-app`
- **关联决策**：[ADR-007](0007-timing-inequalities-probe-and-zero-502-thresholds.md)、[ADR-008](0008-rollback-7-state-flow-and-no-recursive-rollback.md)、[ADR-009](0009-circuit-breaker-failure-counting-and-open-boundary.md)、[ADR-012](0012-switching-crash-recovery-traffic-first-reconciliation.md)
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。

## 一、背景与依据

1. **Docker `stop` 与 Nginx worker 退出机制**：[Docker container stop 文档](https://docs.docker.com/reference/cli/docker/container/stop/) 说明停止宽限期结束后会发送 `SIGKILL`（退出码 `137`），直接切断在途 TCP 连接导致 `502` 或连接重置；[Nginx 信号控制文档](https://nginx.org/en/docs/control.html) 说明执行平滑 `reload` 后，旧 worker 进程会继续服务已建立的旧连接，直至请求完成并关闭连接后才退出。
2. **禁止强杀后谎报成功**：当等待满 `drain_timeout` 时，若旧容器仍有在途请求，**严禁调用 `ContainerStop` 强杀旧容器并谎报零错误 `SUCCEEDED`**，也不得为此新增第 8 个顶层状态（遵守 `NG-A5`）。
3. **需防堵的一致性风险**：排空超时发生时，Nginx 已经完成 `reload` 并将线上新流量切入健康的新槽位（如 `green`）。此时如果仅将当前发布单置为 `FAILED`，而不把 `services.active_slot` 更新为 `green`，下一次发布就会把正在承载线上流量的 `green` 误判为闲置槽位并销毁覆盖。此外，判定“旧容器在途请求是否归零”的主信号不能依赖宿主机 `/proc/<pid>/net/tcp`（防止因权限或命名空间限制导致排空判定失效）。

## 二、决策内容

### 2.1 独立于宿主机 `/proc` 的在途请求归零判定信号

排空监控器在等待 `drain_timeout`（默认 `15s`，遵循 [ADR-007](0007-timing-inequalities-probe-and-zero-502-thresholds.md) 不等式 A：`0 < max_request_duration < app_shutdown_timeout < drain_timeout < docker_stop_timeout`）期间，**严禁仅调用 `time.Sleep(drain_timeout)` 盲等**，必须通过以下不依赖宿主机 `/proc` 的可观测信号验证旧容器在途请求是否已归零：

1. **主信号 ①（业务容器指标面，不依赖宿主 `/proc`）**：业务容器 `/metrics` 暴露当前在途 HTTP 请求数 Gauge（如 `http_in_flight_requests`），控制面直接抓取旧槽位容器 `/metrics` 核验其是否归 `0`（若 `> 0` 则证实仍有在途请求）。阶段二契约落盘时须明确冻结该指标名称与解析规则。
2. **主信号 ②（网关连接面，不依赖宿主 `/proc`）**：通过 Docker Engine SDK Exec 观测 Nginx 容器内旧 worker 进程是否已全部优雅退出（旧 worker 仅在所承载的旧连接全部结束后退出）。
3. **辅助信号 ③（可选）**：在宿主机 `/proc` 可读时，可辅以容器 netns socket `ESTABLISHED` 连接计数核对。

仅当主信号 ① 与主信号 ② 确认旧容器在途请求已归零时，控制面才调用 `ContainerStop(docker_stop_timeout)` 发送 `SIGTERM` 优雅停止并清理旧容器，推进 `T7 (SWITCHING -> OBSERVING)`。

### 2.2 排空超时仍有在途请求时的处置规则（`S6`）

当等待满 `drain_timeout` 后，主信号 ① 或主信号 ② 显示旧容器（如 `blue`）仍有在途请求未完成时，严格执行以下 5 步处置：

1. **保留旧容器，严禁强杀**：**绝对禁止**对旧容器调用 `ContainerStop` 触发 `SIGKILL`；保持旧容器继续运行，让存量超长请求自然处理完毕并返回 HTTP `200`（旧容器可在后台检测到在途请求归零后异步优雅回收，或在人工介入前保留并持续告警）。
2. **不二次回切流量，同步更新 `services.active_slot`**：Nginx 保持指向已通过预检并完成 `reload` 的健康新槽位（`green`），**在同一数据库短事务内将 `services.active_slot` 同步更新为 `target_slot`（`green`）**，防止下一次发布误杀正在承载线上流量的新槽容器。
3. **发布单经 `T8` 置为 `FAILED`**：当前发布单经合法边 `T8 (SWITCHING -> FAILED)` 进入终态 `FAILED`，`error_reason` 记录 `drain_timeout_in_flight`、残留旧容器 ID 及在途请求诊断信息（严禁谎报 `SUCCEEDED`，严禁新增第 8 态）。
4. **保持稳定基线不变并累加失败计数**：**不更新 `services.stable_*` 与 `stable_deploy_id`**；按 [ADR-009](0009-circuit-breaker-failure-counting-and-open-boundary.md) 将 `services.consecutive_failures` 计入 **`+1`**（若达阈值则置 `OPEN`；若本单本身为 `auto_rollback`，按 [ADR-008](0008-rollback-7-state-flow-and-no-recursive-rollback.md) 直接置 `OPEN`）；按 `deploy_id` 释放 `service_locks`。
5. **显式输出无观察窗保护风险告警**：控制面日志与 `deploypulse status <service>` 输出中**必须显式警示两项运行态风险**：
   - 存在待排空回收的残留旧槽位容器；
   - **当前承载线上流量的活跃槽位（`green`）因排空超时直接终结于 `FAILED`，未经 `OBSERVING` 自动回滚观察窗保护**，提示运维人员核查运行指标或按需执行 `deploypulse rollback <service>`。

## 三、方案权衡

| 候选方案 | 改动影响半径 | 潜在失效模式 | 回退成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：保持新槽 `green` 接流不二次回切 + 同步 `active_slot = green` + 保留旧槽自然排空禁 `SIGKILL` + 本单置 `FAILED` 且计数 `+1` + 显式警示未过 `OBSERVING` | 集中在 `internal/nginx` 排空判定与 `internal/deploy` 的 `T8` 事务，不改变 7 态 4 表边界 | **已知设计权衡**：新槽 `green(v2)` 在未经过 `OBSERVING` 自动回滚观察窗的情况下承接线上流量；若 `v2` 随后发生慢响应、5xx 或 OOM，按 [ADR-013](0013-post-observing-incident-scope-and-immutable-succeeded.md) 将仅生成留证报告并发出告警，需由人工执行 `deploypulse rollback` 回退 | 低（由于 `services.stable_*` 仍保持为 `v1`，运维随时可通过 `deploypulse rollback <svc>` 安全回切至 `v1`） |
| **方案 B（否决）**：排空超时后立即将 Nginx 配置回切至旧槽 `blue`（保持 `active_slot = blue`）并清理新槽 `green` | 需在 `T8` 错误处理中嵌套反向 `nginx -t -c`、`os.Rename`、`reload` 及对 `green` 的反向排空流水线 | 在等待 `drain_timeout`（如 `15s`）期间，新槽 `green` 已接入大量新请求；此时强行回切会立刻引发**对 `green` 的反向排空超时死锁**，或强杀 `green` 制造大面积 502；且旧槽 `blue` 本已被慢请求拖住，回切会加剧故障 | 高（引入双向嵌套切流与双侧残留容器，状态机复杂度失控） |

## 四、验收标准

| 验收项 | 验收断言与红线 |
| :--- | :--- |
| **`S6`（排空超时保留旧容器不强杀）** | 在满足不等式 A 的配置下（例如 `app_shutdown=5s`、`drain=8s`、`docker_stop=12s`），客户端先向 `blue(v1)` 发起耗时 `20s > drain_timeout` 的慢请求，随后发布 `v2(green)`：<br>① 满 `8s` 时，主信号 ①（`http_in_flight_requests > 0`）或主信号 ②（旧 Nginx worker 仍存活）证实仍有在途请求；<br>② 旧容器 `blue` **未收到 `SIGKILL`**，继续存活直至该 `20s` 请求自然完成并返回 HTTP `200`（客户端零断连、零 502）；<br>③ 发布单终态为 `FAILED(drain_timeout_in_flight)`，不进入 `OBSERVING` 或 `SUCCEEDED`；<br>④ `services.active_slot == green`、`services.stable_version` 仍为 `v1`、`consecutive_failures + 1`、`service_locks` 已释放，且 `status` 显式输出残留旧容器与新槽未经观察窗保护的告警 |
| **实现红线检查** | 严禁仅通过 `time.Sleep(drain_timeout)` 而不检查在途信号；严禁超时后调用 `ContainerStop` 强杀旧容器再报 `SUCCEEDED`；严禁遗漏同步 `active_slot` 导致下一次发布误删在线新槽 |

## 五、未实测边界

- 截至 `2026-11-20`，`demo-app` 的在途请求 Gauge 指标、Nginx 旧 worker 状态探测命令（Docker SDK Exec）及 `internal/nginx` 切流排空逻辑尚未编写代码实测，将在阶段二契约定义与阶段三/四实现及集成验收中验证。
