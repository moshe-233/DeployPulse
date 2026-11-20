# ADR-005：Prometheus 采用 `file_sd_configs` 原子文件服务发现直采业务容器

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q05`
- **作用范围**：`deploy/prometheus.yml`、`deploy/docker-compose.yml`、`internal/observability/`、`internal/deploy/`
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。

## 一、背景与依据

1. 业务服务的 5xx 错误率与 P99 延迟必须由 Prometheus **直接抓取各业务容器的 `/metrics` 端点**；严禁经由 Nginx 入口间接抓取，否则在蓝绿双槽并存（如预检、切流排空）期间，抓取请求会被路由或混淆，导致 Counter 重置与版本归因污染。
2. 根据 [Alertmanager Webhook 文档](https://prometheus.io/docs/alerting/latest/configuration/#webhook_config) 与 [Prometheus `histogram_quantile` 文档](https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile)：
   - 仅靠时间戳无法在 PromQL 滑动时间窗内干净隔离上一版本的残留样本，因此抓取目标必须稳定携带 **`service`、`deploy_id`、`version`、`slot`** 四元身份标签。
   - Histogram 分位数计算必须保留 `le` 标签并按 `deploy_id` 分组聚合；无流量时 `histogram_quantile` 返回 `NaN`，系统不得将其静默转换为 `0ms` 健康值。
3. 每次蓝绿发布都会创建新容器并在 `deploypulse-net` 网络内分配新 IP，因此需要一种不引入 Consul/etcd（遵守 `NG-A2`）的轻量动态目标发现机制。

## 二、决策内容

1. **采用 Prometheus 原生 `file_sd_configs`**：
   - `deploypulsed` 与 Prometheus 容器通过**共享目录挂载**（严禁使用单文件 bind mount，防止 `os.Rename` 替换后容器内仍持有旧文件 inode）共享 JSON 格式的抓取目标文件（如 `deploy/generated/targets/`，已加入 `.gitignore`）。
   - 每次更新抓取目标时严格执行**同文件系统原子替换**：写入临时文件 → `fsync` → `os.Rename` 覆盖正式 targets JSON → 对父目录执行 `fsync`，防止 Prometheus 读到未写完的半截 JSON。
2. **强制注入四元身份标签并与容器生命周期同步**：
   - 每个业务容器的 target 条目必须携带完整静态标签：`service`、`deploy_id`、`version`、`slot` 及容器在 `deploypulse-net` 内的可达地址 `<ip>:<port>`。
   - **注册时机**：在 `PRECHECKING` 启动新槽容器后、进入 `SWITCHING` 切流前写入新容器 target，确保流量切入前 Prometheus 抓取已就绪。
   - **摘除时机**：在 `PRECHECKING -> FAILED`（`T6`）清理新槽、`SWITCHING -> OBSERVING`（`T7`）排空下线旧槽、或 `ReconcileOnStartup` 清理残留容器时，同步原子更新 targets 文件移除已停止的容器，避免无效 target 持续产生抓取报错。
3. **安全与反混采红线**：
   - **严禁将宿主机 `/var/run/docker.sock` 挂载给 Prometheus 容器**。
   - **严禁通过 Nginx 代理地址抓取业务 `/metrics`**。
   - 告警规则保留 `le` 标签并按 `deploy_id` 聚合 P99 与 5xx；零流量产生的 `NaN` 不触发误告警，但观测结果必须显式标注 `traffic_observed=false` / `NaN`（在 `S3`/`S4` 故障演练中，若观测到请求增量 `== 0`，演练脚本必须判定为 `FAIL`）。

## 三、方案权衡

| 候选方案 | 改动影响半径 | 潜在失效模式 | 回退成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：`file_sd_configs`（控制面在共享挂载目录原子更新 targets JSON） | `deploy/prometheus.yml`、Compose 目录挂载及 `internal/observability/` targets 写入器 | ① `refresh_interval` 过长会推迟新容器首次抓取（需配置短周期并纳入不等式 B 预算）；② 若误用单文件 bind mount 会导致 inode 不更新（已通过强制目录挂载规避） | 极低（仅涉及 Prometheus 发现配置，不影响业务指标结构） |
| **方案 B（否决）**：`docker_sd_configs`（Prometheus 直连 Docker Daemon） | 需将 `/var/run/docker.sock` 挂载进 Prometheus 容器 | 容器获得宿主机 root 等效的 Docker 控制权，安全暴露面过大；且标签过滤与重启收敛状态难以同控制面 SQLite 保持强一致 | 低（修改 `prometheus.yml` 与 Compose 挂载即可） |
| **方案 C（否决）**：`http_sd_configs`（控制面暴露 HTTP 服务发现接口） | 需在 `internal/api` 新增端点并打通容器访问宿主机控制面的网络 | 控制面崩溃重启瞬间（`S10`）Prometheus 拉取失败易引起目标抖动，且扩大了控制面网络监听暴露面（违背 `ADR-014` 最小监听原则） | 低（修改 `prometheus.yml` 并移除接口） |

## 四、验收标准

1. **配置与权限检查**：`deploy/docker-compose.yml` 中 Prometheus 容器未挂载 `/var/run/docker.sock`，且采用目录方式挂载 targets；`deploy/prometheus.yml` 使用 `file_sd_configs` 直连容器 IP，不抓取 Nginx 转发地址。
2. **动态发现与标签隔离验证（关联 `S2`、`S3`、`S4`、`S7a`、`S7b`）**：
   - 新槽进入 `SWITCHING` 前，Prometheus `/api/v1/targets` 中已出现带正确 `service/deploy_id/version/slot` 标签的活跃目标。
   - `S3`（慢响应 P99）与 `S4`（5xx）按 `deploy_id` 精确触发告警；`S7b` 中携带旧 `deploy_id` 的滞后告警 100% 被过滤。
   - `S7a` 零流量时不产生 `0ms` 假健康延迟，也不触发误告警。
   - 旧槽下线或 `S2` 预检失败清理新槽后，targets 文件中不再残留已销毁容器。

## 五、未实测边界

- 截至 `2026-11-20`，`deploy/docker-compose.yml` 与 `deploy/prometheus.yml` 尚未落盘，宿主机 `os.Rename` 更新共享目录后 Prometheus 容器内 `file_sd_configs` 的实际感知延迟尚未在 Docker Compose `5.7.1` 下实测，需在阶段三监控栈联调与阶段四集成验收中实测确认。
