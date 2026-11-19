# DeployPulse 首轮技术调研

日期：2026-11-19（Asia/Shanghai）。范围：核对既有契约、验证基础环境、为本地建仓提供依据。

本文件是调研结论和后续设计输入，不代表 DP-1.2～DP-1.5 已固化，更不代表平台功能已实现。原指导文档及其上位能力补全契约继续约束实现。

## 1. 可行性与部署边界

既定技术栈适合单机发布：Go 控制编排，Docker Engine 管理容器，Nginx 承担流量入口，SQLite 记录状态，Prometheus / Alertmanager / Grafana 完成监控链路。不需要扩入 Kubernetes、数据库服务或复杂前端。

建议后续以“宿主机运行 `deploypulsed`，Compose 运行四个基础设施组件”作为首个验证路径，原因是控制面需要读取宿主 `/proc` 与 cgroup。全部容器化也是可选部署形式，但必须先证明 PID、网络命名空间、文件挂载和权限可满足真实采样；当前不把这种部署形式写成已支持能力。

本机验证：Docker Daemon 可访问，cgroup v2，内存限制可触发真实容器 OOM。当前工具执行环境无法直接读取 Inspect 返回 PID 的 `/proc`，因此“能连 Docker”不等于“能做宿主采样”。详见 [P0 实测](../verification/2026-11-19-p0.md)。

## 2. 官方 Docker SDK 存在版本路径差异

原契约指定 `github.com/docker/docker/client` 和 `client.WithAPIVersionNegotiation()`。当前 [Docker 官方 SDK 文档](https://docs.docker.com/reference/api/engine/sdk/) 推荐 `github.com/moby/moby/client`；[新客户端参考](https://pkg.go.dev/github.com/moby/moby/client#WithAPIVersionNegotiation) 说明新版默认协商，原选项已成为 deprecated no-op。

[旧路径 v28.5.2 的文档](https://pkg.go.dev/github.com/docker/docker@v28.5.2%2Bincompatible/client) 仍展示原契约中的客户端接口，但这不代表该版本是当前推荐版本，也不证明它已通过本机 Engine 29.9.3 的兼容性测试。

本轮处理：保留原契约，不创建 `go.mod`，不偷偷换包。DP-P1/P2 需明确选择与冻结兼容版本，真实验证 Ping / Build / Inspect / Stop / Logs / Stats / Events；如采用新官方模块，应显式更新契约并保留自动协商语义。不能简单执行不受控的 `go get ...@latest`。

## 3. Nginx 切流不能只执行表面上的四个命令

[Nginx 命令行文档](https://nginx.org/en/docs/switches.html) 明确 `-c` 选择配置、`-t` 校验该配置及其引用文件。因此原流程中的 `upstream.conf.tmp → nginx -t` 必须补充“让校验配置确实引用候选 upstream”。如果正式配置仍引用旧文件，普通 `nginx -t` 只验证了旧配置。

后续实现建议：

1. 在同一文件系统渲染候选 upstream 和引用它的完整校验配置。
2. 在真实 Nginx 容器内通过 Docker SDK Exec 运行 `nginx -t -c <candidate-full-config>`，检查退出码。
3. 成功后原子替换正式 upstream，必要时同步文件与目录；保留可恢复的旧配置。
4. 平滑 reload，再验证新 worker / 实际业务响应已采用目标版本。信号发送成功不等于切换完成。
5. 确认旧流量排空，再 SIGTERM 停止旧容器；异常时恢复健康配置并记录失败。

配置应挂载目录，避免单文件 bind mount 仍引用旧 inode 的风险；此风险需在 DP-P3 用真实挂载与 rename 专门复现。upstream 只引用本次健康目标的可达地址，不能残留已删除槽位。

[Nginx 控制文档](https://nginx.org/en/docs/control.html) 描述旧 worker 继续处理旧客户端。因此磁盘配置、reload 命令返回值和当前处理流量的 worker 是三个不同事实。重启恢复必须对照实际流量验证，不能只读磁盘文件就断言已生效。

## 4. “排空超时”不能转化为对零 502 的虚假承诺

[Docker stop 文档](https://docs.docker.com/reference/cli/docker/container/stop/) 说明停止宽限期结束会 SIGKILL。只等待固定秒数再 Stop，并不能证明长请求已结束。

DP-P1 应明确 drain timeout、业务请求最长时间、Nginx worker 退出条件、应用 Shutdown timeout 与 Docker stop timeout 的关系。超时仍有在途请求时，应保留旧容器并记录待清理 / 失败事实；不能强杀后仍报零错误成功。保持七态状态机，具体诊断进入错误原因和证据，而不是擅自增加顶层状态。

首版验收应覆盖 HTTP 持续并发、慢请求和 keep-alive，计入全部非 200、连接断开和超时。是否支持无限长流、WebSocket 等需另行明确，不能从有限压测外推。

## 5. OOM 采样、事件与证据生命周期

[内核 cgroup v2 文档](https://docs.kernel.org/admin-guide/cgroup-v2.html) 定义 `memory.current`、`memory.max`、`memory.events`；`memory.events` 包含层级计数，`memory.events.local` 只包含当前 cgroup。路径应由容器宿主 PID 的 cgroup 归属解析，不能拼固定 `docker/<id>`。

本机 Daemon 报告 systemd cgroup 驱动。容器内看到的 cgroup 根与宿主视图不同；在宿主 PID 不可见时，采样必须明确报不可用，不能把零值写成测量结果。

后续设计注意：

- 在观察窗开始前完成 Events 订阅与采样准备，最好从新容器启动起采样，覆盖启动 / 切流阶段瞬时 OOM。
- 不能保证每次内核 OOM 都有固定帧数或毫秒级延迟；记录采样频率、最后采样时间、缺失原因及事件到达时间。
- `/proc/<pid>/net/tcp` 是该网络命名空间的 socket 视图，不应声称天然是某个进程独占连接列表。
- 先冻结已有环形帧、Inspect / Logs 证据，再移除容器；v2 cgroup 退出后也可能消失，需保存退出前计数及可取得的事件增量。
- `OOMKilled=true` 是主要证据；退出码 137 单独不足以认定 OOM。`oom` / `die` / Alertmanager 可能同时报告，必须去重。
- v1 的内存文件和事件语义需另做适配及验收，本机 v2 测试不能证明 v1 可用。

## 6. SQLite 并发、锁与重启一致性

保留四表，不引入 Redis。按原契约设置 WAL、busy timeout 和有前置状态的 UPDATE。参考 [SQLite WAL](https://www.sqlite.org/wal.html)、[PRAGMA busy_timeout](https://sqlite.org/pragma.html#pragma_busy_timeout)。

实现时需注意 busy timeout 的连接作用域；Go 连接池新连接必须继承设置。状态更新检查 `RowsAffected == 1`；取得锁与更新发布记录需定义清楚事务边界。数据库事务不能跨整个构建 / 排空等待长期持有。

SQLite 官方另记录 WAL-reset 问题已在 3.51.3 及部分旧版回补中修复；选 Go 驱动时应核验实际嵌入 SQLite 版本，而不只看 Go 包版本。本轮未选择驱动或安装依赖。

锁到期不能单独成为抢占依据；活跃控制面、PID 重用、同服务串行执行和后台回滚入口需要统一协调。只有恢复逻辑确认旧操作不再执行后，才能安全释放锁。

七态不变，但 P1 仍需解决两个持久化细节：

- 四表当前没有 `switched_at` / `observation_deadline`；`updated_at` 可能被其他更新覆盖，不能含糊用作观察窗起点。
- 磁盘 Nginx 配置、容器 labels、数据库记录必须有可互相核验的 deployment ID / slot / image ID，覆盖 rename 后 reload 前和 reload 后提交前崩溃。

这些是待固化的问题，不能在未定义重启策略时勾选 DP-1.3 / DP-1.4。

## 7. 回滚目标与告警身份

`services.stable_*` 只应在观察成功时推进。观察中失败可回退到当前 stable；若刚成功的版本需要人工回滚，则要从历史选择上一条合格稳定制品，不能把“现在的 stable”误当“上一版”。回滚前必须按不可变 image ID 再校验，禁止用可漂移 tag 直接起容器。

回滚仍新建发布单，保留 `rollback_of`，原异常单 FAILED 并通过 `incident_reports.deploy_id` 关联报告，不必为满足关联另加第五张核心表。

[Alertmanager Webhook](https://prometheus.io/docs/alerting/latest/configuration/#webhook_config) 提供每条告警的 status、labels、startsAt 与 fingerprint。后续必须逐条验证，建议标签同时携带 service、deployment ID、version、slot；仅时间过滤不能可靠隔离 PromQL 窗口中的上一版样本。忽略 resolved、旧部署、无关容器事件；同一故障的多渠道通知只能启动一次回滚。

冷却期内保留证据；连续失败计数何时增加、成功何时清零、unlock 是否清零，以及无稳定制品如何 OPEN，均须在 P1 明确。不能只写“阈值为 3”就视作完整契约。

## 8. 可观测与验收时序

业务指标须直接抓取各个业务容器，避免经负载入口随机采样不同实例导致 Counter 混合。动态槽位与 Prometheus target 更新方式仍需固化，不能通过新增无关基础设施解决。

[Prometheus 查询函数](https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) 说明经典 Histogram 的分位数聚合保留 `le` 标签；建议 P99 按 deployment ID 隔离。无流量时需定义无数据处理，不能把 NaN 写成健康；慢响应与 5xx 演练必须提供真实请求流量。

观察窗必须容纳 scrape interval、告警 `for`、Alertmanager group wait 和接收处理时间。DP-P6 再逐项验证四故障与六场景，不在此时预写性能数字或 CI 成功徽章。

## 9. 后续顺序

1. 补齐并验证 `strace`、`tcpdump`，复核 Compose 主版本差异与宿主观测权限，完成 P0 出口。
2. 固化七态合法迁移、四表 DDL、API / CLI / Webhook、配置时间语义与上述恢复策略，完成 P1 出口。
3. 再初始化 Go 依赖，真实实现 P2，随后按 P3～P7 原顺序推进。

本轮没有运行 Nginx 切流实验、Go SDK 连通测试、SQLite 并发实验或完整监控栈。相关建议均需在对应阶段实测。
