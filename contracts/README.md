# DeployPulse 阶段二正式技术契约入口

此目录存放可编译或可校验的契约及设计说明。**当前阶段与交付状态仍分别以根 README 和 `docs/spec/stage2-architecture-and-contracts.md:87` 为准**。本分支是待人工审阅的契约候选，不能仅因下述检查通过就认定已通过阶段出口。

| 领域 | 唯一技术定义与用途 |
| :--- | :--- |
| 模块设计与边界 | [architecture.md](architecture.md)、各 `internal/*/contracts.go` 与 `internal/domain/`：副作用、资源归属、事务与恢复边界 |
| 状态流转 | [lifecycle.json](lifecycle.json)：十条边与完整 49 对矩阵；SQL 约束为防御层，领域守卫在阶段三实现 |
| 存储 | `internal/store/migrations/0001_initial.sql`：四表 DDL、索引、外键、终态与迁移守卫；`internal/store/contracts.go`：原子事务命令 |
| HTTP 与 wire 类型 | [openapi.json](openapi.json) 为 SSOT；`internal/wire/types.gen.go` 由 `scripts/generate_wire.py` 生成；Go 值类型本身不执行 required/enum 校验 |
| 配置 | [config.schema.json](config.schema.json) 定义输入结构，[config-rules.json](config-rules.json) 定义时序关系与启动语义，`internal/config/contracts.go` 定义内部 Go 结构；根 `config.example.yaml` 为 YAML 1.2 的 JSON 子集 |
| 留证与动态采集 | [report.schema.json](report.schema.json)、[file-sd.schema.json](file-sd.schema.json)、[events.json](events.json)、[metrics.json](metrics.json) |
| CLI | [cli.json](cli.json)：六命令、参数、输出、退出码，路由引用 OpenAPI operationId |
| 验证设计与阶段三交接 | [acceptance.json](acceptance.json)：完整场景断言、故障注入、证据要求；[implementation-order.json](implementation-order.json)：先后关系、独立写集合与门槛 |
| 人工裁决 | [decisions.json](decisions.json) 与 [dependencies.json](dependencies.json)：记录 R01 已提交及 R02-R07/H01 已批准的候选边界；F01 仍需最终包审查 |

## 本阶段检查

Go 检查仅编译接口及运行已经存在的契约测试；没有测试的包会明确显示 `[no test files]`。DDL 测试使用本机 Python SQLite 执行真实 SQL，不等于 Go 驱动适配器通过。Schema 示例均为合成输入，不是 Docker 留证或产品验收记录。

```bash
go mod download
go vet ./...
go test -v -race ./...
python3 .githooks/tests/test_pre_commit.py -v

# 独立环境安装精确版本的作者校验工具；不写入 go.mod。
uv venv /tmp/deploypulse-stage2-validation
uv pip install --python /tmp/deploypulse-stage2-validation/bin/python \
  -r contracts/requirements-validation.txt
/tmp/deploypulse-stage2-validation/bin/python scripts/validate_contracts.py
/tmp/deploypulse-stage2-validation/bin/python -m unittest discover -s contracts/tests -v
python3 scripts/generate_wire.py --check
git diff --check
```

沙盒中可将 `GOCACHE`、`UV_CACHE_DIR` 分别指向任务专属 `/tmp` 目录。Schema 和离线配置验证器不读取真实服务目录、环境 Secret、Docker 或 Go SQLite 连接；这些真实启动检查仍由 config-rules 的 startup_checks 和验收矩阵约束。作者工具不接受任意 YAML，仅校验仓内 JSON 形式样例，生产 YAML 加载必须严格处理未知/重复键、多文档、symlink 和 Secret。

## 留证恢复与报告语义

报告 JSON 必须包含规范化的完整原始证据；先持久 JSON，再从它渲染 Markdown。任意一步崩溃后均不能重新采集覆盖已有规范 JSON。`report_base_path` 为报告根下的相对无后缀路径，API 只按发布 ID 查询，不允许传入文件系统路径；读取前仍须做 realpath/symlink containment 校验。最新报告按事故 `created_at,id` 排序，支持 Accept JSON/Markdown。

采样集合与当前 cgroup 读取结果是独立事实。`frames_captured` 必须等于实际 frames 长度；零帧时 last_sample_at 为 null 且有原因，内存上限包括帧内容及索引元数据。`docker_oom` 必须有真实 Inspect.OOMKilled 证据；丢失 Inspect 时不能反推 false/true。报告中的 unavailable 是采样或证据读取状态，不代表磁盘写入成功。

## 人工整合边界

本候选不修改 `AGENTS.md`、规约、钩子或旧 ADR 正文以外的历史文件，不执行 main 合并或远端推送。R02-R07 的决策已由人工确认，但候选仍须完成最终包审查、补齐必要 Superseding ADR、追加验证证据并由人工授权 `main` 受控提交；本候选落盘不等于阶段二出口或阶段三开工。

R03 已选择默认检查全绿的 A 方案：此候选只提交可执行的契约验证，业务验收写为断言设计并标为 `not_executed`；不添加 `acceptance_pending` 标签、不跳过失败测试，不把未执行业务场景算作通过。实现任务中新增业务测试必须经历真实断言 RED→GREEN 后与实现一起进入候选合并。
