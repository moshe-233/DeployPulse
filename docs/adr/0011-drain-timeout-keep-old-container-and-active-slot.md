# ADR-0011：排空超时保留旧容器不强杀与 `active_slot` 同步策略

| 元信息项 | 内容 |
| :--- | :--- |
| **状态** | `Accepted` |
| **日期** | `2026-11-20` |
| **对应议题** | `Q11`（归并 `D-NFR-07` + `T8` 排空超时分支，主人已拍板采用推荐方案 A） |
| **作用范围** | `internal/nginx`（`DP-3.5`）、`internal/deploy`（`T8`、`DP-3.3`）、`demo-app`（`DP-2.4`） |
| **关联 ADR** | [ADR-0007](0007-timing-inequalities-probe-and-zero-502-thresholds.md)、[ADR-0008](0008-rollback-7-state-flow-and-no-recursive-rollback.md)、[ADR-0009](0009-circuit-breaker-failure-counting-and-open-boundary.md)、[ADR-0012](0012-switching-crash-recovery-traffic-first-reconciliation.md) |
| **不可变声明** | **Append-Only 受保护契约**：本 ADR 一经 `Accepted` 禁止原地修改或静默覆写；若后续调整裁决，必须新增编号 ADR 并通过 `Supersedes` 声明演进。 |

---

## 一、背景与事实依据

1. **Docker `stop` 与 Nginx worker 行为事实**：`docs/development-guide.md`（第 4 节“Nginx 校验与排空”）结合上游官方文档指出：[Docker stop](https://docs.docker.com/reference/cli/docker/container/stop/) 在宽限期结束后会发送 `SIGKILL`（退出码 `137`），直接撕裂在途 TCP 连接造成 `502` 或连接重置；[Nginx 控制文档](https://nginx.org/en/docs/control.html) 描述平滑 `reload` 后旧 worker 会继续服务旧客户端连接直至关闭。
2. **禁止虚假零错误承诺**：`docs/development-guide.md`（第 3 节 `DP-P3` 与第 4 节）明确要求：若到达 `drain_timeout` 时旧容器仍有在途请求，**严禁强杀旧容器并虚报零错误 `SUCCEEDED`**，也不得为排空超时擅自新增顶层第八态。
3. **阶段一审计暴露的致命一致性隐患**：在排空超时发生时刻，Nginx 已经 `reload` 并向健康新槽位（如 `green`）导入新流量；如果仅把发布单置为 `FAILED` 而不将 `services.active_slot` 同步为 `green`，下一次发布将误把正在承载线上流量的 `green` 视为非活跃槽覆盖销毁！同时，判定「旧容器在途请求是否归零」不可隐式依赖当前 P0 受阻（`ENOENT`）的宿主机 `/proc/<pid>/net/tcp`（见 `docs/verification/2026-11-19/container-probe.json`）。

---

## 二、最终裁决（确定性不变量，采用推荐方案 A）

### 2.1 独立于宿主 `/proc` 的在途请求归零可验证观测信号边界

排空监控器在等待 `drain_timeout`（默认 `15s`，遵循 [ADR-0007](0007-timing-inequalities-probe-and-zero-502-thresholds.md) 不等式 A：`0 < max_request_duration < app_shutdown_timeout < drain_timeout < docker_stop_timeout`）期间，**严禁仅通过 `time.Sleep(drain_timeout)` 盲等**，必须基于以下不依赖宿主 `/proc` 的客观信号判定旧容器在途请求是否归零：

1. **信号 ①（业务容器指标面 — 主信号，不依赖宿主 `/proc`）**：业务容器 `/metrics` 暴露当前在途 HTTP 请求数 Gauge，控制面直接抓取旧槽位容器 `/metrics` 验证其归 `0`（或 `> 0` 证实在途请求仍存在）；
   - **阶段二（DP-P2）契约绑定待办**：须在 `DP-2.4` 精确冻结 `demo-app` 暴露的在途请求 Gauge 指标名（建议命名 `http_in_flight_requests`）与 `internal/nginx` 排空检查器读取解析契约（承接阶段一终审 D4 备注）。
2. **信号 ②（网关连接面 — 并行主信号，不依赖宿主 `/proc`）**：通过真实 Docker Engine SDK Exec 观测 Nginx 容器内旧 worker 进程优雅退出状态（旧 worker 仅在所服务旧客户端连接全部关闭后退出）。
3. **信号 ③（辅助信号 — 仅宿主 `/proc` 打通后可选启用）**：在 `DP-P0` 真实宿主机采样权限验证通过后，可辅以容器 netns socket `ESTABLISHED` 计数归零。

当信号 ① 与信号 ② 确认旧容器在途请求归零时，方可调用 `ContainerStop(docker_stop_timeout)` 发送 `SIGTERM` 优雅停止并清理旧容器，推进 `T7 (SWITCHING -> OBSERVING)`。

### 2.2 排空超时仍有在途请求的确定性处置规则

当等待满 `drain_timeout` 且信号 ① 和/或信号 ② 客观证实旧容器（例如 `blue`）仍有在途请求时：

1. **保旧不强杀**：**绝对禁止**调用 `ContainerStop` 触发 `SIGKILL` 强杀旧容器；保留旧容器存活直至存量超长请求自然完成返回 `200`（随后由后台非阻塞轮询检测在途归零后异步优雅回收，或在运维介入前保留并高亮告警）。
2. **不二次切流 + 必须同步 `services.active_slot`**：Nginx 维持指向已通过 `PRECHECKING` 预检且完成 `reload` 的健康新槽位（`green`），**同短事务必须将 `services.active_slot` 同步更新为 `target_slot`（`green`）**，杜绝后续发布误杀在线新槽位。
3. **7 态终结与诊断落盘**：本发布单经合法边 `T8 (SWITCHING -> FAILED)` 置为终态 `FAILED`，`error_reason` 明确写入 `drain_timeout_in_flight`、残留旧容器 ID 及在途信号诊断证据（严禁虚报 `SUCCEEDED`，严禁新增第八态）。
4. **基线冻结与熔断计数**：**不推进 `services.stable_*` 与 `stable_deploy_id`**；按 [ADR-0009](0009-circuit-breaker-failure-counting-and-open-boundary.md) 将 `services.consecutive_failures` 计入 **`+1`**（达阈值置 `OPEN`；若本单本身为 `auto_rollback`，按 [ADR-0008](0008-rollback-7-state-flow-and-no-recursive-rollback.md) 直接置 `OPEN`）；释放 `service_locks`。
5. **显式无观测风险告警**：控制面日志与 `deploypulse status <service>` 输出**必须显式警示两项运行态风险**：
   - 存在待排空回收的残留旧槽位容器；
   - **当前活跃槽位 `green` 是在未经 `OBSERVING` 自动回滚保护窗验收的情况下承接线上新流量**，提示运维人工核验运行指标或执行 `deploypulse rollback <service>`。

---

## 三、备选方案与三维权衡表

| 方案 | 改动影响半径 | 潜在失效模式 | 回滚成本 |
| :--- | :--- | :--- | :--- |
| **选定方案 A**：保新槽 `green` 不二次切流 + 同步 `active_slot = green` + 留旧槽自然排空禁 `SIGKILL` + 本单 `FAILED` 且 `+1` + 显式告警未过 `OBSERVING` | 集中在 `internal/nginx` 排空判定与 `internal/deploy` `T8` 事务，同步 `active_slot` 防止后续覆盖在线槽位；不改 7 态 4 表 | **显式已知权衡**：`green(v2)` 在未走完 `OBSERVING` 自动回滚保护期的前提下承接线上新流量；若 `v2` 随后发生慢响应/5xx/OOM，按 [ADR-0013](0013-post-observing-incident-scope-and-immutable-succeeded.md) 将仅留证告警而依赖人工触发回滚 | **低**：运维随时可通过 `deploypulse rollback <svc>`（按历史 `stable_*`）安全回切至已验证稳定版 `v1` |
| **备选方案 B**：排空超时后立即把 Nginx 配置回切回旧槽 `blue`（保持 `active_slot = blue`）并排空清理 `green` | 需在 `T8` 内嵌反向 `nginx -t -c` / `os.Rename` / `reload` / 反向排空子流水线 | 回切瞬间 `green` 已在过去 `drain_timeout`（如 `15s`）内接入大量新请求，强制回切立刻触发**反向排空超时死锁**或强杀 `green` 制造新 502，且若旧槽 `blue` 本身已被超长请求打满资源，回切加剧雪崩 | **高**：引入嵌套切流与双方向残留容器状态，状态机复杂度陡增 |

---

## 四、可证伪验收锚点（直通阶段 3 / 阶段 6 验收测试）

| 锚点 | 目标阶段 | 可机测断言与禁止放水红线 |
| :--- | :--- | :--- |
| **`S6`（排空超时有在途请求保旧不强杀）** | `DP-P3` / `DP-P6` | 演示覆盖满足不等式 A（例 `app_shutdown=5s`、`drain=8s`、`docker_stop=12s`），客户端预先向 `blue(v1)` 发起耗时 `20s > drain_timeout` 的超长在途请求，随后发布 `v2(green)`：<br>① 满 `8s` 时信号 ①（`in_flight_requests > 0`）和/或信号 ②（旧 Nginx worker 存活）客观证实仍有在途请求；<br>② 旧容器 `blue` **未被发送 `SIGKILL`**，持续存活直至该 `20s` 请求自然完成返回 HTTP `200`（客户端 `0` 断连/`0` 502）；<br>③ 发布单终态 `FAILED(drain_timeout_in_flight)`，绝不进入 `OBSERVING`/`SUCCEEDED`，无第八态；<br>④ `services.active_slot == green`、`services.stable_version` 仍为 `v1`、`consecutive_failures` `+1`、`service_locks` 释放，`status` 显式输出残留旧容器与未经观察窗保护告警 |
| **禁止放水红线** | `DP-P3` / `DP-P6` | 严禁仅 `time.Sleep(drain_timeout)` 不校验在途信号；严禁忽略超时调用 `ContainerStop` 强杀后报 `SUCCEEDED`；严禁未同步 `active_slot` 导致下一轮发版误删在线 `green` |

---

## 五、未实测假设显式声明

- 截至 `2026-11-20`，`demo-app`、Nginx 容器排空探测与 `internal/nginx` 切流引擎均未编写与实测；
- 阶段二（`DP-P2`）须明确锁定 `demo-app` `/metrics` 的在途请求 Gauge 指标名并在 `DP-P3` 真实 Nginx 容器内实测旧 worker 退出观测命令（Docker SDK Exec），全部断言待 `DP-P3` / `DP-P6` 实测验证。
