# R02-R07 契约候选验证（2026-11-22）

本目录记录基于 `main@e0a82b73836ced0ea07666403dcd66517f99dd59` 抽取的 R02-R07 受控候选验证。它证明契约文件可解析、Schema/OpenAPI/生成类型一致、离线规则与候选 Go 接口可编译；不证明 Nginx、Alertmanager、GitHub、Docker 生产链路或 S1-S13 业务场景已经通过。

本候选已落实人工裁决：

- R02：省略 Nginx worker 强制退出计时，`drain_timeout` 只作失败边界，`SIGTERM` 后由控制面等待上限收敛，禁止 `SIGKILL`。
- R03：默认门禁保持全绿；未实现业务保持 `not_executed`，不采纳 `acceptance_pending`。
- R04：自动回滚失败保留继承计数、直接 `OPEN`、禁止递归。
- R05：非计划 exit 0 归 `docker_die`；计划停止由生命周期意图排除。
- R06：可处理事件持久化失败返回 `503`；忽略、重复和逐条非法项返回 `200` 摘要。
- R07：外部流程准备准确、干净的 GitHub checkout；控制面不执行 fetch/pull。

执行命令：

```text
python3 scripts/generate_wire.py --check
<validation-venv>/bin/python scripts/validate_contracts.py
<validation-venv>/bin/python -m unittest discover -s contracts/tests -v
GOMODCACHE=<candidate-cache> GOCACHE=<candidate-cache> go mod download
GOMODCACHE=<candidate-cache> GOCACHE=<candidate-cache> go mod verify
GOMODCACHE=<candidate-cache> GOCACHE=<candidate-cache> go vet ./...
GOMODCACHE=<candidate-cache> GOCACHE=<candidate-cache> go test -count=1 -v -race ./...
```

运行结果和候选文件摘要见同目录 `summary.json` 与 `checks/`。所有 S1-S13 仍为 `not_executed`，必须在阶段三真实实现后 RED→GREEN。
