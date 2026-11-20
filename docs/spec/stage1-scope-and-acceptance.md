# SDLC 阶段一：需求、范围与验收标准

> **基线状态**：需求范围与验收标准已冻结，宿主环境可行性已于 2026-11-20 完成前置验证；产品业务代码尚未实现或验收。本文定义“做什么、哪些边界不可突破、什么结果算验收通过”。技术架构与契约交付进度见[阶段二文档](stage2-architecture-and-contracts.md)，项目当前所处阶段见 [README](../../README.md)。

## 目标与核心流程

面向非 Kubernetes 的单机与轻量容器托管场景，支持操作者通过 CLI 或 Git Webhook 触发发布：新容器预检通过后执行蓝绿无损切流，在观察窗内基于真实监控告警与容器事件完成故障留证和自动回滚，并提供状态、发布历史与事故报告查询。人工负责定义范围、关键架构裁决与最终验收；AI 在当次授权范围内辅助设计、编码与验证。

- **正常发布**：校验受控构建来源 → 构建镜像并记录 SHA-256 指纹 → 启动新槽容器并执行健康预检 → Nginx 平滑切流并排空旧连接 → 进入观察窗监控 → 确认无异常后推进稳定版本基线。
- **异常处置**：预检失败时清理新槽并保留旧服务；观察窗内发生异常时先冻结留证，再按条件触发自动回滚；连续失败或自动回滚失败时触发熔断（`OPEN`），需人工回滚止血或显式解锁（`unlock`）恢复。观察窗结束后发生的异常仅留证告警，不自动回滚，由人工评估是否回滚。
- **审计查询**：CLI 提供 `deploy`、`status`、`history`、`rollback`、`unlock`、`report` 六个子命令，支持表格与 `--json` 输出；每次回滚均创建独立发布单并通过 `rollback_of` 关联原单，已成功（`SUCCEEDED`）的历史记录不可篡改。

## 范围与 Non-Goals

- **v1 运行形态与 7 处对外 I/O**：在 Linux（cgroup v2）宿主机上原生运行单实例 `deploypulsed`，配合 Docker Compose 运行四组件（Nginx、Prometheus、Alertmanager、Grafana）。对外交互边界共 7 处：
  1. CLI（`deploy` / `status` / `history` / `rollback` / `unlock` / `report`）
  2. 本地回环管理 REST API（支持可选静态 Bearer Token）
  3. `POST /webhook/git`（HMAC-SHA256 验签 + 静态构建白名单）
  4. `POST /webhook/alertmanager`（仅限 Docker 内网回调）
  5. Docker Engine SDK（`github.com/moby/moby/client` + Events 订阅）
  6. Prometheus `/metrics` 暴露与 `file_sd_configs` 动态目标文件
  7. 同源生成的 `.json` 与 `.md` 故障留证报告
- **架构永久禁区（`NG-A1`～`NG-A6`，全周期禁止）**：
  - `NG-A1`：不做 Web 管理后台或前端工程
  - `NG-A2`：不做多机集群编排或引入 Consul/etcd
  - `NG-A3`：不引入 MySQL/PostgreSQL/Redis/消息队列等外部重型存储与中间件
  - `NG-A4`：不做用户账号登录、RBAC 权限树或多租户体系
  - `NG-A5`：不新增第 8 个顶层状态或第 5 张核心业务表
  - `NG-A6`：生产代码严禁 Shell 包装 Docker CLI、严禁使用 Mock 冒充真实调用或填 `0` 伪造指标
- **首版边界（`NG-V1`～`NG-V9`，v1 不做）**：
  - `NG-V1`：控制面 `deploypulsed` 不全容器化部署
  - `NG-V2`：不承诺非 Linux 宿主机或 cgroup v1 兼容性
  - `NG-V3`：零 502 切流不覆盖 WebSocket、gRPC 长流、SSE、L4 裸 TCP/UDP 或 HTTP/3
  - `NG-V4`：不做按权重金丝雀灰度或同槽位多副本扩缩容
  - `NG-V5`：不做远端镜像仓库 Push/Pull 鉴权、镜像签名或跨架构构建
  - `NG-V6`：不做业务数据库 Schema 或有状态数据的自动迁移与回滚
  - `NG-V7`：不做熔断 `OPEN` 自动半开恢复、多级审批流或 IM 通知插件
  - `NG-V8`：不做 Nginx TLS 证书终结、ACME 自动签发或 WAF
  - `NG-V9`：不做多实例 `deploypulsed` 双活高可用

## 质量与交付要求

以下为产品验收红线（均待后续实现并实测验证）。状态迁移 `T1～T10`、数据库约束与时序不等式 A/B 的完整设计见[阶段二文档](stage2-architecture-and-contracts.md)；`S1～S13` 为验收场景编号，而非开发阶段划分。

| 维度 | 验收标准 |
| :--- | :--- |
| **切流可用性** | HTTP/1.1 并发 `>= 50`（含 `keep-alive` 及 `>= 10%` 的 2s 慢请求），持续压测 `>= 60s`、覆盖 `>= 2` 次完整切流、累计请求 `>= 5,000`；全周期 `http_502`、全部 `non_200`、连接错误（`conn_error`）与客户端超时（`timeout`）均为 `0`。仅覆盖有界 HTTP/1.1 请求，不外推至无限长流。 |
| **故障安全** | 新槽预检失败绝不影响旧槽线上流量；排空超时保留旧容器继续服务完在途请求，严禁强杀；控制面崩溃重启后状态机与服务锁自动收敛；禁止递归自动回滚，运行期禁止仅凭 TTL 或 PID 强抢有效锁。 |
| **证据真实性** | 直连真实 Docker SDK、捕获真实内核 OOM；`/proc` 不可读或容器瞬亡时显式标记 `unavailable` 并附原因，严禁填 `0`；零流量时的 `NaN` 不得伪装成 `0ms` 健康延迟；单容器环形采样缓冲占用 `<= 2 MiB`，不虚构固定采样帧数承诺。 |
| **制品与安全** | 多阶段构建的 `demo-app` 运行镜像不含 Go 编译工具链，体积较单阶段基线缩减 `>= 90%` 且 `<= 30 MiB`；发布与回滚启动容器前必须校验真实镜像 SHA-256 摘要。 |
| **可复现演练** | `demo-app` 内置探针失败、慢响应、5xx、真实 OOM 四种故障模式，覆盖下方 `S1～S13` 全部场景及并发/崩溃边界；自动化演练脚本覆盖探针拦截、P99 告警、5xx 告警、真 OOM、冷却/熔断/解锁、控制面崩溃重启六大类流程。真实 Compose 栈中的 Grafana 必须展示被测服务真实指标并留存验证证据，仅提供静态面板配置不算通过。 |
| **交付与复现** | 提供构建、测试、运行与清理统一入口、GitHub Actions CI、部署及故障演练文档；README 提供经全新 clone 验证的一键复现命令，并归档镜像体积、零 502 压测、真 OOM 留证等实测数据与同源报告样例，CI 检查全绿。远端公开推送须在交付时经用户明确授权。 |

## 验收场景矩阵（S1～S13）

| ID | 场景名称 | 触发条件（Given / When） | 验收断言与红线（Then） | 关联 ADR |
| :---: | :--- | :--- | :--- | :---: |
| **`S1`** | 零 502 蓝绿切流 | `blue(v1)` 在线；在满足上述压测门槛的持续流量下连续切换 `green(v2) -> blue(v3)` | 全周期非 200、断连、超时均为 `0`；响应仅含新旧版本；顺利走完 `T1->T9` 达 `SUCCEEDED` 并推进 `stable_*` | `003/007` |
| **`S2`** | 探针预检拦截 | 连续 3 次发布 `FAULT_MODE=probe_fail`（含预检中途单次失败场景） | 预检中途单次失败则连续成功计数归 `0`；超时后经 `T6->FAILED`，仅清理本次 `deploy_id` 的新槽容器与 `file_sd` 目标；旧槽容器、采集目标与线上流量零受损；`consecutive_failures == 0`、`circuit_state == CLOSED` | `005/007/009` |
| **`S3`** | 慢响应自动回滚 | 满足不等式 B 参数下发布 `FAULT_MODE=slow` 并施压触发 P99 告警 | 按 `deploy_id` 精确匹配告警回调并落盘报告；经 `T10` 单短事务原子移交服务锁至 `auto_rollback` 单，走完 7 态回切至 `v1`，`consecutive_failures == 1` | `005/007/008/010` |
| **`S4`** | 5xx 自动回滚 | 发布 `FAULT_MODE=error_5xx` 并施压触发 5xx 比率告警 | 回滚与锁移交断言同 `S3`；若演练期间观测到的请求增量 `== 0`，演练脚本必须判 `FAIL` | `005/007/008/010` |
| **`S5a`** | 真 OOM 留证回滚 | 真实宿主机 `/proc` 可读，32 MiB 禁 Swap 容器运行 `FAULT_MODE=oom` | 报告满足 `frames >= 1`、`OOMKilled == true`、`ExitCode == 137`，分开记录 `memory.events` 与 `memory.events.local`，标注 netns 视图，附退出前 `<= 200` 行日志，`trigger_source == 'docker_oom'`；**必须先冻结落盘报告再删除异常容器**，并在观察窗内完成自动回滚 | `002/006/013` |
| **`S5b`** | 非 OOM 崩溃留证 | 观察窗内容器遭外部 `SIGKILL`（退出码 `137` 但 `OOMKilled=false`）或 panic（退出码 `2`） | `trigger_source == 'docker_die'`（**严禁误标为 `docker_oom`**）；同样先冻结留证再删容器，并在观察窗内触发自动回滚 | `006/013` |
| **`S6`** | 排空超时保留旧容器 | `blue` 存在耗时 `20s > drain_timeout` 的在途请求时发布 `v2(green)` | 到达 `drain_timeout` 时通过非 `/proc` 主信号（旧容器 `/metrics` 在途请求数 `> 0` 或旧 Nginx worker 仍存活）判定排空超时；**严禁强杀（`SIGKILL`）旧容器**，使存量慢请求自然完成并返回 `200`；同步更新 `active_slot=green`，保持 `stable_*` 不变，发布单经 `T8->FAILED(drain_timeout_in_flight)`，`consecutive_failures + 1`，`status` 显式警示新槽未经观察窗保护与残留旧容器风险 | `007/011` |
| **`S7a`** | 零流量 `NaN` 处理 | `OBSERVING` 期间零流量导致 `histogram_quantile` 返回 `NaN` | 不触发误告警；严禁将 `NaN` 序列化为 `0ms` 假健康值，必须显式标注 `traffic_observed=false` | `005/013` |
| **`S7b`** | 滞后与恢复事件过滤 | 发布单 `D2` 处于 `OBSERVING` 时收到 `resolved` 通知、旧 `deploy_id` 告警或 `startsAt < switched_at` 的滞后告警 | 100% 过滤忽略，Webhook 快速返回 HTTP `200` 及处置摘要，状态机与失败计数零变动 | `005/006/013` |
| **`S7c`** | 多源并发故障去重 | `< 500ms` 内针对同一发布单 `D2` 并发收到重复告警及 Docker `oom`/`die` 事件 | 经 `dedup_key` 唯一约束与 `T10` CAS 原子守卫去重，确保 `COUNT(rollback_of='D2') == 1` 且 `consecutive_failures` 仅 `+1` | `006/009/010` |
| **`S8a/b`** | 不可读与瞬亡降级 | 注入 `/proc` `ENOENT`/`EACCES` 权限错误，或容器启动 `< 200ms` 瞬亡导致 `frames == 0` | 控制面不 panic、不阻塞回滚主流程；报告中对应采集项显式标记 `status: "unavailable"` 与具体原因，**严禁填 `0` 伪造** | `002/013` |
| **`S9a`** | 冷却期抑制边界 | `now - last_rollback_at < cooldown` 冷却期内观察窗再次发生异常 | 照常落盘留证报告、**不创建 `auto_rollback` 单**、`consecutive_failures + 1`；若本次累加后达到熔断阈值则立即置为 `OPEN` | `009` |
| **`S9b/e`** | 熔断 `OPEN` 与人工解锁 | 连续 3 次 `T8`/`T10` 失败触发熔断后，测试常规发布、人工回滚、静置等待与 `unlock` | 进入 `OPEN` 后，常规发布与 Git Webhook 在入库前同步返回 HTTP `423`（零垃圾单）；允许执行 `manual_rollback` 紧急止血，但完成后仍保持 `OPEN`；静置超时绝不自动恢复；仅执行 `deploypulse unlock` 后恢复 `CLOSED` 并清零失败计数 | `009` |
| **`S9c`** | 无稳定基线直达 `OPEN` | 首次发布尚无稳定版，或本地稳定镜像已丢失时在观察窗发生异常 | 落盘留证、原单置 `FAILED`、不发起重试，直接将服务熔断态置为 `OPEN` | `008/009` |
| **`S9d`** | 人工回滚至上一稳定版 | `v1(H1)` → `v2(H2)` 先后 `SUCCEEDED` 后执行 `deploypulse rollback` | `v2` 历史记录保持 `SUCCEEDED` 不变；自动检索上一合格稳定版 `v1(H1)` 并二次校验 SHA-256，新建 `manual_rollback` 单走完 7 态回切至 `v1`；若无更早合格版本则明确报错（禁止原地回滚给当前版本自身） | `008/013` |
| **`S9f`** | 自动回滚失败禁递归 | `auto_rollback` 回滚单 `D3` 在 5 个非终态阶段的任意一处发生失败 | 严禁递归触发二次自动回滚（`COUNT(rollback_of='D3') == 0`），直接置为 `OPEN` 并释放服务锁 | `008/010` |
| **`S10a`** | 前三态崩溃重启 | 在 `PENDING`、`BUILDING` 或 `PRECHECKING` 阶段强杀（`kill -9`）并重启控制面 | 清理当前单残留的新槽容器与采集目标，原单置 `FAILED(interrupted_by_restart)`，旧槽线上流量零中断；若被中断单为 `auto_rollback` 则直接置 `OPEN`；安全释放服务锁 | `010/012` |
| **`S10b`** | 切流落盘后 reload 前崩溃 | 磁盘 Nginx 配置已指向新槽，但线上实测流量仍在旧槽时重启控制面 | 用旧配置备份还原磁盘文件、清理未接流的新槽容器，保持 `active_slot=旧槽`，经 `T8->FAILED(interrupted_before_reload)` 终结并释放服务锁 | `012` |
| **`S10c`** | reload 生效后写库前崩溃 | 线上实测流量已切入新槽，但数据库仍停留在 `SWITCHING` 时重启控制面 | **严禁删除正在承载流量的新容器**；按 `S6` 规则无强杀排空旧槽，同步 `active_slot` 并经 `T7` 推进至 `OBSERVING`；**重绑 `holder_instance_id` 并持续持锁完成剩余观察窗** | `011/012` |
| **`S10d`** | `OBSERVING` 期崩溃重启 | 数据库状态为 `OBSERVING` 时重启控制面 | 若新容器已异常退出 → 补采证据并走 `T10` 回滚；若新容器健康且观察窗未到期 → **重绑服务锁并持续持锁原地继续观察**（不写自环状态）；若新容器健康且已到期 → 走 `T9` 收敛为 `SUCCEEDED` 并释锁 | `012` |
| **`S10e/df`** | 禁盲抢活跃锁与双槽皆坏 | 运行期持锁超过 `expires_at` 或发生 PID 复用；重启收敛时新旧双槽容器均不可用 | 活跃实例持锁期间严禁按 TTL/PID 强抢（并发请求 100% 返回 `409`）；重启发现双槽皆坏时经 `T8->FAILED(interrupted_both_slots_unhealthy)` 直接置 `OPEN` 并释锁 | `006/012` |
| **`S11a/b`** | 并发撞锁、参数注入与镜像篡改 | 同服务 `N >= 10` 并发请求（含 `T10` 锁移交临界点）；传入路径穿越/非法鉴权；用 `docker tag` 篡改稳定镜像摘要 | 并发撞锁仅 1 单落盘执行，其余 `N-1` 单入库前返回 `409`；`T10` 锁移交零外部插队；非法参数与鉴权失败在入库前返回 `400/401/403/404`（数据库零新增记录）；镜像 SHA-256 篡改在 `BUILDING` 阶段被 `ImageInspect` 拦截，走 `T4->FAILED(image_sha256_mismatch)` | `006/008/010/014` |
| **`S12`** | 损坏 Nginx 配置拦截 | 切流时注入语法错误的候选 Nginx 配置 | `nginx -t -c` 返回非 `0` 退出码并中止切流，严禁执行 `os.Rename` 覆盖或 `reload`，线上配置与流量零变动 | `007` |
| **`S13`** | 观察窗外异常不自动回滚 | 发布单 `D1` 已达 `SUCCEEDED` 终态后，向其运行容器注入告警或 `oom`/`die` 事件 | `D1` 保持 `SUCCEEDED` 不变；完整生成留证报告并记录指标；不触发自动回滚（`COUNT(rollback_of='D1') == 0`）；运维可手动执行 `deploypulse rollback` 回切 | `013` |

## 阶段一出口与阶段二输入

- **阶段一出口（已达成）**：产品需求范围、Non-Goals、质量门槛、异常边界与 `S1～S13` 验收场景均已明确且可追溯；下方宿主环境实测证据已确认底层可行性与已知风险边界。已生效的 ADR 在阶段二直接继承，不将“文档整理完毕”视同产品功能已实现。
- **阶段二输入**：阶段二需将上述需求转化为模块职责边界、状态机与事务一致性设计、接口与配置正式契约，并明确测试验证方案；具体契约落盘进度统一在[阶段二文档](stage2-architecture-and-contracts.md)的交付表中维护。

<a id="环境基线"></a>
## 环境基线与实测边界

**结论：宿主环境前置验收已通过。** 本地工具链、宿主机普通用户 `/proc` 与 cgroup v2 采样权限、受限容器真实内核 OOM 均已实测验证。注：这些一次性环境探针仅用于验证宿主机能力，不代表生产 Go SDK、发布引擎或自动回滚代码已完成。

### 2026-11-19 初测记录（历史快照）

- **通过项**：Go `1.27.4-X:nodwarf5` · Git `2.56.1` · Make `4.4.1` · Docker Engine `29.9.3`（API `1.56` / 最低 `1.40`、`systemd` cgroup 驱动、`Module: github.com/moby/moby/v2`、`containerd v2.4.2`、`runc 1.5.3`）· Compose `5.7.1` · 内核 `7.3.4-1-cachyos` · `cgroup2fs`（v2）。使用 `busybox:1.37.0`（`sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec`）在 `--memory 32m --memory-swap 32m` 限制下实测触发真实内核 OOM（`OOMKilled=true / ExitCode=137`）并完成容器清理。
- **初测未过项与原因**：当时宿主机缺失 `strace` 与 `tcpdump`（已于次日补齐）；初测探针运行在受限沙盒 PID 命名空间内，读取宿主机容器 PID `147425`/`147892` 的 `/proc/<pid>/*` 均报 `ENOENT`（导致 `memory_samples: []`）；远端 `github.com/moshe-233/DeployPulse` 只读探测返回 `404`（仅表明当时远端尚未创建或当前环境无访问凭据）。
- **原始证据归档**：[environment.json](../verification/2026-11-19/environment.json) · [container-probe-initial.json](../verification/2026-11-19/container-probe-initial.json) · [container-probe.json](../verification/2026-11-19/container-probe.json) · [container_probe.py](../verification/2026-11-19/container_probe.py)

### 2026-11-20 宿主机补测与正式验收

- **宿主命名空间与工具链闭环**：在真实宿主机命名空间（UID/GID `1000`、`CapEff=0`、`pid:[4026531836]`，区别于沙盒 `pid:[4026533113]`）下复核通过；已安装并验证 `strace 7.3` 与 `tcpdump 4.99.7`，所有必需工具退出码均为 `0`（`p0_gate_pass=true`）。
- **普通用户采样权限与真 OOM 实测**：在不赋予任何额外 Linux Capabilities 的前提下，分别对 root 容器与同 UID 容器各采集 490 帧 `memory_samples`，完整捕获 Docker `oom`/`die` 事件、`OOMKilled=true`/`ExitCode=137` 以及 cgroup v2 `memory.events` 与 `memory.events.local` 的 `oom_kill: 0 -> 1` 跃迁；无权限读取项如实标记 `unavailable(EACCES)` 而非填零：

  | 容器进程身份 | `/proc/<pid>/status` | `/proc/<pid>/fd` | `/proc/<pid>/net/tcp` | `/proc/<pid>/cgroup` | cgroup v2 内存与 OOM 事件 |
  | :--- | :--- | :--- | :--- | :--- | :--- |
  | root（`0:0`） | 可读 | `unavailable(EACCES)` | 可读 | 可读 | 可读 |
  | 同 UID（`1000:1000`） | 可读 | 可读 | 可读 | 可读 | 可读 |

- **原始证据归档**：[host-root-container.json](../verification/2026-11-20/host-root-container.json) · [host-uid-aligned-container.json](../verification/2026-11-20/host-uid-aligned-container.json) · [host_probe.py](../verification/2026-11-20/host_probe.py) · [environment-final.json](../verification/2026-11-20/environment-final.json) · [environment_verify.py](../verification/2026-11-20/environment_verify.py)

### 已知验证边界

- `docker compose version` 可用仅说明 CLI 已安装，不代表四组件容器栈已拉起联调；Go Docker SDK 实际调用、SQLite WAL 高并发、生产级环形采样器、Nginx 无损切流、镜像瘦身与 CI 流水线均需在后续对应阶段实现并实测。
- 两组各 490 帧数据是特定探针周期下的实测结果，不能外推为固定帧数承诺或容器 PID 1 瞬亡时的末帧捕获保证；默认不附加额外 Capabilities，也不宣称宿主机普通用户可读取 root 容器的 `/proc/<pid>/fd`。
- 协作门禁钩子的 18 项 Git 回归测试记录见 [stage1-review-fixes.json](../verification/2026-11-20/stage1-review-fixes.json)，该记录仅验证 Git 提交通道防护有效，不代表产品功能测试已通过。
