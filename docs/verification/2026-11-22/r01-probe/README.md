# R01 隔离依赖探针（2026-11-22）

这里保存真实依赖探针及原始输出，不提供 DeployPulse 生产适配器。版本以仓库 go.mod/go.sum 为准。

在仓库根目录执行：

```sh
go mod download
go mod verify
go vet ./...
go test -count=1 -v -race ./...
CGO_ENABLED=0 go test -count=1 -v ./docs/verification/2026-11-22/r01-probe
```

默认测试包含 SQLite/YAML 的 5 个顶层测试与 6 个 YAML 子用例，全部实际执行，没有跳过或待实现标签。它们验证 DSN 对新建物理连接的 PRAGMA、候选四表 DDL、12 并发 CAS/锁争用、提交/回滚时的原子锁移交及严格 YAML/JSON 字段映射。计时仅为本次样本，不代表生产事务延迟保证。

Docker 探针单独运行，不由默认 go test 调用：

```sh
go run -race ./docs/verification/2026-11-22/r01-probe
```

它连接本机 unix:///var/run/docker.sock，使用源码中固定摘要的预载 busybox 镜像，通过 SDK 创建带唯一归属标签的镜像、私网和两个 64 MiB 容器。无宿主目录挂载、无对外端口、无 Docker CLI 包装。成功或失败时只清理本次创建且归属匹配的对象；不用强制删除，清理报错使探针失败。源码具备资源创建副作用，重跑前应明确这是本机隔离探针。

实际覆盖：默认 API 协商、构建流解析和 ImageInspect 摘要、Network Create/Inspect/Remove、Container Create/Start/Inspect/Logs/Stats、Exec Create/Start/Inspect、实际 start 事件的接收、取消和带重叠时间重连重放；分别验证 SIGTERM 与 Stop(timeout=-1)，均观察 TERM_HANDLED 日志及退出码 0。两种 API 可用不代表 R02 的产品停止语义已经裁决。没有测试 Daemon 重启、真实网络断线恢复或生产事件去重器。

testdata/candidate-ddl.sql 是旧候选 67ea58f 的固定测试输入，源为 internal/store/migrations/0001_initial.sql。该副本仅作证据，不是正式迁移、不冻结 F01，也不替代未来正式 DDL 的 SSOT；其来源和 SHA256 见 summary.json。YAML 测试使用明确 yaml/json 标签的代表性结构，完整生产 Config 加载器、路径/Secret 校验尚未实现。

环境：Go 1.27.4-X:nodwarf5、Linux/amd64、Engine 29.10.0/API 1.57、SQLite 3.54.1。仓内历史环境是 Engine 29.9.3/API 1.56；这次未运行旧引擎，也未验证真实降级协商、CI Runner、长期负载或完整业务场景。modernc 的无 CGO 测试通过；没有引入 mattn/go-sqlite3。

日志在 logs/；logs/commands.json 记录独立探针命令与实际退出码，Docker 原始 JSON 在 logs/docker.stdout，探针结束后的资源清单在 logs/resource-inventory.json。最终候选树的门禁输出另保存在本目录。受保护内容只在 main 验收提交后生效。
