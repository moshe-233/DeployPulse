# DeployPulse 协作约束

开始工作前先阅读 `docs/development-guide.md` 与 `docs/adr/README.md`（架构契约、不可变 ADR、阶段进度与实测边界）。
严格按用户当轮指定的阶段和范围推进，禁止因清单覆盖 `DP-P0`～`DP-P7` 而跨阶段越界实现。

## 必须守住的契约

- **真实 Docker SDK（`ADR-003`）**：生产路径使用官方推荐的 `github.com/moby/moby/client`（保留默认 API 版本自动协商，锁定兼容本机 Engine `29.9.3` 的版本，禁不受控 `@latest`）；禁止 shell 包装 Docker CLI 或用 Mock 替代生产机制（单元测试允许注入替身）。
- **状态机、4 表与拒单边界（`ADR-004`/`ADR-006`/`ADR-008`）**：严守 7 态（10 合法边 `T1~T10`、零跳态）与 4 张核心 SQLite 表（含 `ADR-006` 冻结的 6 项最小补列与 `docker_die` 枚举）；参数错（`400`）、锁冲突（`409`）与 `OPEN` 常规发版（`423`）于入库前同步直拒不落垃圾单；回滚新建发布单并以 `rollback_of` 关联；SQLite 驱动须实测满足 `sqlite_version() >= 3.51.3` + 连接级 WAL/`busy_timeout >= 5000`。
- **无损蓝绿切流（`ADR-007`/`ADR-011`）**：目录挂载 + `nginx -t -c` 完整候选配置校验 + 原子替换 + 平滑 `reload` 与实际流量核验 + 旧连接排空后 `SIGTERM` 优雅退出；排空超时严禁 `SIGKILL` 报成功，须保旧容器并同步 `active_slot`。
- **真 OOM 留证与作用域（`ADR-005`/`ADR-013`）**：容器启动即订阅 Events 并环形滚动采样，先冻结快照/Inspect/Logs 再删容器；`/proc` 不可见或瞬亡显式标 `unavailable` 禁填零；Prometheus 经 `file_sd_configs` 直采业务容器；v1 自动回滚仅作用于 `OBSERVING` 窗内，`SUCCEEDED` 终态不可变。
- **防雪崩回滚（`ADR-008`/`ADR-009`/`ADR-010`）**：强标签 + `startsAt >= switched_at` 滞后过滤、持久化 `dedup_key` 去重、冷却期照常留证与计数、`auto_rollback` 任一阶段失败直达 `OPEN` 禁递归、`T10` 短事务原子移交锁、仅人工 `unlock` 解锁。
- **重启收敛不死锁（`ADR-012`）**：`ReconcileOnStartup` 以三方核验「实测线上流量归属」为第一判据；`S10c`/`S10d` 续观期间重绑并持续持锁；禁止仅凭 PID / TTL 强抢有效锁。
- **严禁跑偏（`ADR-002`/`ADR-014`）**：冻结 v1 为宿主机原生 `deploypulsed` + Compose 四组件；不新增复杂前端、多机调度、MySQL/Redis/Kafka 或账号 RBAC 系统；管理 API 仅绑回环并采用构建静态白名单。

## 受保护路径与证据纪律

- **`docs/adr/` 受 Append-Only 保护**：已采纳 ADR 禁止直接修改覆盖，变更架构决策须新增 `Superseding` ADR 并经人工审批。
- 仅勾选实际完成且有对应实证的项目；子项部分通过不等于阶段出口通过（`docs/verification/` 原始机测证据只增不删）。
- 同步更新仓库清单与本地《运维开发-能力与项目补全纠偏清单.md》，差异必须显式说明；严禁编造性能指标或把待实测门槛写成已实测结果。
- 当前状态：SDLC 阶段一范围/ADR 冻结与前置准备已收尾，`DP-P0` 于 2026-11-20 验收通过（工具齐全，宿主 UID 1000 / `CapEff=0` 的 `/proc` 与 cgroup OOM 证据已留存；root 容器 FD 为 `unavailable(EACCES)`，同 UID 容器四项可读，按 `ADR-013` 诚实降级且不额外提权）。`ADR-001`～`ADR-014` 保持不可变，`DP-1.2`～`DP-1.5` 正式契约仍未完成，代码目录仅 `.gitkeep` 占位；**下一步仅可按用户指定范围进入第二阶段详细设计，完成 `DP-P1` 出口后方可进入 `DP-P2` 编码**。
