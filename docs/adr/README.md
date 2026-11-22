# DeployPulse 架构决策记录（ADR 索引）

> **阅读指引**：请先从 [README](../../README.md) 了解项目当前所处的 SDLC 阶段；产品需求与验收场景见[阶段一文档](../spec/stage1-scope-and-acceptance.md)，架构设计与契约交付状态见[阶段二文档](../spec/stage2-architecture-and-contracts.md)。本目录用于按专题查阅关键技术决策的背景、权衡与验收边界，不作为项目进度台账。

## 维护与演进规则

- **Append-Only 原则**：已采纳（`Accepted`）的 ADR 正文保持只读；若后续需要变更决策，必须新增一篇 `Superseding` ADR，经人工审批通过后，仅在旧 ADR 顶部补充替代指向并更新本索引。
- **职责单一**：按 [ADR-018](0018-sdlc-only-document-structure.md) 划分文档边界——交付进度仅在当前阶段文档维护，产品架构与验收红线遵循已生效的 ADR。
- **实证优先**：研发协作以仓内 SDLC 文档与 `docs/verification/` 下的原始实测证据为准，外部官方文档仅作设计溯源。
- **待审提案边界**：[ADR-016](0016-review-gates-and-nondestructive-recovery.md) 仍处于 `Proposed` 状态，且本轮 `R03` 已明确不采纳其 `acceptance_pending` 标签方案。默认门禁保持全绿，未实现业务继续标记 `not_executed`。

## 决策索引表

各 ADR 的记录日期以正文为准。各文末标注的“未实测边界”对应记录当日基线，最新交付进展请查阅当前阶段文档。

| 编号 | 文档链接 | 议题 | 状态 | 影响范围 | 核心决策摘要 |
| :---: | :--- | :--- | :---: | :--- | :--- |
| **ADR-001** | [0001-baseline-and-evidence.md](0001-baseline-and-evidence.md) | `Q01` | `Accepted` | 仓库基线 / `docs/verification/` | 原始实测证据只增不删，如实记录测试上下文与未测边界，维护可追溯基线 |
| **ADR-002** | [0002-v1-deployment-topology-and-environment-gate.md](0002-v1-deployment-topology-and-environment-gate.md) | `Q02` | `Accepted` | 部署拓扑 / Non-Goals / 环境门禁 | 冻结“宿主机原生单实例 `deploypulsed` + Compose 四组件”拓扑、`NG-A1~A6` 与 `NG-V1~V9` 边界及宿主环境准入门禁 |
| **ADR-003** | [0003-docker-engine-go-sdk-module-path.md](0003-docker-engine-go-sdk-module-path.md) | `Q03` | `Accepted` | `go.mod` / `internal/docker` | 采用官方当前推荐的 `github.com/moby/moby/client`（默认开启 API 版本协商），锁定兼容本机 Engine `29.9.3` 的精确版本，严禁 `@latest` |
| **ADR-004** | [0004-sqlite-driver-version-and-wal-baseline.md](0004-sqlite-driver-version-and-wal-baseline.md) | `Q04` | `Accepted` | `go.mod` / `internal/store` / CI | 强制校验底层 `sqlite_version() >= 3.51.3`（防 WAL-reset 缺陷）；连接池全连接启用 WAL 与 `busy_timeout >= 5000ms`；短事务严禁跨外部 I/O |
| **ADR-005** | [0005-prometheus-file-sd-service-discovery.md](0005-prometheus-file-sd-service-discovery.md) | `Q05` | `Accepted` | `deploy/prometheus.yml` / `internal/observability` | 使用 `file_sd_configs` 在共享挂载目录原子更新 targets JSON 直采业务容器（禁经 Nginx 混采、禁挂载 `docker.sock`），强制附加 `service/deploy_id/version/slot` 标签 |
| **ADR-006** | [0006-four-table-minimal-columns-and-409-lock-rejection.md](0006-four-table-minimal-columns-and-409-lock-rejection.md) | `Q06` | `Accepted` | `internal/store` / `internal/api` / `T2` | 严守 4 张核心表红线，补齐 6 个最小必需列并扩展 `docker_die` 枚举；并发锁冲突与非法请求在入库前同步返回 HTTP `409`/`400`/`423`（零垃圾单），`T2` 仅用于入库后重启中断或异步前置失败 |
| **ADR-007** | [0007-timing-inequalities-probe-and-zero-502-thresholds.md](0007-timing-inequalities-probe-and-zero-502-thresholds.md) | `Q07` | `Accepted` | `internal/config` / `deploy/` / `scripts/` | 冻结排空链不等式 A、观察告警链不等式 B（`safety_margin = 25s`）、探针/冷却/熔断默认基线及零 502 压测门槛，启动时对不等式做 fail-fast 校验 |
| **ADR-008** | [0008-rollback-7-state-flow-and-no-recursive-rollback.md](0008-rollback-7-state-flow-and-no-recursive-rollback.md) | `Q08` | `Accepted` | `internal/deploy` / `internal/rollback` | 冻结 7×7 状态迁移矩阵（10 条合法边 `T1~T10` + 39 条非法迁移双层拦截）；回滚单完整复用 7 态并二次校验镜像 SHA-256；`auto_rollback` 在任一阶段失败均严禁递归并直达 `OPEN` |
| **ADR-009** | [0009-circuit-breaker-failure-counting-and-open-boundary.md](0009-circuit-breaker-failure-counting-and-open-boundary.md) | `Q09` | `Accepted` | `internal/rollback` / `internal/deploy` | 明确 `consecutive_failures` 全路径计数与清零规则（`T8`/`T10` 含冷却期均 `+1`，`T9` 仅常规发版清零、`auto_rollback` 严禁清零）；`OPEN` 态拒绝常规发版与自动回滚（`423`），允许人工 `manual_rollback` 止血但维持 `OPEN` 直至 `unlock` |
| **ADR-010** | [0010-atomic-service-lock-handover-on-auto-rollback.md](0010-atomic-service-lock-handover-on-auto-rollback.md) | `Q10` | `Accepted` | `internal/deploy` / `internal/store` | `T10` 触发自动回滚时，在单个 SQLite 短事务内原子完成原单 CAS `FAILED`、新建 `PENDING` 态 `auto_rollback` 单及 `service_locks.deploy_id` 改绑，彻底消除锁移交空窗期的外部插队竞态 |
| **ADR-011** | [0011-drain-timeout-keep-old-container-and-active-slot.md](0011-drain-timeout-keep-old-container-and-active-slot.md) | `Q11` | `Accepted` | `internal/nginx` / `internal/deploy` / `demo-app` | `S6` 排空超时判定独立于宿主机 `/proc`；超时后不回切 Nginx、同步更新 `active_slot` 为新槽、保留旧容器自然排空（严禁 `SIGKILL`），原单经 `T8` 置 `FAILED` 并显式告警新槽未经观察窗保护 |
| **ADR-012** | [0012-switching-crash-recovery-traffic-first-reconciliation.md](0012-switching-crash-recovery-traffic-first-reconciliation.md) | `Q12` | `Accepted` | `internal/deploy` / `internal/nginx` | `ReconcileOnStartup` 以“线上实测流量归属”为第一判据：`S10b` 保守回退至旧槽，`S10c` 严禁删在线新容器，补排空后经 `T7` 转入 `OBSERVING` 并重绑 `holder_instance_id` 持续持锁；运行期禁止仅凭 TTL/PID 抢锁 |
| **ADR-013** | [0013-post-observing-incident-scope-and-immutable-succeeded.md](0013-post-observing-incident-scope-and-immutable-succeeded.md) | `Q13` | `Accepted` | `internal/rollback` / `internal/observability` | v1 自动回滚严格限于 `OBSERVING` 观察窗内；`SUCCEEDED` 终态不可篡改，窗外告警/OOM/`docker_die` 仅留证打点，由人工决定是否 `rollback`；采样不可读或瞬亡时如实标记 `unavailable` 禁填零 |
| **ADR-014** | [0014-control-plane-minimal-access-and-build-allowlist.md](0014-control-plane-minimal-access-and-build-allowlist.md) | `Q14` | `Accepted` | `internal/api` / `internal/config` / `cmd/deploypulse` | 管理 API 默认仅绑 `127.0.0.1` + 可选静态 Bearer Token（无账号/RBAC）；Git Webhook 配置 Secret 时强制校验 HMAC-SHA256；构建目录、Dockerfile 与分支全部由 `config.yaml` 静态白名单管控 |
| **ADR-015** | [0015-methodology-sdlc-and-doc-tiering-alignment.md](0015-methodology-sdlc-and-doc-tiering-alignment.md) | 治理演进 | `Accepted` | 研发规约 / 协作门禁 | 确立代码同源契约（SSOT）、独立 `git worktree` 隔离、`main` 默认检查全绿与候选合并验证门禁 |
| **ADR-016** | [0016-review-gates-and-nondestructive-recovery.md](0016-review-gates-and-nondestructive-recovery.md) | 审查提案 | `Proposed` | 待实现测试策略 | 关于 `acceptance_pending` 构建标签隔离与测试清单的提案（待阶段二人工裁决）；现行非破坏性恢复与合并纪律已纳入 ADR-015/018 |
| **ADR-017** | [0017-repository-local-progress-source.md](0017-repository-local-progress-source.md) | 台账治理 | `Accepted` | 进度与实证边界 | 以仓内 SDLC 文档与 `docs/verification/` 实测证据作为唯一协作依据，当前阶段文档维护唯一交付状态表 |
| **ADR-018** | [0018-sdlc-only-document-structure.md](0018-sdlc-only-document-structure.md) | 文档结构 | `Accepted` | 生命周期 / 文档职责 | 按 SDLC 组织仓内文档：`README` 负责导航，阶段一维护需求与验收，阶段二维护架构设计与契约状态 |
| **ADR-019** | [0019-human-controlled-shared-contract-changes.md](0019-human-controlled-shared-contract-changes.md) | 共享契约受控流 | `Accepted` | 路径门禁 / 人工验收 | 扩展共享契约保护，统一主工作树受控提交入口 |
| **ADR-020** | [0020-drain-and-stop-semantics.md](0020-drain-and-stop-semantics.md) | `R02` | `Accepted for controlled candidate` | `internal/nginx` / `internal/deploy` / 配置 | 保留 S6 自然完成；省略 Nginx worker 强制退出计时，以 SIGTERM 加控制面等待上限收敛旧容器，禁止 SIGKILL |
| **ADR-021** | [0021-stage-two-test-delivery-policy.md](0021-stage-two-test-delivery-policy.md) | `R03` | `Accepted for controlled candidate` | 阶段二验证 / 阶段三交接 | 默认门禁全绿，未实现业务保持 `not_executed`，不采纳 `acceptance_pending` 标签 |
| **ADR-022** | [0022-auto-rollback-failure-counting.md](0022-auto-rollback-failure-counting.md) | `R04` | `Accepted for controlled candidate` | `internal/rollback` / `internal/store` | 自动回滚失败保留继承计数、直接 `OPEN`、禁止递归；常规与人工路径按既有规则计数 |
| **ADR-023** | [0023-unplanned-exit-zero-classification.md](0023-unplanned-exit-zero-classification.md) | `R05` | `Accepted for controlled candidate` | Docker Events / 留证 / 回滚 | 非计划 exit 0 归 `docker_die`；只有真实 `OOMKilled=true` 才归 `docker_oom` |
| **ADR-024** | [0024-alertmanager-durable-failure-response.md](0024-alertmanager-durable-failure-response.md) | `R06` | `Accepted for controlled candidate` | Alertmanager / API / 存储 | 可处理事件持久化失败返回 `503`；忽略、重复和非法项返回 `200` 摘要并靠持久化去重 |
| **ADR-025** | [0025-github-webhook-external-source-preparation.md](0025-github-webhook-external-source-preparation.md) | `R07` | `Accepted for controlled candidate` | Git Webhook / 配置 / 构建边界 | v1 只支持 GitHub push；外部流程准备准确源码，控制面验证干净提交并禁止网络 fetch/pull |
