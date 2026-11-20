# ADR-0014：控制面最小访问面鉴权与构建输入静态白名单边界

| 元信息项 | 内容 |
| :--- | :--- |
| **状态** | `Accepted` |
| **日期** | `2026-11-20` |
| **对应议题** | `Q14`（归并 `D-S8` + `D-S9`，主人已拍板采用推荐方案 A） |
| **作用范围** | `internal/api`（`DP-1.4`、`DP-4.1`）、`internal/config`（`DP-1.5`、`DP-2.1`）、`cmd/deploypulse`（`DP-4.3`） |
| **关联 ADR** | [ADR-0002](0002-v1-deployment-topology-and-p0-gate.md)、[ADR-0006](0006-four-table-minimal-columns-and-409-lock-rejection.md)、[ADR-0009](0009-circuit-breaker-failure-counting-and-open-boundary.md) |
| **不可变声明** | **Append-Only 受保护契约**：本 ADR 一经 `Accepted` 禁止原地修改或静默覆写；若后续调整裁决，必须新增编号 ADR 并通过 `Supersedes` 声明演进。 |

---

## 一、背景与事实依据

1. **严禁跑偏为 IAM / 复杂后台红线**：`AGENTS.md` 与 `docs/development-guide.md`（第 1 节）明确禁止新增用户登录与权限系统（RBAC / 多租户 / JWT / OAuth2，对应 `NG-A4`）与复杂 Web 管理后台（`NG-A1`）。
2. **控制面实际暴露的安全攻击面**：
   - `deploypulsed` 面向单机运维同时提供管理 REST API（`deploy` / `status` / `history` / `rollback` / `unlock` / `report`）、`POST /webhook/git` 与 `POST /webhook/alertmanager`（`docs/development-guide.md` 第 3 节 `DP-P4`、`DP-P5`）；
   - `BUILDING` 阶段调用本机 Docker Engine SDK 从宿主机目录构建容器镜像（`DP-3.1`），若允许 API/CLI 请求动态传入宿主机构建目录、Dockerfile 路径或自定义构建参数，会直接引入路径穿越、任意文件打包读取甚至容器逃逸风险；
   - 需在**不引入任何账号体系**的前提下，冻结首版最小访问面、验签纪律、构建静态白名单与入库前同步拒单边界。

---

## 二、最终裁决（确定性不变量，采用推荐方案 A）

### 2.1 控制面最小访问面与零 IAM 鉴权边界

1. **管理 REST API 默认回环绑定 + 可选单一静态 Token**：
   - 控制面管理 REST API 默认**仅绑定本地回环地址 `127.0.0.1`**（CLI 通过本机回环调用，严禁默认监听 `0.0.0.0` 对外部网络裸奔）；
   - 支持**可选单一环境变量静态 Bearer Token**（如环境变量注入并采用恒定时间比对 `constant-time compare`）：配置了 Token 时所有管理接口强制验权，缺 Token 或错 Token 于入库前同步返回 HTTP `401 Unauthorized`；未配置时仅依赖 `127.0.0.1` 本机边界；
   - **永久禁区**：严禁引入用户表、登录接口、Session/JWT/OAuth2、多租户或 RBAC 角色权限系统。
2. **Webhook 端点网络隔离与强验签**：
   - `POST /webhook/alertmanager` 仅监听 Docker 内网私网接口（供 Compose 内 Alertmanager 回调），逐条校验 `status`/`labels`（`service`/`deploy_id`/`version`/`slot`）/`startsAt`/`fingerprint`，快速返回 HTTP `200 OK` + 逐条处置摘要防 Alertmanager 无限重试；
   - `POST /webhook/git` 若在 `config.yaml` / 环境变量中配置了 Webhook Secret，**强制校验 HMAC-SHA256 签名**（恒定时间比对），缺签或错签于入库前同步返回 HTTP `401`/`403` 拒绝；非目标分支返回明确忽略响应（`200`/`202 ignored`，不创建发布单）；对同 `(service, commit_sha)` 或重复投递事件实施短窗幂等去重，防 Webhook 重试引发发布风暴。
3. **CLI 薄客户端隔离红线**：
   - `cmd/deploypulse`（6 子命令：`deploy`、`status`、`history`、`rollback`、`unlock`、`report`）严格限定为控制面 REST API 的纯 HTTP 薄客户端，**严禁直连 `/var/run/docker.sock` 或直写 SQLite 数据库文件**。

### 2.2 构建输入静态白名单与入库前同步拒单不变量

1. **静态白名单声明（SSOT = `config.yaml`）**：
   - 所有可托管服务的注册名称、宿主机源码构建上下文目录（build context）、Dockerfile 相对路径、允许自动触发的 Git 分支白名单、镜像名称前缀、容器资源限额（`--memory` 等）与受控演练参数白名单，**100% 静态声明于受控 `config.yaml`**；
   - 启动加载 `internal/config` 时校验所有声明路径合法且不越界，非法配置直接拒绝启动控制面。
2. **请求参数受限白名单（防路径穿越与命令注入）**：
   - CLI `deploy` 与 `POST /webhook/git` 仅允许传入受限业务标识（已注册 `service` 名、合法字符集约束的 `version`/`commit_sha`、以及针对 `demo-app` 受控演练开关白名单如 `FAULT_MODE` 枚举）；
   - **绝对禁止**接受任何请求动态传入或覆盖宿主机目录路径、Dockerfile 路径、自定义 Docker build 命令、任意容器挂载卷或未在 `config.yaml` 注册的服务名。
3. **入库前同步拒单（零垃圾单，与 [ADR-0006](0006-four-table-minimal-columns-and-409-lock-rejection.md) 100% 统一）**：
   - 以下非法或受限请求必须在写入 `deployments` 表**之前**同步拦截返回确定性 HTTP 状态码与结构化错误原因，**严禁在 `deployments` 中产生任何垃圾记录**：
     - JSON 语法错 / 必填项缺失 / 非法字符或路径注入尝试 / 未知演练开关 → HTTP `400 Bad Request`；
     - 服务名不在 `config.yaml` 白名单 → HTTP `404 Not Found`（或 `400`）；
     - 静态 Token 无效或 Git Webhook HMAC-SHA256 验签失败 → HTTP `401` / `403`；
     - 服务处于熔断 `OPEN` 态的常规发版 → HTTP `423 Locked`（参见 [ADR-0009](0009-circuit-breaker-failure-counting-and-open-boundary.md)）；
     - 服务并发锁冲突 → HTTP `409 Conflict`（参见 [ADR-0006](0006-four-table-minimal-columns-and-409-lock-rejection.md)）。

---

## 三、备选方案与三维权衡表

| 决策维度 | 备选方案 | 改动影响半径 | 潜在失效模式 | 回滚成本 |
| :--- | :--- | :--- | :--- | :--- |
| **控制面鉴权与绑定** | **备选 B**：完全不提供静态 Bearer Token，纯靠 `127.0.0.1` + 内网边界隔离 | 省略约数十行 HTTP 中间件代码 | 若运维在测试环境通过 SSH 隧道或内网网卡将控制面暴露给跳板机，缺乏任何请求级口令防误操作保护 | **低**：静态 Token 为可选开关，未设置即等价于方案 B |
| **构建输入来源** | **备选 B**：允许 CLI `deploy` 动态传入本地目录路径与 Dockerfile 路径覆盖 `config.yaml` | 影响 `internal/api`、`cmd/deploypulse` 与 `internal/deploy` 构建器参数签名 | ① 任意调用方可通过路径穿越（如 `/etc` 或宿主敏感目录）作为 Docker build context 打包窃取文件；② 破坏服务制品与 `config.yaml` 静态配置的可复现性，引入不可审计的临时构建来源 | **高**：一旦在 CLI/API 契约中暴露任意路径入参，后续收口属于破坏性接口变更 |

---

## 四、可证伪验收锚点（直通阶段 3 / 阶段 6 验收测试）

| 锚点 | 目标阶段 | 可机测断言与禁止放水红线 |
| :--- | :--- | :--- |
| **默认监听与可选 Token 门禁测试** | `DP-P4` / `DP-P6` | 默认配置启动 `deploypulsed` 仅监听 `127.0.0.1`；启用静态 Token 后，无头/错 Token 请求 100% 返回 `401` 且 `deployments` 零新增；正确 Token 请求正常通过 |
| **Git Webhook HMAC-SHA256 与分支过滤测试** | `DP-P4` / `DP-P6` | 配置 Secret 后缺签/篡改签名请求返回 `401`/`403` 且 `deployments` 零新增；非白名单分支 Push 返回忽略且零新增；合法签名重复投递同 `(service, commit_sha)` 触发短窗幂等去重不产生重复发布单 |
| **构建参数静态白名单防注入测试（联动 `S11a`）** | `DP-P4` / `DP-P6` | 向 `deploy` 接口传入未注册服务名、含 `../` 路径字符、`version` 含 shell 元字符或试图携带 `context_dir`/`dockerfile` 覆盖字段：100% 在入库前同步返回 `400`/`404`，`SELECT COUNT(*) FROM deployments` 增量严格为 `0` |
| **CLI 薄客户端红线走查** | `DP-P4` / `DP-P6` | `cmd/deploypulse` 导入依赖中严禁出现 `github.com/moby/moby/client`、SQLite 驱动或 `internal/store` |

---

## 五、未实测假设显式声明

- 截至 `2026-11-20`，`internal/api` HTTP 服务、`internal/config` 静态白名单校验与 `cmd/deploypulse` CLI 均尚未编码实现；
- 本 ADR 锁定的网络监听隔离、HMAC-SHA256 恒定时间验签、可选静态 Bearer Token 与构建白名单防注入断言均为**待实测契约红线**，将在 `DP-P4` 与 `DP-P6` 单测及集成测试中机械验证。
