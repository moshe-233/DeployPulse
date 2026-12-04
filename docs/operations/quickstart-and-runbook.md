# DeployPulse 快速上手与单机运维手册

本手册面向单机 Linux（Docker Engine + Docker Compose v2）环境，提供 DeployPulse v1 的标准部署、CLI 操作、端到端复现及典型故障处置指引。接口与配置完整定义以 [config.example.yaml](../../config.example.yaml) 和 [contracts/openapi.json](../../contracts/openapi.json) 为唯一事实源。

---

## 1. 环境前置要求

- **操作系统**：Linux（支持 cgroup v2 与标准 `/proc` 文件系统）
- **Go 工具链**：见 [go.mod](../../go.mod)（已验证 Go 1.27+）
- **容器运行时**：Docker Engine（API 自动协商，已实测 Engine `29.10.1 / API 1.57`）与 Docker Compose v2
- **Python 3.12+**：用于运行配置初始化、压测及契约验证脚本
- **宿主机防火墙放行（仅私有网段）**：Compose 四组件位于自定义桥接网段 `deploypulse-net`（`172.30.0.0/24`），Alertmanager 告警回调与 Prometheus 控制面 `/metrics` 抓取访问宿主机 `172.30.0.1:9081`。若宿主机启用了 `ufw`，需显式放行最小范围：

```bash
sudo ufw allow from 172.30.0.0/24 to 172.30.0.1 port 9081 proto tcp comment 'DeployPulse webhook and metrics'
```

> 演练或下线后可立即撤销该规则：`sudo ufw delete allow from 172.30.0.0/24 to 172.30.0.1 port 9081 proto tcp`。

---

## 2. 一键构建与启动

### 2.1 编译二进制

```bash
make build
# 产出：bin/deploypulsed（宿主机守护进程）、bin/deploypulse（纯 HTTP 薄客户端）、bin/demo-app
```

### 2.2 准备运行目录、Grafana 密钥与引导配置

```bash
mkdir -p /srv/deploypulse/data/secrets
# 写入非空 Grafana 管理员密码（权限 0600，属主匹配 DEPLOYPULSE_GRAFANA_UID）
printf '%s\n' 'replace-with-strong-password' > /srv/deploypulse/data/secrets/grafana_admin_password
chmod 0600 /srv/deploypulse/data/secrets/grafana_admin_password

DEPLOYPULSE_GRAFANA_UID="$(id -u)" \
  python3 deploy/nginx/prepare-runtime.py \
    --project-root "$PWD" \
    --generated-dir /srv/deploypulse/deploy/generated \
    --data-dir /srv/deploypulse/data \
    --secret-file /srv/deploypulse/data/secrets/grafana_admin_password \
    --apply
```

### 2.3 启动四组件监控与反代栈

```bash
DEPLOYPULSE_NGINX_RUNTIME_DIR=/srv/deploypulse/deploy/generated/nginx \
DEPLOYPULSE_TARGETS_DIR=/srv/deploypulse/deploy/generated/targets \
DEPLOYPULSE_GRAFANA_ADMIN_PASSWORD_FILE=/srv/deploypulse/data/secrets/grafana_admin_password \
DEPLOYPULSE_GRAFANA_UID="$(id -u)" \
DEPLOYPULSE_GRAFANA_GID="$(id -g)" \
  docker compose -f deploy/docker-compose.yml up -d
```

检查四组件就绪端点（本地探测建议加 `--noproxy '*'` 避开宿主机代理）：

```bash
curl -fsS --noproxy '*' http://127.0.0.1:8080/readyz
curl -fsS --noproxy '*' http://127.0.0.1:9090/-/ready
curl -fsS --noproxy '*' http://127.0.0.1:9093/-/ready
curl -fsS --noproxy '*' http://127.0.0.1:3000/api/health
```

### 2.4 启动宿主机控制面 `deploypulsed`

复制 [config.example.yaml](../../config.example.yaml) 为本地配置（如 `/etc/deploypulse/config.yaml`），按需调整路径并确保严格满足两条时序不等式（见 [ADR-007](../adr/0007-timing-inequalities-probe-and-zero-502-thresholds.md)）：
- **不等式 A**：`max_request_duration < app_shutdown_timeout < drain_timeout < docker_stop_timeout`
- **不等式 B**：`observe_duration > scrape_interval + eval_interval + alert_for + group_wait + delivery_margin + scrape_interval`

```bash
export DEPLOYPULSE_GIT_SECRET="replace-with-github-webhook-secret"
./bin/deploypulsed --config /etc/deploypulse/config.yaml
```

如需交由 `systemd` 托管，可参考以下最小单元模板：

```ini
[Unit]
Description=DeployPulse Control Plane Daemon
After=network-online.target docker.service
Wants=docker.service

[Service]
Type=simple
User=deploypulse
EnvironmentFile=/etc/deploypulse/env
ExecStart=/usr/local/bin/deploypulsed --config /etc/deploypulse/config.yaml
Restart=on-failure
RestartSec=3s
TimeoutStopSec=30s

[Install]
WantedBy=multi-user.target
```

---

## 3. CLI 日常操作（六大命令）

`bin/deploypulse` 为纯 HTTP 薄客户端（零 Docker SDK / SQLite 传递依赖）。全局参数：`--endpoint`（默认 `http://127.0.0.1:9080`）、`--token-env`、`--timeout`（默认 `10s`）、`--json`。

```bash
# 1. 触发部署（返回 HTTP 202 Accepted 表示已受理，不代表已发布成功）
./bin/deploypulse deploy demo --version v1.0.0 [--fault-mode none|probe_fail|slow|error_5xx|oom]

# 2. 查看服务当前状态、稳定基线、活动槽位、锁与告警提示
./bin/deploypulse status demo

# 3. 分页查看部署历史
./bin/deploypulse history demo --limit 20 [--before <deploy_id>]

# 4. 手动回滚至上一个不同摘要的 SUCCEEDED 稳定版本（熔断 OPEN 下亦允许，且保留 OPEN）
./bin/deploypulse rollback demo

# 5. 人工解除熔断（仅当服务锁空闲时允许；清零连续失败计数与 circuit_opened_at）
./bin/deploypulse unlock demo

# 6. 查看指定部署的持久化故障报告（默认 Markdown，支持 --format json 或全局 --json）
./bin/deploypulse report <deploy_id> [--format json|markdown]
```

---

## 4. 一键验证与实栈演练复现

```bash
# 静态检查、构建、薄客户端边界、竞态单测、门禁钩子、基础设施自测与契约校验（无 Docker 依赖）
make verify-local

# 真实 Docker Engine SDK 集成测试与多阶段 demo-app 镜像体积/摘要校验
make docker-integration image-verify

# 主实栈端到端演练（S1 零 502 压测、Grafana 实时查询、S2~S5a、S9b/d/e、S10d、S11a、/metrics、C01~C08）
make drill

# 剩余 18 场景全量实栈矩阵演练（支持 --group g1|g2|g3|g4|all）
make drill-matrix
```

---

## 5. 常见排障与运维处置

### 5.1 Alertmanager 回调或 Prometheus 抓取 `172.30.0.1:9081` 超时
- **根因**：宿主机防火墙（如 `ufw`）默认拦截 `deploypulse-net`（`172.30.0.0/24`）访问宿主机网桥 IP。
- **处置**：按第 1 节放行最小 CIDR + 端口规则；注意宿主机本机直接请求 `172.30.0.1:9081/metrics` 被 `allowed_cidrs` 拒绝返回 `403` 属于预期安全边界。

### 5.2 本地 CLI / 脚本探测受环境变量 `http_proxy` 干扰
- **现象**：访问 `127.0.0.1:8080` 或 `127.0.0.1:9080` 返回意外 `400/502/503`。
- **处置**：对本地管理面与测试探测使用 `curl --noproxy '*'`，或临时取消代理变量 `unset http_proxy HTTP_PROXY https_proxy HTTPS_PROXY`。

### 5.3 故障报告中 `fd_count` 为 `unavailable`（`permission denied`）
- **原因**：`demo-app` 容器默认以非 root UID `65532` 运行，与宿主机普通用户 UID 不同时，内核拒绝跨 UID 读取 `/proc/<pid>/fd`（`EACCES`）。
- **设计约束**：DeployPulse 严禁将不可读指标伪造为 `0`，会如实记录 `status: "unavailable"` 与真实错误原因，且不会阻塞留证或回滚流程（对应验收场景 `S8a`）。

### 5.4 `status` 提示 `drain_timeout_in_flight` 与残留旧槽位容器（`S6`）
- **现象**：旧槽位存在超过 `drain_timeout`（如 `15s`）的在途长请求，新槽位已切流生效，但控制面拒绝 `SIGKILL` 旧容器，将本次发布置为 `FAILED(drain_timeout_in_flight)` 并释放锁；新发版会因目标旧槽仍被占用返回 `409 slot_occupied`。
- **处置**：确认旧容器在途请求自然完成后，按部署标签安全停止并移除旧槽位容器，随后重新发布或手动回滚即可恢复常规观察保护。

### 5.5 服务进入熔断 `OPEN`（部署返回 `423 Locked`）
- **原因**：连续有效故障达到 `failure_threshold`、自动回滚失败、无可用稳定基线/镜像或双槽同时失活重启。DeployPulse 不设自动定时半开（`S9e`）。
- **处置**：通过 `deploypulse report <deploy_id>` 排查根因；如需切回旧稳定版本，可在 `OPEN` 状态下直接执行 `deploypulse rollback <service>`；确认问题修复后执行 `deploypulse unlock <service>` 解除熔断。
