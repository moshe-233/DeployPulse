# SDLC 阶段一：需求、范围与验收标准

> **基线状态**：需求范围与验收标准已确定，宿主环境可行性已于 2026-11-20 验证；产品功能尚未实现或验收。本文回答做什么、哪些边界不可突破、什么结果算通过。技术设计和契约交付状态见[阶段二](stage2-architecture-and-contracts.md)，当前阶段见 [README](../../README.md)。

## 目标与主要使用流程

面向非 Kubernetes 单机与轻量容器托管场景，使操作者通过 CLI 或 Git Webhook 完成发布，预检后蓝绿切流，在观察窗内依据真实告警/容器事件留证与回滚，并能查询状态、历史和事故报告。人工负责范围、关键决策和最终验收，AI 在当次授权范围内辅助设计、实现与验证。

- 正常发布：提交受控构建来源 → 构建并记录制品指纹 → 新槽预检 → 无损切流及旧连接排空 → 观察 → 确认稳定版本。
- 异常处置：预检失败保留旧服务；观察窗异常先留证再判断自动回滚；回滚失败熔断，人工回滚或解锁恢复。观察窗外仅留证告警，由人工决定回滚。
- 审计查询：CLI 提供 `deploy`、`status`、`history`、`rollback`、`unlock`、`report`，支持表格与 JSON 输出；回滚创建独立发布单并保留关联，成功历史不可改写。

## 范围与 Non-Goals

- **v1 形态与 7 处对外 I/O**：Linux + cgroup v2 宿主机原生单实例 `deploypulsed` + Compose 四组件（Nginx/Prometheus/Alertmanager/Grafana）；边界含 CLI（6 子命令：`deploy`/`status`/`history`/`rollback`/`unlock`/`report`）、回环管理 REST API（可选静态 Token）、`POST /webhook/git`（HMAC-SHA256 + 静态白名单）、`POST /webhook/alertmanager`（内网）、Docker SDK（`moby/client` + Events）、Prometheus `/metrics` + `file_sd_configs`、同源 `.json`/`.md` 留证报告。
- **架构永久禁区（`NG-A1`～`NG-A6`）**：无 Web 管理后台（`A1`）、无多机编排/Consul/etcd（`A2`）、无 MySQL/PG/Redis/MQ（`A3`）、无账号/RBAC（`A4`）、无第 8 态与第 5 核心表（`A5`）、生产禁 CLI 包装/Mock/填零（`A6`）。
- **首版边界（`NG-V1`～`NG-V9`）**：不全容器化控制面（`V1`）、不承诺非 Linux/cgroup v1（`V2`）、不覆盖 WebSocket/gRPC 长流/SSE/L4/HTTP3（`V3`）、无权重灰度与同槽多副本（`V4`）、无远端镜像鉴权/签名/跨架构（`V5`）、无业务数据迁移回滚（`V6`）、无 `OPEN` 自动半开/审批/IM 插件（`V7`）、无 Nginx TLS/WAF（`V8`）、无多实例 HA（`V9`）。

## 质量与交付要求

以下为目标或验收门槛，均不代表产品已实测。状态迁移 `T1～T10`、存储约束与配置不等式 A/B 的完整设计见[阶段二](stage2-architecture-and-contracts.md)；`S1～S13` 是验收场景编号，不是开发阶段。

| 方面 | 验收要求 |
| :--- | :--- |
| 切流可用性 | HTTP/1.1 并发 `>=50`，含 `keep-alive` 与 `>=10%` 的 2s 慢请求；持续 `>=60s`、`>=2` 次切流、累计 `>=5,000` 请求；`http_502`、全部 `non_200`、`conn_error`、`timeout` 均为 `0`。不外推无限长流。 |
| 故障安全 | 新槽预检失败不扰动旧流量；排空超时保旧容器且不强杀；重启后状态和服务锁收敛；不得递归回滚或凭 TTL/PID 强抢有效锁。 |
| 证据真实性 | 真实 Docker SDK、真实内核 OOM；不可读/瞬亡标 `unavailable`，禁填零；无流量不能伪装为健康延迟；单容器环形采样内存 `<=2 MiB`，不承诺固定帧数。 |
| 制品交付 | 多阶段构建的 `demo-app` 不含 Go 工具链，体积比基线缩减 `>=90%` 且 `<=30 MiB`；发布及回滚前校验真实 SHA-256。 |
| 可复现验证 | Demo 提供探针失败、慢响应、5xx、OOM 四种故障；覆盖以下全部场景及并发/崩溃边界；六类自动演练覆盖探针、P99、5xx、真 OOM、冷却/熔断/解锁、控制面重启。真实 Compose 栈中 Grafana 须展示被测服务的真实指标并留存证据，仅有面板配置不算通过。 |
| 发布交付 | 提供构建/测试/运行/清理入口、自动化 CI、部署与故障演练说明；README 链接经全新 clone 验证的单命令复现入口及镜像体积、零 502、OOM 实测结果，保留压测输出与同源报告样例，CI 全绿。公开推送须在交付时按用户授权执行。 |

## 验收场景 S1～S13

| ID | 场景 | Given / When | Then（可机测断言与红线） | ADR |
| :---: | :--- | :--- | :--- | :---: |
| **`S1`** | 零 502 蓝绿切流 | `blue(v1)` 在线；压测满足上述负载门槛下连续切 `green(v2) -> blue(v3)` | 全周期非 200/断连/超时 `== 0`；响应仅含新旧版；走完 `T1->T9` `SUCCEEDED` 且 `stable_*` 推进 | `003/007` |
| **`S2`** | 探针预检拦截 | 连续 3 次发布 `FAULT_MODE=probe_fail`（含中途单次失败） | 中途失败计数归 `0`；超时走 `T6->FAILED`，仅清本次 `deploy_id` 的新槽容器及其 `file_sd` 目标；旧槽容器、采集目标均保留且旧流量 0 错；`consecutive_failures==0`、`CLOSED` | `005/007/009` |
| **`S3`** | 慢响应自动回滚 | 满足不等式 B 下发布 `FAULT_MODE=slow` 并施压触发 P99 告警 | 按 `deploy_id` 告警回调；落盘报告；`T10` 原子移交锁至 `auto_rollback` 走完 7 态回 `v1`、`failures==1` | `005/007/008/010` |
| **`S4`** | 5xx 自动回滚 | 发布 `FAULT_MODE=error_5xx` 并施压触发 5xx 告警 | 断言同 `S3`；请求增量 `== 0` 时演练脚本必判 `FAIL` | `005/007/008/010` |
| **`S5a`** | 真 OOM 留证回滚 | 真宿主 `/proc` 可读，32 MiB 禁 Swap 容器跑 `FAULT_MODE=oom` | `frames>=1`、`OOMKilled==true`、`ExitCode==137`、分记 `memory.events` 与 `.local`、标 netns 视图、退前 `<=200` 行日志、`docker_oom`；**先冻结落盘再删容器**；窗内自动回滚 | `002/006/013` |
| **`S5b`** | 非 OOM 崩溃留证 | 观察窗内外部 `SIGKILL`（`137` 且 `OOMKilled=false`）或 panic（`2`） | `trigger_source == 'docker_die'`（**禁误标 `docker_oom`**）；先冻结留证再删容器并窗内回滚 | `006/013` |
| **`S6`** | 排空超时保旧 | `blue` 含 `20s > drain_timeout` 在途请求时发 `v2(green)` | 满窗凭非 `/proc` 主信号（旧容器 `/metrics` 在途 `>0` / 旧 worker 存活）判超时；**禁 `SIGKILL` 旧容器**，请求自然返 `200`；同步 `active_slot=green`、`stable_*` 不变、`T8->FAILED(drain_timeout_in_flight)`、`failures+1`、`status` 警示无观测风险 | `007/011` |
| **`S7a`** | 无流量 `NaN` | `OBSERVING` 零流量致 `histogram_quantile` 返回 `NaN` | 不误告警；禁序列化为 `0ms`，显式标 `traffic_observed=false` | `005/013` |
| **`S7b`** | 滞后/恢复过滤 | `D2` 在 `OBSERVING` 时投递 `resolved`、旧 `deploy_id` 或 `startsAt < switched_at` | 100% 过滤忽略，Webhook 返 `200` 摘要，状态与计数 0 变动 | `005/006/013` |
| **`S7c`** | 多源并发去重 | `<500ms` 内并发投递重复告警 + Docker `oom`/`die` | 经 `dedup_key` 与 `T10` CAS 去重，`COUNT(rollback_of='D2') == 1` 且 `failures` 仅 `+1` | `006/009/010` |
| **`S8a/b`** | 不可读/瞬亡降级 | 注入 `/proc` `ENOENT`/`EACCES` 或 `<200ms` 瞬亡（`frames==0`） | 不 panic 不阻塞回滚；报告标 `status: "unavailable"` + 原因，**禁填 `0`** | `002/013` |
| **`S9a`** | 冷却期边界 | `now - last_rollback_at < cooldown` 时再触发异常 | 照常留证、**不建 `auto_rollback`**、`failures+1`；若达阈值立即置 `OPEN` | `009` |
| **`S9b/e`** | 熔断 `OPEN` 与 `unlock` | 连续 3 次 `T8`/`T10` 异常后测常规发版、人工回滚、静置与 `unlock` | `OPEN` 后常规发版/Webhook 入库前返 `423` 零垃圾单；`manual_rollback` 放行但维持 `OPEN`；静置不自解；仅 `unlock` 恢复 `CLOSED` 并清 `0` | `009` |
| **`S9c`** | 无稳定版直达 `OPEN` | 首版或稳定镜像缺失后观察窗异常 | 留证、`FAILED`、零重试、直置 `OPEN` | `008/009` |
| **`S9d`** | 人工回滚上一稳定版 | `v1(H1)` → `v2(H2)` 均 `SUCCEEDED` 后执行 `rollback` | `v2` 保持 `SUCCEEDED`；选上一合格 `v1(H1)` 验 SHA-256 走 7 态回切；无更早版报错（禁回滚给自己） | `008/013` |
| **`S9f`** | 自动回滚禁递归 | `auto_rollback` 单 `D3` 于 5 阶段任一处失败 | `COUNT(rollback_of='D3') == 0`、直置 `OPEN`、释锁 | `008/010` |
| **`S10a`** | 前三态 `kill -9` | `PENDING`/`BUILDING`/`PRECHECKING` 断点强杀重启 | 清残留、`FAILED(interrupted_by_restart)`、旧槽 0 中断；`auto_rollback` 直置 `OPEN`；释锁 | `010/012` |
| **`S10b`** | rename 后 reload 前崩溃 | 磁盘指新槽、实测流量在旧槽时重启 | 恢复旧配置备份、清未接流新槽、`active_slot=旧槽`、`T8->FAILED(interrupted_before_reload)`、释锁 | `012` |
| **`S10c`** | reload 后提交前崩溃 | 实测流量在新槽、DB 仍 `SWITCHING` 时重启 | **禁删在线新容器**；按 `S6` 无强杀排空旧槽；同步 `active_slot` 走 `T7->OBSERVING`；**重绑 `holder_instance_id` 持续持锁续观** | `011/012` |
| **`S10d`** | `OBSERVING` 崩溃 | DB 为 `OBSERVING` 时重启 | 容器亡 → 补证 `T10`；健康未到期 → **重绑持续持锁原地续观**；健康已到期 → `T9` 收敛释锁 | `012` |
| **`S10e/df`** | 禁盲抢锁 & 双槽皆坏 | 持锁超 `expires_at`/PID 复用；重启时双槽皆坏 | 活跃锁禁抢（并发 100% `409`）；双槽皆坏走 `T8->FAILED(interrupted_both_slots_unhealthy)` 直置 `OPEN` 并释锁 | `006/012` |
| **`S11a/b`** | 撞锁/注入/SHA 篡改 | 并发 `N>=10`（含 `T10` 临界）；注入/错鉴权；`docker tag` 篡改镜像 | 撞锁 `N-1` 返 `409` 仅落 1 单；`T10` 零插队；非法请求入库前返 `400/401/403/404` 落 0 单；SHA 篡改 `T4->FAILED(image_sha256_mismatch)` | `006/008/010/014` |
| **`S12`** | 损坏 Nginx 配置拦截 | 注入语法损坏候选配置 | `nginx -t -c` 非 `0` 拦截，禁 `Rename`/`reload`，线上 0 变动 | `007` |
| **`S13`** | 窗外异常不自动回滚 | `D1` 已 `SUCCEEDED` 后注入告警或 `oom`/`die` | `D1` 保持 `SUCCEEDED`；完整留证与打点；`COUNT(rollback_of='D1')==0`；人工 `rollback` 可用 | `013` |

## 阶段一出口与阶段二输入

本阶段出口是需求基线可供设计：范围、Non-Goals、质量目标、异常边界和场景均可追溯；下述环境证据界定可行性与未测风险。已确定的 ADR 随阶段二复用，不将“文档已整理”视为功能完成。

阶段二须将需求落实为模块边界、状态/数据一致性、接口与配置契约，并明确验证方法；具体交付状态只维护在阶段二文档，不在本文重复勾选。

<a id="环境基线"></a>
## 环境基线与实测边界

**结论：宿主环境前置验收已通过。** 工具链、普通用户采样权限与受限容器真 OOM 已验证；这些一次性探针不是生产 SDK、发布引擎或自动回滚实现。

### 2026-11-19 初测记录（历史快照）

- **通过项**：Go `1.27.4-X:nodwarf5` · Git `2.56.1` · Make `4.4.1` · Docker Engine `29.9.3`（API `1.56`/最低 `1.40`、`systemd`、`Module: github.com/moby/moby/v2`、`containerd v2.4.2`、`runc 1.5.3`）· Compose `5.7.1` · 内核 `7.3.4-1-cachyos` · `cgroup2fs`（v2）；`busybox:1.37.0`（`sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec`）在 `--memory 32m --memory-swap 32m` 约束下实测触发 `OOMKilled=true / ExitCode=137` 并完成清理。
- **初测失败与边界**：`strace`/`tcpdump` 缺失（次日已补齐）；沙盒探针对宿主 PID `147425`/`147892` 读 `/proc/<pid>/*` 报 `ENOENT`（`memory_samples: []`）；远端 `github.com/moshe-233/DeployPulse` 只读查询返 `404`（仅代表当前连接未找到/无权访问，不作绝对断言）。
- **2026-11-19 原始证据**：[environment.json](../verification/2026-11-19/environment.json) · [container-probe-initial.json](../verification/2026-11-19/container-probe-initial.json) · [container-probe.json](../verification/2026-11-19/container-probe.json) · [container_probe.py](../verification/2026-11-19/container_probe.py)

### 2026-11-20 宿主补测与环境基线验收
- **上下文与工具闭环**：真实宿主机（UID/GID `1000`、`CapEff=0`、`pid:[4026531836]`，区别于沙盒 `pid:[4026533113]`）复核通过；本机已补齐 `strace 7.3` 与 `tcpdump 4.99.7`，全部工具退出码 `0`（`p0_gate_pass=true`）。
- **宿主普通用户采样权限与 OOM 实测**（零新增 Capabilities；两组各采 490 帧 `memory_samples`，记录 `oom`/`die` Events、`OOMKilled=true`/`ExitCode=137` 及 `memory.events`/`.local` `oom_kill: 0 -> 1`，不可读项标 `unavailable` 不填零；不外推固定频率或 PID 1 瞬亡末帧，额外 capabilities/`nsenter` 未验收）：

  | 容器进程身份 | `status` | `fd` | `net/tcp` | `cgroup` | cgroup v2 内存与事件 |
  | :--- | :--- | :--- | :--- | :--- | :--- |
  | root（`0:0`） | 可读 | `unavailable(EACCES)` | 可读 | 可读 | 可读 |
  | 同 UID（`1000:1000`） | 可读 | 可读 | 可读 | 可读 | 可读 |

- **2026-11-20 原始证据**：[host-root-container.json](../verification/2026-11-20/host-root-container.json) · [host-uid-aligned-container.json](../verification/2026-11-20/host-uid-aligned-container.json) · [host_probe.py](../verification/2026-11-20/host_probe.py) · [environment-final.json](../verification/2026-11-20/environment-final.json) · [environment_verify.py](../verification/2026-11-20/environment_verify.py)

### 验证边界

- Compose 版本可用不等于四组件栈已联通；Go Docker SDK 兼容、SQLite WAL 并发、生产采样器、无损切流、镜像瘦身与 CI 均待对应实现和集成验收。
- 两组各 490 帧是本次探针结果，不外推固定采样频率或 PID 1 瞬亡时的末帧保证；不默认新增 Capabilities，不宣称任意 root 容器 FD 可读。
- 协作门禁的 18 项 Git 回归与修订记录见 [stage1-review-fixes.json](../verification/2026-11-20/stage1-review-fixes.json)，它仅证明当时的钩子检查结果，不代表产品测试已通过。
