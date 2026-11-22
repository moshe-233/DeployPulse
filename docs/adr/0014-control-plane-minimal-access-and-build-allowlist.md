# ADR-014：控制面最小访问面鉴权与构建输入静态白名单边界

- **状态**：`Accepted`
- **替代指向**：R06 的 Alertmanager 持久化响应由 [ADR-024](0024-alertmanager-durable-failure-response.md) 补充，R07 的 GitHub 源码准备责任由 [ADR-025](0025-github-webhook-external-source-preparation.md) supersede 本文未定义的边界；其余最小访问面与白名单规则继续有效。
- **日期**：`2026-11-20`
- **对应议题**：`Q14`
- **作用范围**：`internal/api`（REST API 与 Webhook）、`internal/config`（配置白名单校验）、`cmd/deploypulse`（CLI 客户端）
- **关联决策**：[ADR-002](0002-v1-deployment-topology-and-environment-gate.md)、[ADR-006](0006-four-table-minimal-columns-and-409-lock-rejection.md)、[ADR-009](0009-circuit-breaker-failure-counting-and-open-boundary.md)
- **不可变声明**：本文档遵循 Append-Only 原则；后续若需调整裁决，须新增 `Superseding` ADR 并经人工审批。

## 一、背景与依据

1. **不做复杂账号与权限系统**：系统明确将用户登录、RBAC 权限树、多租户、JWT/OAuth2（`NG-A4`）以及 Web 管理后台（`NG-A1`）划为永久禁区。
2. **控制面实际面临的安全风险**：
   - `deploypulsed` 对外提供管理 REST API（`deploy`、`status`、`history`、`rollback`、`unlock`、`report`）、`POST /webhook/git` 与 `POST /webhook/alertmanager`。
   - 在 `BUILDING` 阶段，控制面会调用宿主机 Docker Engine SDK 从本地目录构建容器镜像。如果允许 API 或 CLI 请求动态传入宿主机构建目录、Dockerfile 路径或自定义挂载卷，将直接引发路径穿越、宿主机任意文件读取甚至容器逃逸风险。
   - 因此，需要在不引入账号体系的前提下，通过最小网络监听面、静态 Token / HMAC 验签及配置文件静态白名单来收敛安全边界。

## 二、决策内容

### 2.1 最小网络监听面与轻量鉴权

1. **管理 REST API 默认绑定本地回环 + 可选静态 Bearer Token**：
   - 管理 REST API 默认**仅绑定 `127.0.0.1`**（供本机 CLI 调用，严禁默认监听 `0.0.0.0` 向外网暴露）。
   - 支持**可选的单一静态 Bearer Token**（通过环境变量或配置注入，使用恒定时间比对 `constant-time compare`）：启用 Token 时，所有管理接口均强制校验，缺失或错误 Token 在入库前同步返回 HTTP `401 Unauthorized`；未配置 Token 时仅依赖 `127.0.0.1` 本机回环边界。
   - **架构红线**：严禁引入用户表、登录接口、Session/JWT/OAuth2、多租户或 RBAC 角色体系。
2. **Webhook 端点网络隔离与签名校验**：
   - `POST /webhook/alertmanager`：仅对 Docker 内网私网开放（供 Compose 内的 Alertmanager 回调），逐条校验告警的 `status`、`labels`（`service`/`deploy_id`/`version`/`slot`）、`startsAt` 与 `fingerprint`，快速返回 HTTP `200 OK` 及逐条处理摘要，避免 Alertmanager 持续重试。
   - `POST /webhook/git`：当配置了 Webhook Secret 时，**强制校验 HMAC-SHA256 签名**（恒定时间比对），缺签或签名错误在入库前同步返回 HTTP `401` / `403`；非白名单分支的 Push 事件直接返回 `200` / `202 ignored` 且不创建发布单；对相同 `(service, commit_sha)` 或重复投递的 Webhook 事件执行短窗幂等去重，防止网络重试引发重复发布。
3. **CLI 纯 HTTP 薄客户端边界**：
   - `cmd/deploypulse`（含 `deploy`、`status`、`history`、`rollback`、`unlock`、`report` 六个子命令）严格实现为调用管理 REST API 的纯 HTTP 客户端，**严禁直连 `/var/run/docker.sock` 或直接读写 SQLite 数据库文件**。

### 2.2 构建输入静态白名单与入库前同步拒单

1. **构建来源 100% 在 `config.yaml` 中静态声明**：
   - 所有受管服务的注册名称、宿主机源码构建上下文目录（build context）、Dockerfile 相对路径、允许触发自动发布的 Git 分支白名单、镜像名称前缀、容器资源限制（如 `--memory`）及允许的演练参数白名单，**必须全部在 `config.yaml` 中静态声明**。
   - `internal/config` 启动加载时验证所有路径合法且不越界，配置非法时直接 fail-fast 拒绝启动。
2. **请求入参严格受限（防路径穿越与注入）**：
   - CLI `deploy` 与 `POST /webhook/git` 仅允许传入受限业务标识（已注册的 `service` 名称、符合字符集约束的 `version`/`commit_sha`，以及针对 `demo-app` 的受控演练枚举如 `FAULT_MODE`）。
   - **绝对禁止**接受任何请求动态传入或覆盖宿主机目录路径、Dockerfile 路径、自定义构建命令、容器挂载卷或未注册的服务名。
3. **入库前同步拒单（零垃圾单，与 [ADR-006](0006-four-table-minimal-columns-and-409-lock-rejection.md) 保持一致）**：
   - 下列非法或受阻请求必须在写入 `deployments` 表**之前**同步拦截并返回明确 HTTP 状态码与结构化错误信息，**严禁在 `deployments` 表中产生垃圾记录**：
     - JSON 格式错误、必填项缺失、非法字符/路径穿越尝试、未知演练参数 → HTTP `400 Bad Request`
     - 服务名未在 `config.yaml` 白名单中注册 → HTTP `404 Not Found`（或 `400`）
     - 静态 Bearer Token 无效或 Git Webhook HMAC-SHA256 验签失败 → HTTP `401` / `403`
     - 服务处于熔断 `OPEN` 态时的常规发版请求 → HTTP `423 Locked`（见 [ADR-009](0009-circuit-breaker-failure-counting-and-open-boundary.md)）
     - 同服务并发锁冲突 → HTTP `409 Conflict`（见 [ADR-006](0006-four-table-minimal-columns-and-409-lock-rejection.md)）

## 三、方案权衡

| 权衡维度 | 备选方案（均未采用） | 改动影响半径 | 未采用原因（失效模式） | 回退成本 |
| :--- | :--- | :--- | :--- | :--- |
| **管理 API 鉴权** | 完全不支持静态 Bearer Token，仅依赖 `127.0.0.1` 绑定 | 省去少量 HTTP 鉴权中间件代码 | 若运维通过 SSH 端口转发或内网绑定在跳板机访问管理 API，将没有任何请求级口令保护 | 低（静态 Token 为可选配置，不配置时即等价于纯 `127.0.0.1` 边界） |
| **构建目录入参** | 允许 CLI `deploy` 动态传入宿主机目录与 Dockerfile 路径以覆盖 `config.yaml` | 涉及 `internal/api`、`cmd/deploypulse` 与 `internal/deploy` 构建接口签名 | ① 调用方可通过路径穿越（如指向 `/etc` 或敏感目录）借 Docker 构建上下文打包读取宿主机文件；② 破坏构建来源的可审计性与可复现性 | 高（一旦在公开 API/CLI 契约中开放路径参数，后续收紧属于破坏性变更） |

## 四、验收标准

| 验收项 | 验收断言与红线 |
| :--- | :--- |
| **默认回环监听与可选 Token 测试** | 默认配置下 `deploypulsed` 管理 API 仅监听 `127.0.0.1`；配置静态 Token 后，无 Token 或错误 Token 的请求 100% 返回 `401` 且 `deployments` 表零新增；携带正确 Token 的请求正常执行 |
| **Git Webhook 验签、分支过滤与幂等测试** | 配置 Secret 后，缺签或篡改签名的请求返回 `401`/`403` 且 `deployments` 表零新增；非白名单分支 Push 返回 `200`/`202 ignored` 且零新增；合法签名重复投递同一 `(service, commit_sha)` 触发短窗幂等去重，不重复建单 |
| **构建静态白名单防注入测试（关联 `S11a`）** | 向 `deploy` 接口传入未注册服务名、包含 `../` 的路径字符、包含 Shell 元字符的 `version`，或尝试传入 `context_dir`/`dockerfile` 覆盖字段：100% 在入库前同步返回 `400`/`404`，`deployments` 表新增行数严格为 `0` |
| **CLI 薄客户端依赖检查** | `cmd/deploypulse` 的导入依赖中严禁出现 `github.com/moby/moby/client`、SQLite 驱动或 `internal/store` |

## 五、未实测边界

- 截至 `2026-11-20`，`internal/api` HTTP 服务、`internal/config` 静态白名单校验与 `cmd/deploypulse` CLI 尚未编码实现；上述监听隔离、HMAC-SHA256 恒定时间验签、可选 Bearer Token 及防注入断言将在阶段三实现与阶段四集成测试中验证。
