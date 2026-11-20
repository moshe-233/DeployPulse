# ADR-003：Docker Engine Go SDK 模块路径统一为 `github.com/moby/moby/client`

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q03`
- **作用范围**：`go.mod`、`internal/docker/`、`AGENTS.md`、`docs/spec/stage2-architecture-and-contracts.md`
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。

## 一、背景与依据

1. 早期设计草稿曾指定使用旧路径 `github.com/docker/docker/client` 并显式调用 `client.WithAPIVersionNegotiation()`；同时 `d9a4818:AGENTS.md:22` 要求“未经显式更新契约前，不擅自修改原指定路径与 API 协商要求”。
2. 2026-11-19 技术调研与本机环境实测确认：
   - [Docker Engine SDK 官方文档](https://docs.docker.com/reference/api/engine/sdk/) 已将官方推荐的 Go 客户端模块路径迁移至 **`github.com/moby/moby/client`**。
   - [moby/client 官方文档](https://pkg.go.dev/github.com/moby/moby/client#WithAPIVersionNegotiation) 说明新版客户端已默认开启 API 版本自动协商，原 `WithAPIVersionNegotiation()` 已标记为废弃的空操作（deprecated no-op）。
   - 本机实测 Docker Engine 版本为 **`29.9.3`**（API `1.56`，最低支持 `1.40`），且 `docs/verification/2026-11-19/environment.json:41` 显示 Engine 自身模块路径即为 `"Module": "github.com/moby/moby/v2"`。
   - 旧路径 [`github.com/docker/docker@v28.5.2+incompatible`](https://pkg.go.dev/github.com/docker/docker@v28.5.2%2Bincompatible/client) 已非上游推荐路径，且未验证与 Engine `29.9.3` 的兼容性。

## 二、决策内容

1. **更新官方 SDK 模块路径契约**：
   - 将生产代码的 Docker Engine Go SDK 模块路径正式更新为 **`github.com/moby/moby/client`**（配合同源 Moby API 类型包），并同步至 `AGENTS.md` 与 `docs/spec/stage2-architecture-and-contracts.md`。
2. **保持 API 版本自动协商并锁定精确版本**：
   - 初始化客户端时保持与本地 Docker Daemon（`unix:///var/run/docker.sock` 或配置指定地址）的 **API 版本自动协商能力**（直接使用新版默认协商机制，无需调用已废弃的 no-op 选项）。
   - 阶段二初始化 `go.mod` 时，必须实测并锁定兼容本机 Docker Engine `29.9.3`（API `1.56` / 最低 `1.40`）的精确版本号，严禁使用 `go get ...@latest`。
3. **直连真实 Daemon 与接口解耦**：
   - 生产路径必须 100% 通过该官方 Go SDK 调用真实 Docker Daemon，严禁通过 `os/exec` 包装 `docker` CLI 或使用 Mock 替代生产调用（`NG-A6`）。
   - `internal/docker/` 对上层暴露领域接口（涵盖 Network、Image Build/Inspect、Container Create/Start/Stop/Remove/Inspect、Exec、Logs、Stats 与 Events 订阅），仅在单元测试中允许为上层模块注入接口替身。

## 三、方案权衡

| 候选方案 | 改动影响半径 | 潜在失效模式 | 回退成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：更新契约采用官方推荐的 `github.com/moby/moby/client` 并锁定精确版本 | 仅涉及 `go.mod` 与 `internal/docker/` 适配层（上层业务通过内部接口解耦） | 新版客户端部分 API 签名与旧版教程示例不同，实现 `internal/docker/` 时须以锁定版本的 GoDoc 与编译器检查为准 | 低（`internal/docker/` 对内封装了统一接口，更换底层 SDK 仅影响单包） |
| **方案 B（否决）**：继续沿用旧路径 `github.com/docker/docker/client` | 暂不修改早期文字约定 | `+incompatible` 旧版本与本机 Engine `29.9.3`（`moby/v2` / API `1.56`）存在协议与类型偏差风险，后续仍需二次迁移 | 低～中（需重写 `internal/docker/` 适配层与 `go.mod`） |

## 四、验收标准

1. **依赖与源码检查**：`go.mod` 锁定明确版本的 `github.com/moby/moby` 客户端模块；`internal/` 与 `cmd/` 生产代码中不存在任何通过 `os/exec` 调用 `docker` CLI 的实现。
2. **真实 Daemon 集成测试**：连接本机真实 `unix:///var/run/docker.sock`（Engine `29.9.3`），通过 Go 集成测试完整验证：`Ping`（确认 API 版本协商）、自定义网络创建/查删、`ImageBuild` + `ImageInspect`（获取真实 `sha256:...` 摘要）、`ContainerCreate/Start/Inspect/Exec/Logs/Stats/Stop/Remove` 及 `Events` 订阅（支撑场景 **`S1`、`S5`、`S11b`、`S12`**）。

## 五、未实测边界

- 截至 `2026-11-20`，仓库尚未初始化 `go.mod` 与 Go 源码，`github.com/moby/moby/client` 的精确锁定版本号及其在本机 Docker Engine `29.9.3`（Go `1.27.4`）下的 8 类 SDK 调用尚未编写代码实测。该项将在阶段二依赖选型与阶段三 `internal/docker` 适配层实现时完成验证。
