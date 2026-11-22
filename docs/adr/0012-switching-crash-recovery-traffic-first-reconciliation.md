# ADR-012：`SWITCHING` 崩溃重启三方交叉核验与实测流量优先的收敛决策树

- **状态**：`Accepted`
- **替代指向**：R05 关于非计划 exit 0 的分类由 [ADR-023](0023-unplanned-exit-zero-classification.md) 补充并 supersede 本文的退出码边界；流量优先收敛树继续有效。
- **日期**：`2026-11-20`
- **对应议题**：`Q12`
- **作用范围**：`internal/deploy`（`ReconcileOnStartup`、崩溃重启收敛）、`internal/nginx`、`internal/store`
- **关联决策**：[ADR-006](0006-four-table-minimal-columns-and-409-lock-rejection.md)、[ADR-008](0008-rollback-7-state-flow-and-no-recursive-rollback.md)、[ADR-009](0009-circuit-breaker-failure-counting-and-open-boundary.md)、[ADR-010](0010-atomic-service-lock-handover-on-auto-rollback.md)、[ADR-011](0011-drain-timeout-keep-old-container-and-active-slot.md)
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。

## 一、背景与依据

1. **启动收敛与禁盲抢锁原则**：控制面异常崩溃并重启后，必须执行 `ReconcileOnStartup()` 收敛所有非终态发布单并清理失效服务锁；同时，运行期**严禁仅凭 PID 或 TTL（`expires_at`）强抢仍有效的服务锁**，防止长耗时镜像构建被误抢或因 Linux PID 回绕复用造成误判。
2. **Nginx 三项事实分离**：根据 [Nginx 信号控制文档](https://nginx.org/en/docs/control.html)，**磁盘上的配置文件、`reload` 命令返回值、当前实际处理流量的 worker 进程是三个相互独立的事实**。因此重启恢复绝不能仅凭磁盘文件内容就断言线上流量已经切换。
3. **`SWITCHING` 阶段的两类典型崩溃窗口**：
   - **窗口一（`S10b`）**：`os.Rename` 覆盖磁盘 upstream 文件后、`nginx -s reload` 执行前崩溃——此时磁盘配置已指向新槽，但线上 Nginx worker 仍在将流量发往旧槽。
   - **窗口二（`S10c`）**：`nginx -s reload` 生效后、SQLite 提交 `OBSERVING` 状态与 `active_slot` 前崩溃——此时旧容器可能尚未排空完毕而继续存活，但**新容器已经在真实承载线上流量**。若误以“旧容器是否存活”作为判断依据而回退并删除新容器，会直接强杀正在服务线上流量的容器，造成全站 502。

## 二、决策内容

### 2.1 单实例守护与三方交叉核验机制

- **进程级单实例防双开与世代识别**：遵循单机单守护进程边界（`NG-V9`，见 [ADR-002](0002-v1-deployment-topology-and-environment-gate.md)），`deploypulsed` 启动时通过宿主机进程级文件锁（如 `flock`）确保无其他活跃控制面实例，并生成本次启动唯一的 `holder_instance_id`（见 [ADR-006](0006-four-table-minimal-columns-and-409-lock-rejection.md)）。**运行期严禁凭 `expires_at < now` 或单一 `kill(holder_pid, 0)` 抢占活跃锁**。
- **三方交叉核验事实源**：
  1. **磁盘配置事实**：读取 Nginx 正式 upstream 配置文件头部的元数据注释（记录 `deploy_id`、`slot` 与容器地址）。
  2. **容器状态与 Labels 事实**：通过 Docker Engine SDK `ContainerInspect` 核验容器运行状态、必写 Labels（`deploypulse.service`、`deploypulse.deploy_id`、`deploypulse.slot`、`deploypulse.version`、`deploypulse.image_sha256`）以及 `deployments.container_id`。
  3. **线上实测流量事实**：通过 Nginx 真实对外入口发起 HTTP 探针请求，读取响应标识的实际运行 `deploy_id`/版本，并与 SQLite `services`/`deployments` 记录交叉比对。
- **第一判据原则**：`SWITCHING` 阶段崩溃重启收敛的**第一判据必须是“线上实测流量归属”**，严禁根据“旧容器是否存活”来决定是否删除新容器。

### 2.2 `ReconcileOnStartup()` 全断点收敛决策表

| 崩溃断点与场景 | 线上实测流量与容器状态 | 收敛动作与状态迁移 | 服务锁处置（`service_locks`） |
| :--- | :--- | :--- | :--- |
| **`S10a`：`PENDING` / `BUILDING` / `PRECHECKING`** | 切流尚未开始，线上流量仍在旧槽 | 清理属于当前单的残留新槽容器、临时配置与 Prometheus `file_sd` 目标；经 `T2`/`T4`/`T6` 置为 `FAILED(interrupted_by_restart)`；**若本单为 `auto_rollback`（含 `T10` 刚移交锁尚在 `PENDING` 时崩溃，见 [ADR-010](0010-atomic-service-lock-handover-on-auto-rollback.md)），按 [ADR-008](0008-rollback-7-state-flow-and-no-recursive-rollback.md) 直接置 `circuit_state = OPEN`** | 收敛完成后按 `deploy_id` 释放锁 |
| **`S10b`：`SWITCHING`（`os.Rename` 后、`reload` 前）** | **线上实测流量仍在旧槽**（磁盘配置已指新槽，但 worker 仍服务旧槽） | **保守回退**：用保留的旧配置备份还原磁盘 upstream 文件指向旧槽，清理未接流的新槽容器与 `file_sd` 目标，确认 `services.active_slot = 旧槽`；经 `T8` 置为 `FAILED(interrupted_before_reload)`（常规单计数 `+1` / `auto_rollback` 直置 `OPEN`） | 收敛完成后按 `deploy_id` 释放锁 |
| **`S10c`：`SWITCHING`（`reload` 生效后、DB 提交前）** | **线上实测流量已切入新槽**（在线新容器健康） | **严禁删除正在承载流量的在线新容器！**<br>① 若旧容器仍存活未排空：先对旧容器补执行**无强杀排空下线**（严格遵循 [ADR-011](0011-drain-timeout-keep-old-container-and-active-slot.md) / `S6`：在途归零后发 `SIGTERM` 停止；若排空超时则保留旧容器不强杀、同步 `active_slot = target_slot`、经 `T8` 置 `FAILED(drain_timeout_in_flight)` 计 `+1` 或 `auto_rollback` 置 `OPEN`，随后释锁）；<br>② 旧容器已停或顺利排空后：同步更新 `services.active_slot = target_slot`，经 **`T7 (SWITCHING -> OBSERVING)`** 补记 `switched_at = 重启确认时刻`、`observation_deadline = switched_at + observe_duration`，重新挂载环形采样器与 Events 订阅进入观察窗 | **严禁提前释锁！** 原子更新 `service_locks` 的 `holder_pid` 与 `holder_instance_id` 至当前新守护进程实例，**持续持锁直至观察窗结束** |
| **`S10-dual-fail`：`SWITCHING` 双槽皆不可用** | 线上实测流量不可达，且新旧双槽容器均不健康 | 当前单经 `T8` 置为 `FAILED(interrupted_both_slots_unhealthy)`，**直接置 `services.circuit_state = OPEN`**（记录 `circuit_opened_at = now`），等待人工排障 | 收敛完成后按 `deploy_id` 释放锁 |
| **`S10d`：`OBSERVING` 观察期中途崩溃** | 结合新容器存活状态与独立的 `deployments.observation_deadline`（禁复用 `updated_at`）判定 | ① **新容器已异常退出**：补采可用 Inspect/Logs/cgroup 证据，走 `T10 (OBSERVING -> FAILED)`（满足条件则按 [ADR-010](0010-atomic-service-lock-handover-on-auto-rollback.md) 原子移交回滚锁，否则更新熔断态并释锁）；<br>② **新容器健康且 `now < observation_deadline`**：**原地继续观察**（不发起 `OBSERVING -> OBSERVING` 状态写操作），恢复环形采样与 Events 订阅直至到期；<br>③ **新容器健康且 `now >= observation_deadline` 且无未决异常**：经 `T9 (OBSERVING -> SUCCEEDED)` 收敛（按 [ADR-009](0009-circuit-breaker-failure-counting-and-open-boundary.md) `trigger_type` 规则更新 `stable_*` 与失败计数） | ① 按 `T10` 规则移交或释锁；<br>② **原地继续观察分支绝不提前释锁**，重绑 `service_locks` 至当前实例并持续持锁至终态；<br>③ `T9` 完成后按 `deploy_id` 释放锁 |
| **`S10e`：运行期长耗时构建或 PID 回绕复用** | 控制面实例正常运行并持锁执行中 | 运行期任何路径**严禁**凭 `expires_at` 超时或单一 PID 存活检查抢占覆盖服务锁；锁仅能由当前持有者终态释放，或在新实例启动执行 `ReconcileOnStartup` 时接管/清理 | 维持原持有者独占 |

## 三、方案权衡

| 权衡维度 | 备选方案（均未采用） | 改动影响半径 | 未采用原因（失效模式） | 回退成本 |
| :--- | :--- | :--- | :--- | :--- |
| **`S10b`（rename 后 reload 前崩溃）收敛方向** | **激进前推**：只要新容器健康就自动补执行 `nginx -s reload` 并推进至 `OBSERVING` | 需在启动收敛中嵌入完整切流与排空流程 | 崩溃期间外部环境或运维意图可能已改变（例如运维主动强杀进程以中止有问题的新版本），自动前推会违背人工干预意图强行切流上线 | 中（保守回退更符合最小惊奇原则，重启后运维可按需重新触发发布） |
| **`S10c`（reload 后 DB 提交前崩溃）终态处理** | **一刀切置 `FAILED` 并释锁**：不论流量是否已切入新槽，一律将 `SWITCHING` 单置为 `FAILED` 并释放锁 | 启动收敛代码较短 | ① 若顺带删除新容器会直接造成线上 502；② 若保留新容器却直接置 `FAILED` 并释锁，已承载线上流量的新版本将完全脱离 `OBSERVING` 环形采样与自动回滚保护 | 高（破坏了状态机对在线新版本的观察窗保护闭环） |

## 四、验收标准

| 验收项 | 验收断言与红线 |
| :--- | :--- |
| **`S10a`（前三态断点 `kill -9`）** | 在 `PENDING`、`BUILDING`、`PRECHECKING` 分别注入 `kill -9` 并重启：旧槽线上流量零中断、残留新槽资源被清理、当前单置为 `FAILED(interrupted_by_restart)`、`service_locks` 释放后可正常发起新发布；若被中断单为 `auto_rollback` 则额外断言 `circuit_state == OPEN` |
| **`S10b`（`os.Rename` 后 `reload` 前 `kill -9`）** | 断点处磁盘 upstream 指向新槽但线上响应仍为旧槽：重启后磁盘 upstream 恢复为旧槽备份、未接流的新槽容器被清理、`active_slot == 旧槽`、当前单置为 `FAILED(interrupted_before_reload)`、服务锁释放 |
| **`S10c`（`reload` 生效后写库前 `kill -9`）** | 断点处线上实测响应已为新槽、DB 仍为 `SWITCHING`：重启后**在线新容器零中断且未被删除**、残留旧容器按 `S6` 规则无强杀排空下线、`active_slot` 更新为新槽、发布单经 `T7` 进入 `OBSERVING` 并补记 `switched_at`/`observation_deadline`、**观察期内 `service_locks` 重绑新 `holder_instance_id` 并持续持锁拒绝并发新发布（`409`）**，到期达 `SUCCEEDED` 后释锁 |
| **`S10d`（`OBSERVING` 断点 `kill -9`）** | 分别验证：① 未到期且健康 → 重绑服务锁原地继续观察（无自环写库）直至到期 `SUCCEEDED` 释锁；② 已到期且健康 → 直接经 `T9` 收敛并释锁；③ 崩溃期间新容器发生 OOM → 补采证据经 `T10` 触发自动回滚 |
| **`S10e`（禁止凭 TTL/PID 盲抢活跃锁）** | 模拟活跃实例持锁超过 `expires_at` 及 PID 复用：并发发布请求 100% 返回 `409` 被拦截，严禁抢占有效锁 |
| **`S10-dual-fail`（双槽皆坏）** | 模拟重启时新旧双槽容器均不可用：当前单经 `T8` 置为 `FAILED(interrupted_both_slots_unhealthy)`、`circuit_state == OPEN`、服务锁释放 |

## 五、未实测边界

- 截至 `2026-11-20`，`ReconcileOnStartup()`、Nginx 配置文件头元数据渲染及崩溃断点注入测试尚未编码实现；`S10a`～`S10e` 与 `S10-dual-fail` 将在阶段三编排实现与阶段四/五端到端故障演练（`scripts/e2e_drill.sh` 场景 6）中通过真实进程 `kill -9` 实测验证。
