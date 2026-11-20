# ADR-004：SQLite Go 驱动选型、`sqlite_version() >= 3.51.3` 与 WAL 并发基线

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q04`
- **作用范围**：`go.mod`、`internal/store/`、`.github/workflows/ci.yml`
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。

## 一、背景与依据

1. DeployPulse 采用单机 SQLite（WAL 模式，4 张核心表）作为持久化存储，不引入 MySQL、PostgreSQL 或 Redis（`NG-A3`）。
2. 基于 [SQLite WAL 官方文档](https://www.sqlite.org/wal.html) 与 [PRAGMA busy_timeout 文档](https://sqlite.org/pragma.html#pragma_busy_timeout)，在 Go `database/sql` 下使用 SQLite 存在三项关键工程风险：
   - **`busy_timeout` 是连接级（per-connection）设置**：若仅在初始化时调用一次 `db.Exec("PRAGMA busy_timeout=5000")`，连接池后续新建的连接不会继承该配置，并发写入时仍会直接抛出 `SQLITE_BUSY`。
   - **历史版本 WAL-reset 缺陷**：SQLite 官方在 **`3.51.3`**（及部分官方回补分支）中修复了 WAL-reset 缺陷；Go 驱动自身的模块版本号不等于其内嵌或动态链接的 SQLite C 引擎版本，必须通过运行时查询 `SELECT sqlite_version()` 确认。
   - **长事务锁阻塞**：若在镜像构建、健康探针轮询、Nginx `reload` 或连接排空期间持有 SQLite 写事务，会导致严重的写锁阻塞及崩溃后事务脏态。

## 二、决策内容

1. **强制校验底层 SQLite 引擎版本（防 WAL-reset）**：
   - 在选定 SQLite Go 驱动（对比纯 Go `modernc.org/sqlite` 与 CGO `mattn/go-sqlite3`，兼顾本机与 CI 构建成本）时，**必须实测确认驱动实际返回的 `SELECT sqlite_version()` 满足 `>= 3.51.3`**（若使用含官方 WAL-reset 修复回补的分支，须核实上游发布说明并在单测中显式白名单断言）。
   - 控制面启动自检与 `internal/store` 单元测试中**强制断言 `sqlite_version()` 达标**，不满足时立即 fail-fast 退出。
2. **连接池全连接 PRAGMA 生效**：
   - 数据库初始化时确保 `PRAGMA journal_mode = WAL;` 与 `PRAGMA foreign_keys = ON;` 生效。
   - 通过连接钩子（Connector Hook）或驱动 DSN 参数，确保连接池中**每个新建连接**均自动执行 `PRAGMA busy_timeout = 5000;`（`>= 5000ms`）与 `PRAGMA synchronous = NORMAL;`，并合理收敛写并发（如单写连接池或受控串行写）。
3. **短事务边界与 CAS 乐观并发控制**：
   - **严禁跨外部 I/O 持有数据库事务**：镜像构建、探针轮询、Docker Exec（`nginx -t`/`reload`）、连接排空与观察窗等待必须在数据库事务外执行；单次写事务仅包含元数据状态更新与服务锁操作（目标持锁时长 `< 100ms`）。
   - **所有状态迁移 SQL 必须携带前置状态条件**：统一使用 `WHERE id = ? AND status = ?` 并强校验 `RowsAffected == 1`；若返回 `0` 则立即返回并发冲突错误并中止后续副作用。

## 三、方案权衡

| 候选方案 | 改动影响半径 | 潜在失效模式 | 回退成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：启动与单测强断言 `sqlite_version() >= 3.51.3` + 全连接 PRAGMA + 短事务 CAS | `go.mod`、`internal/store/` 及 CI 环境配置 | 若候选纯 Go 驱动尚未同步升级到 `>= 3.51.3`，需切换至 CGO 驱动并确保本机与 GitHub Actions 环境具备兼容的 `libsqlite3` / C 编译工具链 | 低（存储层通过 `internal/store/` 封装在标准 `database/sql` 之后，切换驱动仅需修改驱动注册与 DSN） |
| **方案 B（否决）**：不校验底层 SQLite 引擎版本，任意选用常见驱动并仅在启动时执行一次 `db.Exec("PRAGMA ...")` | 初期代码最少 | 暴露于 WAL-reset 缺陷与新连接未继承 `busy_timeout` 的隐患下，在高并发撞锁（`S11a`）或崩溃重启（`S10`）中极易偶发 `SQLITE_BUSY` 或数据损坏 | 中（后期排查偶发 WAL 并发故障成本高） |

## 四、验收标准

1. **引擎版本与每连接 PRAGMA 单测**：
   - 单元测试执行 `SELECT sqlite_version()` 并断言版本 `>= 3.51.3`。
   - 开启多连接并发读写时，在多条独立连接上分别查询并断言 `PRAGMA journal_mode == "wal"`、`PRAGMA foreign_keys == 1`、`PRAGMA busy_timeout >= 5000`。
2. **高并发竞态测试**：
   - `go test -v -race ./internal/store/...` 退出码为 `0`。
   - `N >= 10` 个并发协程同时争抢服务锁或推进同一状态时，零数据竞态、零未处理的 `SQLITE_BUSY` 错误，且 CAS 重复更新（`RowsAffected == 0`）拦截率达 `100%`（支撑场景 **`S10`、`S11a`**）。

## 五、未实测边界

- 截至 `2026-11-20`，尚未最终敲定采用 `modernc.org/sqlite` 还是 `mattn/go-sqlite3`，候选驱动在本机与 GitHub Actions Runner 上实际内嵌/链接的 `sqlite_version()` 及 WAL 并发性能待阶段二依赖选型与阶段三存储层实现时实测确认。
