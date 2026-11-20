# DeployPulse 架构决策记录

> **当前阅读方式**：从 [README](../../README.md) 进入当前 SDLC 阶段；需求见[阶段一](../spec/stage1-scope-and-acceptance.md)，设计与契约产物见[阶段二](../spec/stage2-architecture-and-contracts.md)。ADR 按具体设计问题查阅，不作为另一份进度清单。

## 有效性与演进规则

- 已采纳 ADR 正文遵守 Append-Only；变更决策新增 Superseding ADR，经人工裁决后仅在旧 ADR 顶部追加替代关系并更新本索引。
- 文档职责按 [ADR-018](0018-sdlc-only-document-structure.md) 执行；阶段状态由当前阶段文档维护，产品架构和验收标准遵循有效 ADR。
- 协作依据以仓库内 SDLC 文档及验证证据为准，官方技术来源用于设计溯源。
- ADR-016 仍为 Proposed。阶段二需明确未实现行为的测试组织方式；不能把提案当成已生效门禁，也不能把文档整理当作正式契约或业务验收完成。

## 决策索引

下列记录日期均为 2026-11-20。验证状态以对应记录日期为准，当前状态见阶段文档。

| 编号 | 文件 | 议题 | 状态 | 范围 | 核心裁决 |
| :---: | :--- | :--- | :--- | :--- | :--- |
| **ADR-001** | [0001-baseline-and-evidence.md](0001-baseline-and-evidence.md) | `Q01` | `Accepted` | 基线 / 证据 | 保存原始证据、记录实测边界、维护可审查基线 |
| **ADR-002** | [0002-v1-deployment-topology-and-environment-gate.md](0002-v1-deployment-topology-and-environment-gate.md) | `Q02` | `Accepted` | 拓扑 / 范围 / 环境 | 宿主原生单实例控制面 + Compose 四组件；Non-Goals 与环境前置验收边界继续有效 |
| **ADR-003** | [0003-docker-engine-go-sdk-module-path.md](0003-docker-engine-go-sdk-module-path.md) | `Q03` | `Accepted` | `go.mod` / `internal/docker` | 显式更新 Docker SDK 契约路径为上游官方推荐 `github.com/moby/moby/client`（默认 API 版本协商），锁定兼容本机 Engine `29.9.3`（API `1.56`）的版本并禁止不受控 `@latest` |
| **ADR-004** | [0004-sqlite-driver-version-and-wal-baseline.md](0004-sqlite-driver-version-and-wal-baseline.md) | `Q04` | `Accepted` | `go.mod` / `internal/store` / CI | SQLite Go 驱动实际嵌入/链接版本须满足 `sqlite_version() >= 3.51.3`（防 WAL-reset），启动与单测强断言；全连接强制 WAL + `busy_timeout >= 5000`，长耗时操作禁持 DB 事务 |
| **ADR-005** | [0005-prometheus-file-sd-service-discovery.md](0005-prometheus-file-sd-service-discovery.md) | `Q05` | `Accepted` | `deploy/prometheus.yml` / `internal/observability` | 采用 `file_sd_configs` 原子写共享 JSON targets 直采各业务容器（禁经 Nginx 混采、禁暴露 `docker.sock`），强附 `service`/`deploy_id`/`version`/`slot` 标签 |
| **ADR-006** | [0006-four-table-minimal-columns-and-409-lock-rejection.md](0006-four-table-minimal-columns-and-409-lock-rejection.md) | `Q06` | `Accepted` | `internal/store` / `internal/api` / `T2` | 严守 4 表红线不变，补齐 6 项最小必需列与 `docker_die` 枚举；并发锁冲突于入库前同步返回 HTTP `409` 不落垃圾单，`T2` 收敛为入库后中断/异步前置失败 |
| **ADR-007** | [0007-timing-inequalities-probe-and-zero-502-thresholds.md](0007-timing-inequalities-probe-and-zero-502-thresholds.md) | `Q07` | `Accepted` | `internal/config` / `deploy/` / `scripts/` | 冻结排空链不等式 A、自洽观察链不等式 B（`safety_margin=scrape+eval+delivery_margin=25s`）、探针/冷却/熔断默认量级与零 502 流量范围及压测门槛（全部标注待实测） |
| **ADR-008** | [0008-rollback-7-state-flow-and-no-recursive-rollback.md](0008-rollback-7-state-flow-and-no-recursive-rollback.md) | `Q08` | `Accepted` | `internal/deploy` / `internal/rollback` | 冻结 7×7 矩阵（10 合法 `T1~T10` + 39 非法双层 CAS 拒绝）；回滚单复用 7 态无捷径；`auto_rollback` 任一阶段 `FAILED` 严禁递归并直达 `OPEN` |
| **ADR-009** | [0009-circuit-breaker-failure-counting-and-open-boundary.md](0009-circuit-breaker-failure-counting-and-open-boundary.md) | `Q09` | `Accepted` | `internal/rollback` / `internal/deploy` | 冻结 `consecutive_failures` 全路径计数/清零（`T8`/`T10` 含冷却期 `+1`，`T9` 仅常规发版清零、`auto_rollback` 严禁清零）；`OPEN` 拒常规发版与自动回滚（`423`），允许人工 `manual_rollback` 止血且维持 `OPEN` 至 `unlock` |
| **ADR-010** | [0010-atomic-service-lock-handover-on-auto-rollback.md](0010-atomic-service-lock-handover-on-auto-rollback.md) | `Q10` | `Accepted` | `internal/deploy` / `internal/store` | `T10` 单短事务原子完成原单 CAS `FAILED` + 新建 `auto_rollback`（初始严格 `PENDING`）+ `service_locks.deploy_id` 改绑，提交后经 `T1` 启动，杜绝插队 TOCTOU |
| **ADR-011** | [0011-drain-timeout-keep-old-container-and-active-slot.md](0011-drain-timeout-keep-old-container-and-active-slot.md) | `Q11` | `Accepted` | `internal/nginx` / `internal/deploy` / `demo-app` | `S6` 排空超时不二次切流、同步 `active_slot` 为新槽、保留旧槽不强杀、原单置 `FAILED` 计 `+1` 并显式告警无观测风险；在途判定信号独立于宿主 `/proc` |
| **ADR-012** | [0012-switching-crash-recovery-traffic-first-reconciliation.md](0012-switching-crash-recovery-traffic-first-reconciliation.md) | `Q12` | `Accepted` | `internal/deploy` / `internal/nginx` | `ReconcileOnStartup` 锁定「实测线上流量归属」为第一判据：`S10b` 保守回退、`S10c` 严禁删在线新容器补无强杀排空后经 `T7` 续观并重绑持续持锁，禁凭 TTL/PID 盲抢 |
| **ADR-013** | [0013-post-observing-incident-scope-and-immutable-succeeded.md](0013-post-observing-incident-scope-and-immutable-succeeded.md) | `Q13` | `Accepted` | `internal/rollback` / `internal/observability` | v1 自动回滚仅作用于 `OBSERVING` 观察窗内；严守 `SUCCEEDED` 终态不可变，窗外告警/OOM/`docker_die` 仅留证打点由人工 `rollback`；诚实降级 `unavailable` 禁填零 |
| **ADR-014** | [0014-control-plane-minimal-access-and-build-allowlist.md](0014-control-plane-minimal-access-and-build-allowlist.md) | `Q14` | `Accepted` | `internal/api` / `internal/config` / `cmd/deploypulse` | 管理 API 默认仅绑 `127.0.0.1` + 可选静态 Bearer Token（绝无账号/RBAC）；Git Webhook 配 Secret 强制 HMAC-SHA256；构建上下文/Dockerfile/分支全量静态白名单 |
| **ADR-015** | [0015-methodology-sdlc-and-doc-tiering-alignment.md](0015-methodology-sdlc-and-doc-tiering-alignment.md) | 治理演进 | `Accepted` | 规约 / 方法论 | 代码同源契约、协作隔离、默认检查全绿与候选合并门禁 |
| **ADR-016** | [0016-review-gates-and-nondestructive-recovery.md](0016-review-gates-and-nondestructive-recovery.md) | 审查提案 | `Proposed` | 待实现测试策略 | 标签隔离/登记方式仍待阶段二裁决；现行恢复及合并纪律见 ADR-018 |
| **ADR-017** | [0017-repository-local-progress-source.md](0017-repository-local-progress-source.md) | 台账治理 | `Accepted` | 资料边界 | 仓库内 SDLC 文档与实证作为协作依据，当前阶段文档维护产物状态 |
| **ADR-018** | [0018-sdlc-only-document-structure.md](0018-sdlc-only-document-structure.md) | SDLC 文档整合 | `Accepted` | 生命周期 / 阶段产物 | README 导航，阶段一需求与验收，阶段二设计与契约；按阶段产物维护状态 |
