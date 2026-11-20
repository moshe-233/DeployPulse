# DeployPulse 架构决策记录（ADR）索引

> **定位**：`docs/adr/` 是 DeployPulse 项目的**架构控制面与不可变决策事实源**（SDLC 阶段一至阶段二冻结产物）。
> **治理纪律**：本目录下所有已采纳（`Accepted`）ADR 均受 **Append-Only（只增不改）保护**。

---

## 一、Append-Only 与 Superseding 演进纪律

1. **只增不改（Append-Only）**：已采纳的 ADR 一经合入 `main` 分支，严禁在后续任务或同一实现 Commit 中直接覆盖或篡改其裁决条款（防止 AI 或自动化流程“改规则自证清白”）。
2. **受控演进（Superseding）**：若因真实环境实测阻塞或合法需求演进必须变更既有架构决策，须按以下流程推进：
   - 新建更大编号的 ADR（如 `0015-*.md`），在元信息中显式声明 `Supersedes: ADR-xxxx`，并完整给出新实测证据、三维权衡与变更影响半径；
   - 仅允许在被替代旧 ADR 顶部元信息处追加 `Status: Superseded by ADR-xxxx` 指针，保留原文以维持完整审计链路；
   - 同步更新本索引表及 `AGENTS.md` / `docs/development-guide.md` 中对应契约条款，且必须经人类审批合并。
3. **契约与实现边界**：ADR 仅冻结工程不变量、边界语义与可证伪验收锚点；不替代 `DP-1.2`～`DP-1.5` 的正式 Schema / DDL / OpenAPI / 配置模板或 `DP-P2`～`DP-P7` 的源码实现。

---

## 二、ADR 总目录（`ADR-001` ～ `ADR-014`，全部 `Accepted · 2026-11-20`）

| 编号 | 文件 | 对应议题 | 状态 | 作用范围 | 核心冻结不变量摘要 |
| :---: | :--- | :---: | :---: | :--- | :--- |
| **ADR-001** | [0001-baseline-evidence-and-checklist-sync.md](0001-baseline-evidence-and-checklist-sync.md) | `Q01` | `Accepted` | 仓库基线 / 文档治理 | 保留单入口整合指引，无损保留 `docs/verification/2026-11-19/` 4 份原始 P0 机测证据，补回 6 项语义与 11 条官方溯源，恢复外部上位清单双同步指针 |
| **ADR-002** | [0002-v1-deployment-topology-and-p0-gate.md](0002-v1-deployment-topology-and-p0-gate.md) | `Q02` | `Accepted` | 运行拓扑 / Non-Goals / `DP-P0` | 冻结 v1 为「宿主机原生 `deploypulsed` + Compose 四组件」，冻结 `NG-A1~A6` / `NG-V1~V9`；允许先冻结 `DP-P1` 契约，但进 `DP-P2` 前必须补齐 `strace`/`tcpdump` 并实测宿主 `/proc` 与 cgroup v2 通过 `DP-P0` 出口 |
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
