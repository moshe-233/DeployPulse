# 阶段二契约候选审查说明

此文件记录候选设计审查依据与限制，不维护阶段交付进度。阶段二官方状态仍由 `docs/spec/stage2-architecture-and-contracts.md:87` 唯一维护。

初次 builder 检查与整分支审查均为独立只读审查，未由审查者修改工作树。整分支审查覆盖最初基线 `84b961e` 后的候选契约、DDL、Schema、验证器、测试和人工裁决项。

## 已纳入的审查修正

- **报告输入完整性**：Evidence 显式携带原事件、phase、traffic/P99、Inspect/Logs/cgroup 的可用性和错误原因。延迟告警的 start/received 时间保持区分，不能隐式采集当前状态代替原证据；JSON 是双格式恢复的规范源。
- **S6 事故时间锚点**：T8 排空失败但新槽已接流时，原子保存 confirmed-traffic switched_at，同时 observation_deadline=NULL；重启后可以过滤旧事件并记录 unobserved_active 事故，不进入 T10。真实 SQL 测试同时覆盖允许该 S6 组合和拒绝 NULL 原因绕过。
- **先冻结再 Inspect**：输入 Docker source 只是来源提示，不是已证实 OOM。廉价鉴权/身份过滤后立即冻结，再进行实时 Inspect、Logs、cgroup 与最终分类。慢 Inspect 时缓冲不能继续覆盖事故前帧；该运行期断言已写入 S5a 验证设计，尚未执行。
- **内存限额证据**：Snapshot 与严格报告 Schema 包含实际 cgroup memory.max，分别表示有限字节数、literal max 无限及 unavailable。不得拿配置值替代读取结果。
- **并发与入口**：Nginx 全量配置使用跨服务单写会话，恢复不能覆盖其他服务的新版本；`/metrics` 使用 Docker 私网监听器，避免 Compose 无法访问回环管理地址。

这些修正没有弱化存量断言。新增约束检查曾明确触发失败，包括缺少 memory.max 未被拒绝、S6 无观察窗时间组合被旧 DDL 拒绝、NULL reason 绕过 SQL CHECK，以及 metrics 错用回环地址；修正后重跑全部适用检查。缺少新产物导致的 FileNotFoundError 单独记录为产物未交付，不算业务功能的有效红灯。

## 保留的轻微问题

`scripts/validate_contracts.py` 的离线 duration normalization 遍历所有字符串，因此一个本应合法的非时间名称（例如 Docker network=`0s`）会被当成零时长误拒绝。仓内默认配置不受影响。正式配置加载器尚未实现；实现时应按 config Schema 的 duration 字段上下文解析。本轮按比例审查将此作者工具问题保留给人工确认，不隐瞒为已覆盖边界。

## 人工边界与未作结论的事项

- D01～D09 均在 `decisions.json` 保持 pending_human：特别是 SDK/驱动实际兼容、S6 网关期限冲突、待实现测试策略和 Accepted ADR 的语义冲突，不能由候选设计自证批准。
- 自动回滚失败计数与意外 exit0 的范围继续等待人工统一；没有静默修改现行 Accepted ADR。S10c 的重启确认时间与完整观察窗按 ADR-012 保留。
- 全局无 Swap 是本候选配置规则，已在 D05 披露为可裁决范围；现有要求只明确 S5a 的32MiB无Swap演练。
- 本机 Python SQLite 实测并不证明任一 Go 驱动；Schema/接口通过并不证明 SDK、事务时延、文件崩溃耐久、HTTP/Webhook、Nginx/Grafana 或 S1～S13 通过。没有新增伪实现、失败测试跳过或 acceptance_pending 标签。

## Modified Assertions

未修改、删除或弱化基线中的存量测试断言。所有新增回归与契约消费者测试随本候选新增。人工若改变 Accepted 需求，未来修改断言仍须在对应提交单列 Modified Assertions。
