# DeployPulse Demo App Design

**日期**：2026-11-24

**范围**：P3-03 `demo-app` 被测服务

## 前置交付与验收场景

2026-11-24 在 `ai/p3-01-config-store@8a95ed2` 复测 `go test -race -count=1 ./internal/config/... ./internal/store/...`，两包通过。三个候选提交分别交付严格配置加载 `49d0d1c`、SQLite 连接设置 `7c5bceb` 和生命周期事务 `8a95ed2`。回归入口包括该候选树的 `internal/config/loader_test.go:114`、`internal/store/sqlite_test.go:13` 与 `internal/store/transactions_test.go:15`。`main` 和 P3-03 的共同基线为 `12aac2e`，两者均未包含 P3-01 候选。P3-03 直接消费冻结的指标契约，无需导入 `internal/config` 或 `internal/store`。

| 场景 | 本分支可验证的观察量 | 后续集成断言 |
| --- | --- | --- |
| S1 切流 | `/api/ping` 的版本和槽位能区分新旧实例 | Nginx 切流期间持续请求的成功率 |
| S2 预检 | `probe_fail` 使探针返回 503，业务仍返回 200 | 预检阻止切流，旧槽继续服务 |
| S3 / S4 告警 | 业务延迟进入 Histogram，500 进入请求计数 | 正流量下 Prometheus 规则、告警回调及回滚 |
| S5a / S5b 退出归因 | 同为 137 时，用 Docker 的 `OOMKilled`、OOM 事件及内核计数区分内存耗尽和外部 SIGKILL | 报告冻结、归因入库及观察窗内回滚 |
| S6 排空 | 业务请求在途时 Gauge 大于零，完成后归零；有界请求能跨 TERM 完成 | 切走流量后排空超时保留旧容器 |

场景来源见 `docs/spec/stage1-scope-and-acceptance.md:58` 至第 64 行，镜像的体积和缩减率要求见同文件第 50 行。

## 意图

实现一个无外部运行时依赖的 Go HTTP 被测服务，用于蓝绿发布、Prometheus 采集、故障留证、自动回滚和优雅排空的真实演练。服务只负责提供稳定的 HTTP 入口、Prometheus 指标和受控故障模式，发布编排、Docker Engine 调用、采样、报告和告警处理由其他模块完成。

## 目标

- 提供 `GET /healthz`、`GET /api/ping` 和 `GET /metrics`。
- `none` 表示正常运行，`probe_fail`、`slow`、`error_5xx`、`oom` 分别触发四种演练故障。
- 记录固定路由模板、方法和状态码维度的 HTTP 请求计数。
- 记录固定桶的请求延迟 Histogram。
- 暴露不包含探针与指标抓取的业务在途请求 Gauge。
- 在 `SIGINT` 或 `SIGTERM` 后停止接受新连接，并通过 `http.Server.Shutdown` 等待在途请求完成。
- 通过真实内存分配和逐页写入触发容器 cgroup 的内核 OOM，禁止用 panic、手工退出码或软件内存上限伪造 OOM。
- 运行镜像使用多阶段构建，只打包可执行文件。使用同一源码构建的含工具链单阶段镜像作基线，通过 Docker Image Inspect 比较字节数，要求运行镜像不超过 30 MiB 且缩减至少 90%。

## 非目标

- 不实现 DeployPulse 管理 REST API、Webhook、Docker SDK、SQLite、Prometheus Server 或 Alertmanager。
- 不把服务身份标签复制进应用指标。`service`、`deploy_id`、`version`、`slot` 由 `file_sd` 目标标签提供。
- 不接受请求传入路径、命令、挂载、构建上下文或 Dockerfile。
- 不新增第三方 Go 依赖，不修改 `go.mod`、`go.sum`、`internal/domain`、`internal/wire` 或 `contracts`。
- 不增加 `FAULT_MODE` 之外的顶层故障枚举。外部 `SIGKILL`、panic 和 exit 0 由验收流程注入，用于验证 `docker_die` 分类。

## 反目标

- 不能用 `os.Exit(137)`、panic 或人为构造 Docker 事件冒充 OOM。
- 不能用不受限的请求参数制造任意延迟或任意内存分配。
- 不能让 `/metrics` 抓取本身增加业务请求计数或永久阻塞排空。
- 不能在优雅退出时直接关闭连接，导致有界在途请求被重置。
- 不能将零流量或缺失数据编码为伪造的 `0ms` 健康延迟。

## 约束

- P3-03 的写集合仅为 `demo-app/**`，实现不得改动共享契约和其他包。
- Go HTTP 服务使用标准库 `net/http`，指标序列化使用标准库。
- `http_requests_total` 的标签固定为 `route`、`method`、`status`。
- `http_request_duration_seconds` 使用标准 Prometheus Histogram，桶为 `0.005`、`0.01`、`0.025`、`0.05`、`0.1`、`0.25`、`0.5`、`1`、`2.5`、`5`、`10`、`30` 秒。
- `http_in_flight_requests` 是非负整数 Gauge，业务请求进入处理函数后增加，完成或取消时减少。
- `/healthz` 在 `probe_fail` 下返回 `503`，其余模式返回 `200`。
- `/api/ping` 在 `slow` 下默认延迟约 2 秒，在 `error_5xx` 下返回 `500`，在 `oom` 下分配并触碰页面直到进程被内核杀死。
- `slow` 的延迟只能来自固定服务配置。为 S6 排空演练保留一个受限的 `DEMO_SLOW_DURATION` 容器环境变量覆盖，使用 Go duration 字符串，默认 `2s`，最大值为 20 秒，不能由请求参数覆盖。
- 进程收到 `SIGINT` 或 `SIGTERM` 后使用 `http.Server.Shutdown`，关闭等待时间由 `APP_SHUTDOWN_TIMEOUT` 控制，默认 10 秒。
- 服务身份与运行信息通过容器环境变量注入，响应和日志可使用 `DEPLOYPULSE_SERVICE`、`DEPLOYPULSE_VERSION`、`DEPLOYPULSE_SLOT`，缺省值为空字符串不改变指标标签集合。
- OOM 演练容器使用 `--memory 32m --memory-swap 32m`，不使用 `--rm`，先收集 Inspect、Events、Logs 和 cgroup 证据，再删除容器。

## 方案

### 方案 A：标准库 HTTP 与自有 Prometheus 序列化

只修改 `demo-app/**`，以 `net/http`、`sync/atomic`、`time` 和标准库文本写出 Prometheus exposition。实现需要自行覆盖 Histogram 桶边界、并发计数、请求取消和优雅退出，但不引入共享依赖，镜像体积和回退范围最小。

### 方案 B：引入 `prometheus/client_golang`

复用成熟的 Counter、Histogram 和 Gauge 实现，但需要修改受保护的 `go.mod` 与 `go.sum`，扩大 P3-03 影响范围，并增加依赖下载、镜像体积和共享契约受控集成成本。

### 方案 C：使用 Python 或 Shell 实现靶标

可以快速提供 HTTP 入口，但偏离仓库 Go 技术基线，运行镜像需要额外解释器或依赖，指标并发语义与真实 OOM 行为也更难保持稳定。

## 选择

采用方案 A。它完全符合 P3-03 的 `demo-app/**` 写集合，不需要共享契约变更，不增加依赖，适合通过多阶段 Go 构建得到小型运行镜像。自有指标实现的风险由单元测试、并发竞态测试和真实容器演练承担。

## HTTP 行为

| 路由 | 正常 | `probe_fail` | `slow` | `error_5xx` | `oom` |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `GET /healthz` | `200` | `503` | `200` | `200` | `200` |
| `GET /api/ping` | `200` | `200` | 固定延迟后 `200` | `500` | 分配并逐页写入内存，直到容器被内核杀死 |
| `GET /metrics` | Prometheus 文本 | Prometheus 文本 | Prometheus 文本 | Prometheus 文本 | OOM 前可抓取 |

`GET /api/slow` 是与 `FAULT_MODE` 完全独立的 S1 专用有界慢请求路由：仅接受受限 `?delay_ms=<0..20000>`（非法或超界返回 `400`），计入 `http_in_flight_requests`、`http_requests_total`（`route="/api/slow"`）与 `http_request_duration_seconds`，但不参与 `route="/api/ping"` 的 P99/5xx 告警，从而让零 502 压测的真实 2s 慢请求不会误触发自动回滚。

未知路径返回 `404`，不支持的方法返回 `405` 并设置 `Allow: GET`。业务响应使用 JSON，响应内容包含服务、版本、槽位和当前故障模式，便于切流验收确认当前容器身份。

## 指标

`http_requests_total` 按固定路由模板、方法和最终状态码计数。已知路径使用字面路径标签，未匹配路径统一使用 `route="unknown"`。标准 HTTP 方法保留原名，扩展方法合并为 `OTHER`。健康检查、抓取、404 和 405 都会留下观测记录。告警表达式按 `route="/api/ping"` 选择序列，因此访问这个路径所得的 405 也会进入请求总量。

`http_request_duration_seconds` 输出标准 `_bucket`、`_sum` 和 `_count`。每个 HTTP 请求在写响应状态后记录最终状态码和从进入处理函数开始计算的耗时。Histogram 的 `+Inf` 桶必须始终输出。`/metrics` 的本次抓取在响应内容生成后记录，因此不会递归包含自身当前样本。

`http_in_flight_requests` 只统计 `/api/ping` 业务请求。请求进入处理函数时递增，返回、取消、故障注入结束或服务关闭时递减。通过 `defer` 保证所有路径平衡，供排空逻辑直接读取。

## 故障注入

- `none`：所有路由按正常路径运行。
- `probe_fail`：只让 `/healthz` 返回 `503`，不改变业务请求。
- `slow`：只让 `/api/ping` 等待固定时长后返回 `200`。`DEMO_SLOW_DURATION` 使用 Go duration 字符串，默认值为 `2s`，可由受限环境变量设置到不超过 20 秒，服务启动时拒绝非法值。
- `error_5xx`：只让 `/api/ping` 返回固定 `500` JSON，仍然记录请求计数与耗时。
- `oom`：在 `/api/ping` 上一次性触碰最多 40 MiB 的页面，整个实例共享一次注入机会。该量足以超过验收容器的 32 MiB 硬限制，也为误在无内存限制环境中启动的服务设定了分配上限。如果分配后服务仍存活，请求显式返回错误。真实 OOM 由内核触发，并由容器外的证据判定。

## 优雅退出

主程序使用 `signal.NotifyContext` 接收 `SIGINT` 和 `SIGTERM`。收到信号后记录结构化 JSON 日志，调用 `http.Server.Shutdown`，等待已有请求在 `APP_SHUTDOWN_TIMEOUT` 内返回。停止监听后不再接受新业务请求。若等待超时，服务返回带有 `shutdown_error` 的非 nil 错误并由主程序以非零状态退出，不发送额外的强制关闭信号。测试必须区分有界请求正常完成和超时请求被终止。

## 验证设计

### 单元与竞态测试

- 路由测试覆盖每个故障模式的状态码、JSON 响应和未知方法。
- 指标测试覆盖请求计数、状态码维度、Histogram 桶、`+Inf`、`sum`、`count` 和在途计数回到零。
- 并发测试覆盖多个业务请求同时更新指标，使用 `go test -race`。
- 配置测试覆盖未知故障模式、非法慢延迟、超过 20 秒的延迟和无效关闭超时。
- 优雅退出测试启动真实服务子进程，发起有界慢请求后发送 `SIGTERM` 与 `SIGINT`，断言请求完成、进程退出和指标没有负在途值。

### 真实 OOM

1. 构建多阶段镜像并用 `docker create` 创建容器，设置 `FAULT_MODE=oom`、`--memory 32m`、`--memory-swap 32m`。
2. 在启动前订阅该容器的 `oom` 与 `die` 事件，随后启动容器并请求 `/api/ping`。
3. 启动后解析 `/proc/<pid>/cgroup`，持续记录 `memory.current`、`memory.max`、`memory.events` 和 `memory.events.local`。
4. 容器退出后读取真实 Inspect、退出码、`OOMKilled`、事件和最多 200 行日志。
5. 正向通过条件为 `OOMKilled=true`、退出码 `137`、存在 Docker `oom` 事件，并且两个 cgroup 事件视图的 `oom_kill` 都相对启动前增加。
6. 不使用 `--rm`，冻结证据后再删除容器。任何不可读数据必须记录 `unavailable` 和实际原因。
7. 使用 `docker kill --signal KILL` 做反向测试。退出码可以是 `137`，但 `OOMKilled=false`，该结果用于验证非 OOM 退出不能误标为 `docker_oom`。

## 交付文件

- `demo-app/main.go`：进程入口、HTTP Server、信号处理和 JSON 日志。
- `demo-app/metrics.go`：线程安全指标状态和 Prometheus exposition。
- `demo-app/faults.go`：故障模式、固定延迟及关闭时限的配置校验。
- `demo-app/server_test.go`、`demo-app/faults_metrics_test.go`：HTTP、指标、配置、故障与优雅退出测试。
- `demo-app/Dockerfile`：多阶段构建和非 root 运行镜像。
- `demo-app/.dockerignore`：排除源码外的构建上下文内容。
- `demo-app/verify_oom.sh`、`demo-app/sample_cgroup.py`：宿主机 Docker 演练与 cgroup v2 采样。运行脚本前确认当前用户可访问本机 Docker Unix socket 和宿主 PID 的 `/proc` 视图，并有 Bash、Python 3、jq、curl 和 GNU coreutils。

在仓库根目录运行以下命令。每次演练打印独立的证据目录，包含容器最终 Inspect、Docker 事件、退出码、日志、cgroup 基线与变化量，以及清理结果。

```sh
docker build -t deploypulse/demo-app:p3-03 demo-app
demo-app/verify_oom.sh --image deploypulse/demo-app:p3-03
demo-app/verify_oom.sh --sigkill --image deploypulse/demo-app:p3-03
```

## 已裁决的实现细节

- `/healthz`、`/api/ping`、`/metrics`、`unknown` 是固定路由标签值。`HEAD` 不复用 `GET`，返回 `405` 和 `Allow: GET`。
- `DEMO_SLOW_DURATION` 使用 Go duration 字符串，缺省为 `2s`，允许范围为大于零且不超过 `20s`。
- 优雅退出超时返回错误并使进程非零退出，禁止额外的强制关闭操作。

## 留给实现者的决定

- 采用标准库 `net/http`，不改共享依赖。
- 使用单进程服务，监听地址默认 `:8080`。
- 使用原子计数器和受互斥保护的 Histogram 快照生成。
- 通过服务启动时解析并校验环境变量，拒绝未知故障模式和超界慢延迟。
- 真实 OOM 只作为容器级集成验收，不在普通单元测试中执行。
