# 阶段二契约候选：模块与副作用边界

本文件解释设计，交付状态仍以 `docs/spec/stage2-architecture-and-contracts.md:87` 为准。所有新增契约等待本轮人工验收；本分支不推进阶段、不修改受保护文档，也不包含阶段三适配器、HTTP 服务或编排器实现。

已有依据：阶段二模块划分 `docs/spec/stage2-architecture-and-contracts.md:9`、状态机与崩溃恢复 `:21`、数据与对外契约 `:53`；ADR-002 的 Non-Goals 和 ADR-015 的代码同源契约约束继续生效。

## 采用方式与取舍

采用共享 `internal/domain` 值类型 + 各包接口 + SQL/OpenAPI/JSON Schema。相对于让包互相引用具体实现，共享值类型扩大一个小包的影响面，但避免 config/store/docker 反向依赖编排；共享契约修改必须先串行审查。相对于仅写 Markdown 接口说明，可编译接口与可执行 DDL 能尽早暴露类型和约束冲突，成本是需要生成/校验工具。OpenAPI 为 wire 类型 SSOT，生成代码不手改；内部实体与 wire DTO 的转换属于阶段三，二者不同的命名与可空语义必须显式转换。

仅初始化无第三方依赖的最小 Go 模块。Docker SDK、SQLite 与 YAML 库版本另交精确候选，由人工批准后加入依赖。该候选不会声称已经满足 ADR-003 的锁定与真实 SDK 验证要求。

## 调用与资源归属

`api → deploy → store/docker/nginx/observability/rollback`；底层包仅依赖 domain/标准库。config 不依赖任何上述包。未来 CLI 只依赖 client/wire 和标准 HTTP 库，不能经间接依赖引入存储或 Docker。

HTTP 的取消在入库前有效；入库后执行上下文归守护进程根 Context。每个服务只有一个串行执行器，处理发布、事件、观察到期和 unlock，避免 T9 与 T10 并发抢跑；进程级文件锁与 SQLite 服务锁仍是独立防线。启动先获取进程锁、生成随机实例 ID、完成收敛，再接受写请求；收敛失败只开放诊断查询，保留资源并拒绝新发布。

所有返回 error 的流、文件、SQL Rows、事务和 goroutine 都须在阶段三定义关闭/回收路径。事件流断线必须上报、带重叠时间恢复订阅并做持久化去重；不能把静默 EOF 当成监控健康。

## 事务与故障留证

事务命令定义在 `internal/store/contracts.go`；调用方不能持有通用 SQL Tx 跨 Docker/Nginx/网络 I/O。Admit 原子检查 OPEN/锁与短窗 webhook 去重，并一起落 PENDING/锁；冲突回滚整个事务，不生成失败垃圾单。常规状态迁移与 T7/T8/T9/T10 的元数据/锁处置均走包内短事务，状态 CAS 必须恰好更新一行；不允许调用方分拆提交。

故障处理顺序固定：冻结缓冲 → Inspect → tail<=200 Logs → 当前 cgroup 证据 → 同源 JSON/MD 持久化 → 数据库事故记录与 T10 原子处置 → 清理故障容器。文件与 SQLite 无跨介质事务：先用确定 incident ID 写两个不可变文件，再提交引用；中途崩溃留下的无引用文件不视作成功，也不立即删除。JSON 是包含全部原始证据及采样元信息的规范载体，先原子落盘 JSON，再由该 JSON 渲染 Markdown；Recover 从完整 JSON 补齐 Markdown，不重采覆盖。JSON 尚未落盘时临时文件不构成报告，重启重新采集并标注丢失帧；只有完整 JSON 的散列成为后续幂等基线。重启核对文件散列并重放同一 dedup key，数据库事务回滚时保留文件和容器，重试仍幂等。磁盘不可写是实际故障，不能用 unavailable 冒充报告持久化成功；采样项不可读则正常写 unavailable 报告，继续安全处置。

每个 OBSERVING 发布只有一个可触发失败的事故 key（与来源无关），T10 的 CAS 与唯一 key 双重保护只计一次。已 SUCCEEDED 在线容器以及 S6 后仍接流的 FAILED 新槽事件走独立非观察期 key，只入事故记录/指标，永久不改终态、不建回滚单。详细 key 格式与跨源分类优先级以 `events.json` 为准。

## 切流、排空与收敛

持久备份/完整候选配置校验在 rename 前；reload 成功之后仍必须读取实际入口响应身份。`nginx.Controller` 把 Prepare、Validate、Activate、ObserveTraffic、Drain 分开，不允许以磁盘或命令退出码代替线上事实。全量配置通过 BeginChange 的进程级全局单写会话串行修改，覆盖备份、渲染、校验、激活、流量确认及恢复，防止不同服务的旧快照互相覆盖；恢复必须核对配置版本，不能用旧备份覆盖其他服务的更新。确认切流后关闭会话再等待旧连接排空，避免长期阻塞其他服务。实际流量不明确或新旧响应混杂时保留双槽和服务锁，诊断失败并等待人工，不猜测删除对象；这是三方核验之外的保守失败分支，不新增状态。

排空超时按 ADR-011：active_slot 更新为新槽，T8 FAILED、stable 不变、释锁、警示无观察窗保护；旧槽继续自然完成请求，不强杀。后续申请目标槽若仍被旧容器占用，入库前返回资源冲突（409），避免每槽多实例；unlock 不能移除该资源保护。正常排空后仅发 SIGTERM，再等待退出，永不调用会升级 SIGKILL 的 Docker 定时 stop。Docker stop timeout 仍保留为配置时序上界与验收约束。

`S10c` 遵守 ADR-012：重启确认时重新记 switched_at 并给完整观察窗；`S10d` 则继续已有 deadline，健康未到期只重绑锁，不发起状态自环。双槽皆坏按 T8 置 FAILED/OPEN。任何持锁运行任务不能凭 expires_at/PID 被抢占。

## 稳定版本与人工操作

人工回滚始终选择更早 SUCCEEDED 且摘要不同的制品，校验 Tag 当前摘要与记录摘要一致后按不可变摘要启动；不以同 Tag 自重启冒充回滚。新单 rollback_of 指向被回退发布单，stable_deploy_id 在人工回滚成功后指向本回滚单（ADR-009:36），stable_* 制品字段采用目标历史制品；失败计数不清零、OPEN 保持。自动回滚成功保持原 stable_* 与失败计数；常规成功才清零。所有回滚失败都禁止递归，自动回滚五条失败边全部 OPEN。

unlock 仅在无活动服务锁时原子清零计数并 CLOSED；不会删除锁、取消发布或回收残留容器。该选择与具体路由、时间边界等新增细节一起列入 decisions.json 供人工裁决。

Prometheus 对宿主指标的 `/metrics` 使用 Docker 私网监听器（与内部 Webhook 端口共用、按 RemoteAddr CIDR 限制），不绑定仅 CLI 可访问的回环管理地址；不得通过放开管理 API 解决容器抓取问题。

S6 的 T8 原子保存已确认流量时刻到 switched_at，observation_deadline 保持 NULL；这只是非观察期事故过滤锚点，不代表进入观察或允许自动回滚。采样/报告补充实际 memory.max（包括无限 max 与 unavailable），冻结缓冲之后才执行新 Inspect 及 Docker 分类。Evidence 显式携带原事件时间、阶段、流量/P99及Logs读取状态，渲染器不隐式重新采集。
