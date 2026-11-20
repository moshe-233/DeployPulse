# ADR-005：Prometheus 动态业务容器采用 `file_sd_configs` 原子文件服务发现

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q05`（来源：`D-NFR-04`）
- **作用范围**：`deploy/prometheus.yml`、`deploy/docker-compose.yml`、`internal/observability/`、`internal/deploy/`
- **不可变声明**：本文档遵循 Append-Only 纪律，一经采纳不可直接覆盖修订；后续变更须新增 `Superseding` ADR。

---

## 一、背景与事实依据

1. 业务 5xx 比率与 P99 延迟指标必须由 Prometheus **直接抓取各业务容器 `/metrics`**；严禁经 Nginx 负载入口间接抓取，否则蓝绿双槽位并发存活期间会随机命中不同实例导致 Counter 重置/混合与标签归因污染（`docs/development-guide.md:175, 227, 229`）。
2. [Alertmanager Webhook](https://prometheus.io/docs/alerting/latest/configuration/#webhook_config) 与 [Prometheus 查询函数](https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) 的调研结论明确：
   - 仅凭时间戳过滤不能可靠隔离 PromQL 滑动窗口中的上一版本残余样本，抓取目标必须稳定携带 **`service`、`deploy_id`、`version`、`slot`** 四元身份标签；
   - 经典 Histogram 分位数聚合必须保留 `le` 标签并按 `deploy_id` 隔离；无流量时 `histogram_quantile` 返回 `NaN`，不得静默伪装为 `0ms` 健康。
3. 蓝绿双槽位每次发版均会创建新容器并分配新的 `deploypulse-net` IP，因此必须采用无需引入 Consul/etcd（`NG-A2`）的轻量动态发现方案。

---

## 二、最终裁决（冻结不变量）

1. **统一采用 Prometheus 原生 `file_sd_configs`**：
   - `deploypulsed` 在宿主机与 Prometheus 容器共享的**目录挂载**（禁止单文件 bind mount 防 `rename` 后旧 inode 残留）内维护 JSON 格式的 targets 文件（位于运行态生成目录如 `deploy/generated/targets/`，已由 `.gitignore:15` 忽略）；
   - 每次目标集合变更严格执行**原子写入**：同文件系统写临时文件 → `fsync` → `os.Rename` 覆盖正式 targets JSON → 目录 `fsync`，杜绝 Prometheus 读到半截 JSON。
2. **强制四元身份标签与目标生命周期对齐**：
   - 每个业务容器 target 条目必须附带完整静态标签：`service`、`deploy_id`、`version`、`slot`（以及目标在 `deploypulse-net` 内的容器可达地址 `<ip>:<port>`）；
   - **注册时机**：在 `PRECHECKING` 启动新槽位容器后、进入 `SWITCHING` 前写入新容器 target，确保切流瞬间即有抓取就绪；
   - **摘除时机**：`PRECHECKING -> FAILED`（`T6`）清理新槽位、`SWITCHING -> OBSERVING`（`T7`）排空停止旧槽位、或 `ReconcileOnStartup` 清理无效槽位时同步原子更新 targets，移除已退出槽位防止陈旧 target 持续报 scrape 错。
3. **权限最小化与反混采红线**：
   - **严禁将 `/var/run/docker.sock` 挂载给 Prometheus 容器**；
   - **严禁经 Nginx 代理抓取业务 `/metrics`**；
   - 保留 `le` 标签并按 `deploy_id` 聚合 P99/5xx；无流量导致 `NaN` 不触发误告警，但观测记录须显式标注 `traffic_observed=false` / `NaN`（演练脚本 `S3`/`S4` 检测到请求增量 `== 0` 必判 `FAIL`）。

---

## 三、备选方案与三维权衡表

| 方案 | 改动影响半径 | 潜在失效模式 | 回滚成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：`file_sd_configs`（控制面原子写共享目录 JSON targets） | `deploy/prometheus.yml`、Compose 共享目录挂载与 `internal/observability/` targets 写入器 | ① `refresh_interval` 过大导致新容器延迟被抓（需设 `<= 5s` 配合不等式 B）；② 误用单文件 bind mount 导致 Prometheus 读旧 inode（通过强制目录挂载封堵） | 极低（仅调整 Prometheus scrape 配置，不改业务指标格式） |
| **方案 B（否决）**：`docker_sd_configs`（Prometheus 直连 Docker Daemon） | 需将 `/var/run/docker.sock` 挂载进 Prometheus 容器 | 显著扩大安全权限面（容器内获得宿主机等效 root 级 Docker 控制权），且标签过滤与重启收敛状态解耦于控制面 DB | 低（改 `prometheus.yml` 与 Compose 挂载） |
| **方案 C（否决）**：`http_sd_configs`（控制面暴露 HTTP SD 端点） | 需在 `internal/api` 新增发现接口并处理跨容器访问控制面端口 | `deploypulsed` 重启瞬间（`S10`）HTTP SD 拉取失败导致 targets 抖动，且扩大控制面网络暴露面（与 `ADR-014` 最小监听面相左） | 低（改 `prometheus.yml` 与移除端点） |

---

## 四、可证伪验收锚点

1. **配置与安全门禁（`DP-5.2`）**：`deploy/docker-compose.yml` 中 Prometheus 服务**不挂载** `/var/run/docker.sock`，挂载 targets 共享**目录**；`deploy/prometheus.yml` 使用 `file_sd_configs` 且不以 Nginx 地址作为业务 `/metrics` 抓取目标。
2. **动态发现与标签隔离验收（关联 `S3`、`S4`、`S7a`、`S7b`）**：
   - 新槽位进入 `SWITCHING` 前，Prometheus `/api/v1/targets` 出现带正确 `service`/`deploy_id`/`version`/`slot` 标签的活跃 target；
   - `S3`（慢响应 P99）与 `S4`（5xx）按 `deploy_id` 精确隔离触发告警，`S7b` 上一版旧 `deploy_id` 告警 100% 被过滤；
   - `S7a` 零流量时不产生假健康 `0ms` 断言，也不触发误告警；
   - 旧槽位下线或 `S2` 预检失败清理新槽位后，targets 文件中不再残留已清理容器条目。

---

## 五、未实测假设显式声明

- **截至 2026-11-20 尚未实测**：尚未编写 `deploy/docker-compose.yml` 与 `deploy/prometheus.yml`，尚未在本机 Docker Compose `5.7.1` 下实测宿主机 `os.Rename` 写入共享目录后 Prometheus 容器内 `file_sd_configs` 的实际文件重载延迟（`refresh_interval` 对不等式 B 观察窗的影响须在 `DP-P5`/`DP-P6` 实测核验）。
