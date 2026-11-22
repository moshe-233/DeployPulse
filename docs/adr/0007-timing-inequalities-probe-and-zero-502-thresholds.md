# ADR-007：时序数学不等式、健康探针、冷却/熔断与零 502 压测门槛

- **状态**：`Accepted`
- **替代指向**：R02 的 worker 与停止语义由 [ADR-020](0020-drain-and-stop-semantics.md) supersede；其余观察告警与探针约束继续有效。
- **日期**：`2026-11-20`
- **对应议题**：`Q07`
- **作用范围**：`internal/config/`、`deploy/`、`internal/deploy/`、`internal/nginx/`、`scripts/bench_zero_502.py`
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。

## 一、背景与依据

1. 零 502 蓝绿切流与观察窗自动回滚受客观物理时序约束：
   - [Docker container stop 文档](https://docs.docker.com/reference/cli/docker/container/stop/) 指出停止宽限期结束后会发送 `SIGKILL`；若各层超时关系倒挂，在途请求会被强制掐断产生 `502`，且退出码 `137` 容易与 OOM 混淆。
   - Prometheus 的 `rate()`/`increase()` 至少需要 2 个抓取样本点，叠加规则评估周期、告警 `for` 持续时间、Alertmanager `group_wait` 与 Webhook 投递耗时后，若观察窗（`observe_duration`）短于告警链路总耗时，故障版本会在告警送达前被误判为 `SUCCEEDED` 并污染 `services.stable_*` 基线。
   - 需明确界定零 502 承诺所覆盖的流量模型，不能从有界 HTTP/1.1 压测外推宣称支持无限长连接或 WebSocket。
2. 本文冻结的所有数值与压测指标均为**待实测设计门槛与验收红线**（当前尚未编写业务代码），严禁在实测前表述为已验证通过。

## 二、决策内容

> 以下默认参数均可通过 `config.yaml` 调整，但 **`internal/config` 在启动时必须强制校验全部数学不等式**；任何违反不等式的配置一律 fail-fast 拒绝启动。

### 2.1 不等式 A：排空退出链（防强杀导致 502）

- **硬性数学不等式**：
  - `0 < max_request_duration < app_shutdown_timeout < drain_timeout < docker_stop_timeout`
  - `max_request_duration <= nginx_worker_shutdown_timeout <= drain_timeout`
- **默认配置基线**：
  - `max_request_duration = 5s`
  - `app_shutdown_timeout = 10s`
  - `nginx_worker_shutdown_timeout = 15s`
  - `drain_timeout = 15s`
  - `docker_stop_timeout = 20s`
- **约束原因**：
  - 若违反 `max_request_duration < app_shutdown_timeout`：正常的有界慢请求会被应用 `http.Server.Shutdown(ctx)` 超时强断，导致 `502`。
  - 若违反 `app_shutdown_timeout < drain_timeout`：控制面会在应用正常收尾结束前过早判定排空超时（触发 `S6`）。
  - 若违反 `drain_timeout < docker_stop_timeout`：Docker Daemon 会在排空窗口结束前发送 `SIGKILL`（退出码 `137`），直接撕裂在途 TCP 连接产生 `502` 并干扰 OOM 诊断。
  - 若违反 `max_request_duration <= nginx_worker_shutdown_timeout`：旧 Nginx worker 会在慢请求完成前强制退出断开客户端。

### 2.2 不等式 B：观察告警链（防漏检污染 `stable_*`）

- **参数定义与默认配置基线**：
  - `scrape_interval = 5s`（Prometheus 抓取周期）
  - `eval_interval = 5s`（Prometheus 规则评估周期）
  - `alert_for = 15s`（告警 `for` 持续判定时间）
  - `group_wait = 5s`（Alertmanager 首次分组等待时间）
  - `delivery_margin = 15s`（Webhook 网络投递、控制面处理与时钟微漂移余量）
  - **复合安全余量（`safety_margin`）**：`safety_margin = scrape_interval + eval_interval + delivery_margin`（涵盖 `rate()`/`increase()` 双样本点起步所需的额外 `1 * scrape_interval`、`1 * eval_interval` 及 `delivery_margin`，默认值为 `5s + 5s + 15s = 25s`）。
- **主干不等式与展开式（完全等价）**：
  - 主干形式：`observe_duration > scrape_interval + alert_for + group_wait + safety_margin`
  - 展开形式：`observe_duration > 2 * scrape_interval + eval_interval + alert_for + group_wait + delivery_margin`
  - 默认数值核验：两式右侧下界均为 `5s + 15s + 5s + 25s = 50s`（即 `2*5s + 5s + 15s + 5s + 15s = 50s`）；默认 **`observe_duration = 60s`** 严格满足 `60s > 50s`（预留 `10s` 缓冲）。

### 2.3 `PRECHECKING` 健康探针默认基线

- **探针协议**：HTTP `GET /healthz`（期望 `200 OK`）或 TCP 端口建连。
- **默认参数**：`probe_interval = 1s`、`probe_single_timeout = 2s`、`probe_success_threshold = 3`（**连续**成功次数，中途任一单次失败必须将连续成功计数归 `0`）、`precheck_timeout = 30s`。
- **静态校验不等式**：`probe_single_timeout <= precheck_timeout`，且 `probe_interval * probe_success_threshold < precheck_timeout`。若超时仍未达标或容器异常退出，立即清理新槽容器并执行 `PRECHECKING -> FAILED`（`T6`）。

### 2.4 冷却、熔断、环形采样与镜像瘦身门槛

- **冷却与熔断**：`cooldown_duration = 300s`（故障演练允许在配置中调至 `30s~60s`）；`circuit_breaker_threshold = 3`。
- **观察窗环形采样**：新容器启动时同步开启 `RingBuffer[Snapshot]` 周期采样与 Docker Events 订阅；默认 `sample_interval = 1s`（可配置 `200ms~5s`）、容量 `60` 帧、单容器缓冲内存占用 `<= 2 MiB`（`O(1)` 有界内存）。
- **多阶段构建镜像瘦身（`demo-app`）**：运行态镜像不含 Go 编译工具链与源码，`ImageInspect.Size` 较单阶段 `golang:*` 基线镜像体积缩减 `>= 90%` 且 `<= 30 MiB`（构建前后的真实体积须在实测后如实归档）。

### 2.5 零 502 覆盖流量范围与压测门槛

- **覆盖流量范围（In-Scope）**：① HTTP/1.1 并发短连接（`Connection: close`）；② HTTP/1.1 长连接复用（`Connection: keep-alive`）；③ 有界慢请求（`0 < t_req <= max_request_duration`，演练默认 `2s`）。
- **不覆盖流量范围（Out-of-Scope，`NG-V3`）**：无限长连接/流（SSE、gRPC Stream、无限 Chunked）、WebSocket（`101`）、超过 `max_request_duration`/`drain_timeout` 的失控超长请求（走 `S6` 排空超时保护）、L4 裸 TCP/UDP、HTTP/3 QUIC。
- **压测负载门槛（`scripts/bench_zero_502.py`）**：并发客户端 `>= 50`（建议 70% `keep-alive` + 30% 短连接）、2s 慢请求占比 `>= 10%`、持续压测时长 `>= 60s`（期间至少完成 2 次完整蓝绿切流 `blue -> green -> blue`，切流前预热 `>= 5s`、切流后稳态观测 `>= 10s`）、累计请求总数 `>= 5,000`。
- **零错误断言**：压测全周期内 `http_502 == 0`、`non_200 == 0`、`tcp_rst/eof/conn_error == 0`、`client_timeout == 0`；响应版本号仅含 `{old, new}`，且切流生效后新建连接 100% 命中 `new`。
- **Nginx 原子切流步骤**：采用目录挂载（严禁单文件 bind mount）→ 生成完整候选配置并执行 `nginx -t -c <candidate-full-config>`（确认退出码 `0`）→ 同文件系统 `tmp -> fsync -> os.Rename -> dir fsync` → `nginx -s reload`（确认退出码 `0`）→ 发起真实 HTTP 请求确认流量已切至新槽 → upstream 仅保留健康目标容器 IP。

## 三、方案权衡

| 候选方案 | 改动影响半径 | 潜在失效模式 | 回退成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：冻结默认基线 + 启动时强制校验不等式 A/B 与探针不等式 + 明确零 502 流量边界 | `internal/config`、监控栈配置与压测脚本 | 宿主机负载极高时，`50` 并发下的 2s 慢请求尾延迟可能接近 `max_request_duration`，需在集成测试中结合实测微调参数（仍须满足不等式） | 极低（所有超时参数均由 `config.yaml` 配置，无硬编码） |
| **方案 B（否决）**：启动时不校验时序不等式，由用户自由配置超时参数 | 减少少量配置校验代码 | 修改单个参数（如调大 `alert_for` 或调小 `observe_duration`）即可无声破坏排空或告警窗口，引发线上 502 或故障漏检 | 中（排查隐蔽时序导致的偶发漏告警成本高） |

## 四、验收标准

1. **配置静态校验单测**：向 `internal/config` 输入任意违反不等式 A、不等式 B 或探针不等式的配置，启动校验 100% 返回明确错误并拒绝启动。
2. **场景验收对齐**：
   - **`S1`**：`bench_zero_502.py` 在 `>= 50` 并发、`>= 60s`、`>= 5,000` 请求、`>= 10%` 2s 慢请求下，全周期 `non_200 == 0`、`conn_error == 0`、`timeout == 0`。
   - **`S2`**：健康探针在连续成功 `3` 次前若出现单次失败则立即归零重计，直至超时或容器退出才置 `FAILED`，旧槽流量零错误。
   - **`S3` / `S4`**：在默认观察链参数（`60s > 50s`）下，观察窗到期前稳定收到告警并完成留证与自动回滚。
   - **`S12`**：注入语法损坏的 Nginx 候选配置时被 `nginx -t -c` 拦截，线上配置与流量零变动。

## 五、未实测边界

- 截至 `2026-11-20`，上述数值均为待实测验收门槛：零 502 压测、多阶段镜像瘦身前后真实体积、Prometheus `file_sd_configs` 重载叠加不等式 B 的端到端告警延迟、`RingBuffer` 实际内存占用均待后续实现与集成阶段实测验证。
