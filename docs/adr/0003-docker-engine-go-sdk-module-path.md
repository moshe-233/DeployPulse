# ADR-003：官方 Docker Engine Go SDK 模块路径更新为 `github.com/moby/moby/client`

- **状态**：`Accepted`
- **日期**：`2026-11-20`
- **对应议题**：`Q03`（来源：`D-NFR-02`；显式更新原契约红线 `d9a4818:AGENTS.md:22`）
- **作用范围**：`go.mod`、`internal/docker/`、`AGENTS.md`、`docs/development-guide.md`
- **不可变声明**：本文档遵循 Append-Only 纪律，一经采纳不可直接覆盖修订；后续变更须新增 `Superseding` ADR。

---

## 一、背景与事实依据

1. 原架构契约（`d9a4818:docs/development-guide.md:125`）指定使用 `github.com/docker/docker/client` 并显式传入 `client.WithAPIVersionNegotiation()`；同时 `d9a4818:AGENTS.md:22` 规定「未经显式更新契约前，不擅自修改原指定路径与 API 协商要求」。
2. 2026-11-19 首轮调研与本机 `DP-P0` 实测事实：
   - [Docker 官方 SDK 文档](https://docs.docker.com/reference/api/engine/sdk/) 当前官方推荐模块路径已迁移至 **`github.com/moby/moby/client`**；
   - [新客户端参考](https://pkg.go.dev/github.com/moby/moby/client#WithAPIVersionNegotiation) 明确新版客户端默认启用 API 版本自动协商，原 `WithAPIVersionNegotiation()` 已变为 deprecated no-op；
   - 本机实测 Docker Engine 为 **`29.9.3`**（API `1.56`，最低支持 `1.40`），且 `docs/verification/2026-11-19/environment.json:41` 原始返回中 Engine 自身模块即为 `"Module": "github.com/moby/moby/v2"`；
   - 旧路径 [v28.5.2+incompatible](https://pkg.go.dev/github.com/docker/docker@v28.5.2%2Bincompatible/client) 并非当前推荐模块，也未验证与 Engine `29.9.3` 的兼容性。

---

## 二、最终裁决（冻结不变量）

1. **正式更新官方 SDK 模块路径契约**：
   - 将 DeployPulse 生产路径 Docker Engine Go SDK 契约路径显式更新为官方当前推荐的 **`github.com/moby/moby/client`**（配合同源 Moby API 类型包），同步更新 `AGENTS.md` 与 `docs/development-guide.md`。
2. **保留 API 版本自动协商语义与锁版本纪律**：
   - 初始化客户端必须保持与本地 Docker Daemon（`unix:///var/run/docker.sock` 或配置覆盖地址）的 **API 版本自动协商能力**（采用新版默认协商语义，无需调用已废弃的 no-op 选项）；
   - `DP-P2` 初始化 `go.mod` 时必须**显式评估并锁定兼容本机 Engine `29.9.3`（API `1.56` / 最低 `1.40`）的精确版本号**，严禁使用不受控的 `go get ...@latest`。
3. **守住真实 Daemon 与可测性边界**：
   - 生产执行路径 100% 通过该官方 Go SDK 调用真实 Docker Daemon，严禁 shell 包装 `docker` CLI 或以 Mock 替代生产机制（`NG-A6`）；
   - `internal/docker/` 须面向领域接口抽象（覆盖 Network / Image Build & Inspect / Container Create-Start-Stop-Remove-Inspect / Exec / Logs / Stats / Events），仅在单元测试中允许注入接口替身。

---

## 三、备选方案与三维权衡表

| 方案 | 改动影响半径 | 潜在失效模式 | 回滚成本 |
| :--- | :--- | :--- | :--- |
| **方案 A（已采纳）**：显式更新契约采用官方推荐 `github.com/moby/moby/client` 并锁版本 | 仅影响 `go.mod` 与 `internal/docker/` 封装层（领域层隔离在接口之后） | 上游 v2 客户端 API 签名较旧教程示例有差异，编写 `internal/docker/` 时须以锁定版本真实 godoc 与编译校验为准 | 低（因 `internal/docker/` 对上层暴露自定义接口，切换底层 SDK 仅限单包） |
| **方案 B（否决）**：维持旧路径 `github.com/docker/docker/client`，`DP-P2` 先做最小兼容探针 | 初期免改旧文字契约 | `+incompatible` 旧路径与本机 Engine `29.9.3`（`moby/v2` / API `1.56`）存在较高协议/类型漂移风险，且后续迟早需迁移并二次改契约 | 低～中（需重写 `internal/docker/` 适配层与 `go.mod`） |

---

## 四、可证伪验收锚点

1. **依赖门禁（`DP-P2`）**：`go.mod` 中锁定明确版本的官方 `github.com/moby/moby` 客户端模块，且生产源码 `internal/` 与 `cmd/` 中**不存在**通过 `os/exec` 调用 `docker` CLI 的代码路径。
2. **真实 Daemon 集成验收（`DP-2.3` 出口）**：针对本机真实 `unix:///var/run/docker.sock`（Engine `29.9.3`），Go 集成测试全部通过：`Ping`（验证 API 自动协商）、`Network` 创建/查删、`ImageBuild` + `ImageInspect`（读取真实 `sha256:...` 摘要）、`ContainerCreate/Start/Inspect/Exec/Logs/Stats/Stop/Remove` 与 `Events` 订阅（关联场景 **`S1`、`S5`、`S11b`、`S12`**）。

---

## 五、未实测假设显式声明

- **截至 2026-11-20 尚未实测**：当前仓库尚无 `go.mod` 或任何 Go 源码，`github.com/moby/moby/client` 的具体精确版本号及其在本机 Docker Engine `29.9.3`（Go `1.27.4`）下的全部 8 类 API 调用均**尚未实测验证**，须作为 `DP-2.1` / `DP-2.3` 首要实测门禁完成并在失败时按 ADR 流程处理。
