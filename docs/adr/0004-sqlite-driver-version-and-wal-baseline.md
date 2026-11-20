# ADR-004：SQLite Go 驱动选型、底层 `sqlite_version() >= 3.51.3` 与 WAL 并发基线

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q04`（来源：`D-NFR-03`）
- **作用范围**：`go.mod`、`internal/store/`、`.github/workflows/ci.yml`
- **不可变声明**：本文档遵循 Append-Only 纪律，一经采纳不可直接覆盖修订；后续变更须新增 `Superseding` ADR。

---

## 一、背景与事实依据

1. DeployPulse 严守「单机 SQLite（WAL 模式，4 张核心表）」架构红线，不引入 MySQL/PostgreSQL/Redis（`AGENTS.md:9, 14`）。
2. 首轮调研（`docs/development-guide.md:126, 228`）引用 [SQLite WAL](https://www.sqlite.org/wal.html) 与 [PRAGMA busy_timeout](https://sqlite.org/pragma.html#pragma_busy_timeout) 揭示三项高危工程风险：
   - `PRAGMA busy_timeout` 是**连接级（per-connection）**设置；若仅在数据库打开时执行一次 `db.Exec("PRAGMA busy_timeout=5000")`，Go `database/sql` 连接池新建的其他连接不会继承该设置，高并发下仍会瞬报 `SQLITE_BUSY`；
   - SQLite 官方记录了历史版本的 **WAL-reset 缺陷**（已在 SQLite **`3.51.3`** 及部分旧版官方回补中修复）；仅看 Go 驱动包版本号不能证明底层嵌入/链接的 SQLite 引擎已修复该缺陷；
   - 状态机推进若跨越镜像构建、探针轮询、Nginx `reload` 或连接排空持有 SQLite 写事务，将引发严重写锁阻塞与崩溃脏态。

---

## 二、最终裁决（冻结不变量）

1. **引擎版本准入门禁（防 WAL-reset）**：
   - `DP-P2` 选择 SQLite Go 驱动（综合评估纯 Go `modernc.org/sqlite` 与 CGO `mattn/go-sqlite3`，同时兼顾 CI 静态构建成本）时，**必须核验驱动实际嵌入或链接的 `SELECT sqlite_version()` 满足 `>= 3.51.3`**（若采用官方确认含 WAL-reset 回补的旧分支，必须在本阶段核实上游发布说明并在单测中显式白名单断言，严禁盲选未核验驱动）。
   - 控制面启动自检与 `internal/store` 单元测试中**强制断言 `sqlite_version()` 达标**，不达标即 fail-fast 退出。
2. **连接级 PRAGMA 全覆盖**：
   - 打开库时确保 `PRAGMA journal_mode = WAL;` 与 `PRAGMA foreign_keys = ON;` 生效；
   - 通过连接初始化钩子或 DSN 参数确保连接池**每一个新建连接**均自动应用 `PRAGMA busy_timeout = 5000;`（`>= 5000ms`）与合适的 `synchronous = NORMAL`（WAL 推荐配置）；写连接并发受控（如单写池/串行写或可靠重试边界）。
3. **短事务与乐观 CAS 状态守卫**：
   - **长耗时 I/O 严禁持有 DB 事务**：镜像构建、健康探针轮询、Docker Exec（`nginx -t`/`reload`）、连接排空与观察窗等待一律在 DB 事务外执行；单次 DB 写事务仅包裹元数据状态推进与锁变更（目标持锁 `< 100ms`）；
   - **所有状态迁移 SQL 必须携带前置状态条件** `WHERE id = ? AND status = ?` 并强校验 `RowsAffected == 1`（为 `0` 立即返回并发冲突并中止后续副作用）。

---

## 三、备选方案与三维权衡表

| 方案 | 改动影响半径 | 潜在失效模式 | 回滚成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：强制校验实际 `sqlite_version() >= 3.51.3`（启动+单测断言）+ 全连接 PRAGMA + 短事务 CAS | `go.mod`、`internal/store/` 与 CI 构建配置 | 若首选纯 Go 驱动尚未发版升级至 `>= 3.51.3`，则需切换 CGO 驱动并保证本机与 GitHub Actions 环境均安装兼容 `libsqlite3`/C 编译器 | 低（数据库逻辑封装于 `internal/store/` 标准 `database/sql` 接口内，换驱动仅改驱动注册与 DSN） |
| **方案 B（否决）**：忽略底层 SQLite 版本号，直接采用任意常用 Go SQLite 驱动 | 初期选包最快 | 潜在暴露在 WAL-reset 已知缺陷下，高并发崩溃重启演练（`S10`）存在隐蔽数据损坏风险 | 中（事后排查 WAL 异常成本高） |

---

## 四、可证伪验收锚点

1. **启动与单测硬断言（`DP-2.2` / `DP-6.1`）**：
   - 单测执行 `SELECT sqlite_version()` 断言 `>= 3.51.3`（或已登记的官方 WAL-reset 回补版本）；
   - 单测在连接池开启多连接并发读写时，对多条独立连接分别查询 `PRAGMA journal_mode`（`== "wal"`）与 `PRAGMA busy_timeout`（`>= 5000`）；
   - `go test -v -race ./internal/store/...` 退出码 `== 0`，并发压测（`N >= 10` 协程同时尝试写锁/状态推进）`0` 竞态、`0` 未处理 `SQLITE_BUSY`、CAS 重复推进 `RowsAffected == 0` 拦截率 `100%`（关联场景 **`S10`、`S11a`**）。

---

## 五、未实测假设显式声明

- **截至 2026-11-20 尚未实测**：尚未选定最终 Go SQLite 驱动包（`modernc.org/sqlite` vs `mattn/go-sqlite3`），尚未实测候选驱动在本机与 GitHub Actions Runner 上实际嵌入/链接的 `sqlite_version()`、CGO 编译耗时及 WAL 并发吞吐。须在 `DP-2.1` / `DP-2.2` 落地前先行实测确认。
