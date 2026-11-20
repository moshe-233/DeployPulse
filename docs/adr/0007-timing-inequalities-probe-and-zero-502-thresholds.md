# ADR-007：时间窗口数学不等式、预检探针、冷却/熔断与零 502 压测硬门槛

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q07`（来源：`D-NFR-05`）
- **作用范围**：`internal/config/`（`DP-1.5`）、`deploy/`、`internal/deploy/`、`internal/nginx/`、`scripts/bench_zero_502.py`
- **不可变声明**：本文档遵循 Append-Only 纪律，一经采纳不可直接覆盖修订；后续变更须新增 `Superseding` ADR。

---

## 一、背景与事实依据

1. 零 502 蓝绿切流与观察窗自动回滚均受严格物理时序约束（`docs/development-guide.md:147, 226, 229`）：
   - [Docker stop 文档](https://docs.docker.com/reference/cli/docker/container/stop/) 明确停止宽限期结束会直接发送 `SIGKILL`；若超时顺序倒挂，在途请求将被强断产生 `502` 且退出码 `137` 易与 OOM 混淆；
   - Prometheus `rate()`/`increase()` 至少需要 2 个 scrape 样本点起步，加上规则评估、告警 `for` 持续窗、Alertmanager `group_wait` 与投递延迟，若观察窗短于告警链路总耗时，异常版本会被误判为 `SUCCEEDED` 并污染 `services.stable_*`；
   - 首轮调研要求明确零 502 覆盖流量模型边界，禁止从有限 HTTP 压测外推宣称支持无限长流/WebSocket。
2. 全部阈值与压测指标均为**待实测设计门槛 / 验收红线**（当前无运行代码），严禁表述为已实测通过。

---

## 二、最终裁决（冻结不变量）

> 以下全部默认值支持通过 `config.yaml` 覆盖，但 **`internal/config` 启动静态校验必须强制检验全部数学不等式**；任何违反不等式的配置一律 fail-fast 拒绝启动。

### 2.1 不等式 A：排空退出链（防强杀 502）
- **硬不等式**：
  - `0 < max_request_duration < app_shutdown_timeout < drain_timeout < docker_stop_timeout`
  - `max_request_duration <= nginx_worker_shutdown_timeout <= drain_timeout`
- **默认量级（待实测基线）**：
  - `max_request_duration = 5s`
  - `app_shutdown_timeout = 10s`
  - `nginx_worker_shutdown_timeout = 15s`
  - `drain_timeout = 15s`
  - `docker_stop_timeout = 20s`
- **违反后果封堵**：
  - 违反 `max_request_duration < app_shutdown_timeout` → 合法慢请求被应用 `Shutdown(ctx)` 强断致 `502`；
  - 违反 `app_shutdown_timeout < drain_timeout` → 控制面早于应用收尾上界误判排空超时触发 `S6` 失败；
  - 违反 `drain_timeout < docker_stop_timeout` → Docker Daemon 提前 `SIGKILL`（退出码 `137`）撕裂在途 TCP 连接致 `502` 并混淆 OOM；
  - 违反 `max_request_duration <= nginx_worker_shutdown_timeout` → 旧 Nginx worker 提前强退断开客户端。

### 2.2 不等式 B：观察告警链（防漏杀污染 `stable_*`）
- **参数定义与默认量级（待实测基线）**：
  - `scrape_interval = 5s`（Prometheus 抓取周期）
  - `eval_interval = 5s`（Prometheus 规则评估周期）
  - `alert_for = 15s`（告警持续判定窗）
  - `group_wait = 5s`（Alertmanager 首次分组等待）
  - `delivery_margin = 15s`（Webhook 投递、控制面处理与时钟微漂移余量）
  - **复合安全余量精确定义**：`safety_margin = scrape_interval + eval_interval + delivery_margin`（覆盖 `rate()`/`increase()` 双点起步的额外 `1 * scrape_interval` + `1 * eval_interval` + `delivery_margin`，默认值 `5 + 5 + 15 = 25s`）
- **主干不等式与等价工程下界（严格自洽）**：
  - 主干：`observe_duration > scrape_interval + alert_for + group_wait + safety_margin`
  - 展开等价下界：`observe_duration > 2 * scrape_interval + eval_interval + alert_for + group_wait + delivery_margin`
  - 默认数值核验：两式右侧严格等价为 `5 + 15 + 5 + 25 = 50s` 与 `2*5 + 5 + 15 + 5 + 15 = 50s`；默认 **`observe_duration = 60s`** 严格满足 `60s > 50s`（保留 `10s` 余量）。

### 2.3 `PRECHECKING` 健康探针定量默认门槛
- **协议与端点**：HTTP `GET /healthz`（期望 `200 OK`）或 TCP 建连；
- **默认量级**：`probe_interval = 1s`、`probe_single_timeout = 2s`、`probe_success_threshold = 3`（**连续**成功次数，任意单次失败必须将连续成功计数归 `0`）、`precheck_timeout = 30s`；
- **静态校验不等式**：`probe_single_timeout <= precheck_timeout` 且 `probe_interval * probe_success_threshold < precheck_timeout`；超时未达标或容器异常退出立即清理新槽并置 `PRECHECKING -> FAILED`（`T6`）。

### 2.4 冷却、熔断、环形采样与镜像瘦身默认门槛
- **冷却与熔断**：`cooldown_duration = 300s`（演练配置允许下调至 `30s~60s`）；`circuit_breaker_threshold = 3`；
- **观察窗环形采样**：新容器启动即启动 `RingBuffer[Snapshot]` 与 Events 订阅；默认 `sample_interval = 1s`（可配 `200ms~5s`）、容量 `60` 帧、单容器缓冲占用 `<= 2 MiB`（`O(1)` 有界内存）；
- **多阶段镜像瘦身（`demo-app`，`DP-2.5`）**：运行镜像不含 Go 工具链与源码，`ImageInspect.Size` 较单阶段 `golang:*` 完整镜像缩减 `>= 90%` 且目标 `<= 30 MiB`（前后真实体积须由实测构建产出如实记录）。

### 2.5 零 502 覆盖流量模型边界与压测达标线（`DP-P3` / `DP-P6`）
- **覆盖流量模型（In-Scope）**：① HTTP/1.1 并发短连接（`Connection: close`）；② HTTP/1.1 长连接复用（`Connection: keep-alive`）；③ 有界慢请求（`0 < t_req <= max_request_duration`，演练默认 `2s`）。
- **不覆盖流量模型（Out-of-Scope，`NG-V3`）**：无限长流（SSE / gRPC Stream / 无限 Chunked）、WebSocket（`101`）、超 `max_request_duration`/`drain_timeout` 失控请求（触发 `S6` 保旧保护）、L4 裸 TCP/UDP、HTTP/3 QUIC；严禁从有限压测外推。
- **压测负载门槛（`scripts/bench_zero_502.py`）**：并发客户端 `>= 50`（建议 70% `keep-alive` + 30% 短连接）、慢请求（`2s`）占比 `>= 10%`、持续时长 `>= 60s`（覆盖至少 2 次完整蓝绿切流 `blue -> green -> blue`，切流前预热 `>= 5s`、切流后持续 `>= 10s`）、总样本请求 `>= 5,000`。
- **零错硬断言（严格 = 0）**：全周期 `http_502 == 0`、`non_200 == 0`、`tcp_rst/eof/conn_error == 0`、`client_timeout == 0`；响应版本仅含 `{old, new}` 且切流生效后新建连接 100% 命中 `new`。
- **Nginx 原子切流机械门禁**：目录挂载（禁单文件 bind mount）+ `nginx -t -c <candidate-full-config>` 退出码 `0` + 同文件系统 `tmp -> fsync -> os.Rename -> dir fsync` + `nginx -s reload` 退出码 `0` + 实测 HTTP 流量确认新 worker 切换 + upstream 仅含健康目标容器 IP。

---

## 三、备选方案与三维权衡表

| 方案 | 改动影响半径 | 潜在失效模式 | 回滚成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：冻结上述默认值 + 启动强校验不等式 A/B 与探针不等式 + 明确零 502 流量边界 | `internal/config`、监控配置与压测脚本 | 压测机器负载极高时 `50` 并发下慢请求尾部抖动可能逼近 `max_request_duration`，需在 `DP-P6` 实测调优配置值（仍须满足不等式） | 极低（全部阈值参数化于 `config.yaml`，不硬编码） |
| **方案 B（否决）**：不强制配置校验不等式，由人工自由填写超时参数 | 减少少量配置校验代码 | 演练或生产修改单一项参数（如调大 `alert_for` 或调小 `observe_duration`）即可无声破坏观察窗/排空链不变量 | 中（隐蔽线上漏检或 502） |

---

## 四、可证伪验收锚点

1. **配置静态门禁单测（`DP-2.1` / `DP-6.1`）**：向 `internal/config` 注入任意违反不等式 A、不等式 B 或探针不等式的配置样本，启动校验 100% 返回明确错误并拒绝启动。
2. **场景矩阵直通验证**：
   - **`S1`**：`bench_zero_502.py` 满足 `>= 50` 并发、`>= 60s`、`>= 5000` 请求、`>= 10%` 2s 慢请求，全周期 `non_200 == 0`、`conn_reset/eof == 0`、`timeout == 0`；
   - **`S2`**：探针连续 `3` 次前出现失败必归零重计，持续失败至 `precheck_timeout` 或容器退出才置 `FAILED`，旧流量 `non_200 == 0`；
   - **`S3` / `S4`**：在默认观察链参数（`60s > 50s`）下稳定于观察窗到期前收到告警并完成留证回滚；
   - **`S12`**：损坏候选配置经 `nginx -t -c` 拦截（非 `0` 退出码），线上配置与流量 `0` 变动。

---

## 五、未实测假设显式声明

- **截至 2026-11-20 全部数值均为「待实测验收门槛」**：零 502 压测、多阶段镜像瘦身前后体积、Prometheus `file_sd_configs` 重载叠加不等式 B 实测端到端告警延迟、`RingBuffer` 实际内存占用均**尚未在本机实测**，严禁在 `DP-P2`/`DP-P5`/`DP-P6` 完成真实跑测前宣称已达标。
