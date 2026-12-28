# F1 多渠道协议离线验收

[阶段六联合验收](DEVELOPMENT_PLAN.md#release-work) · [v1 机读矩阵](../proxy/testdata/provider_acceptance/v1.json) · [B1 独立对照报告](../tools/protocolcheck/REPORT.md)

## 如何判定

v1 的范围限定为 `offline_provider_sim`。请求进入本地 Gin 处理器，使用临时 SQLite 与内存缓存。只有测试能注入模拟传输。矩阵中的地址用于比较最终请求的去向，测试不访问外网。移除模拟传输后，全部 12 个手动和自动别名都应返回 `409 provider_preview_only`。不应把此项计为真实上游可用。

表中 `mini` 及 B2 的模型名均为自有样本。六行共同验证手动与自动选路、Responses JSON 与 SSE、Chat JSON、串行函数调用和用量投影。Chat 请求转入 Responses 时，上游采用流式传输，下游可以聚合成 JSON。矩阵逐行记录地域、产品、协议、完整目标地址、计量单位与缓存证据状态。

| 模拟渠道 | 手动别名 | 上游协议 | 预算和计价边界 |
|---|---|---|---|
| Codex 订阅 | `provider/codex/mini` | Codex Responses | 独立映射主体后预留 5h 和周窗口。未映射不推断价格 |
| OpenAI API | `provider/openai/mini` | Responses | USD |
| DeepSeek 国内 API | `provider/deepseek/mini` | Responses | CNY。示例缓存别名未经验证，保持 missing，禁止据此计价 |
| 百炼按量 | `provider/bailian/payg/mini` | Responses | CNY。工作区不可原地改绑 |
| 火山方舟按量 | `provider/ark/payg/mini` | Responses | CNY。B2 另验部署 ID 与展示别名分离 |
| Kilo Pass | `provider/kilo/mini` | Chat Completions | 已核实权益的积分批次。余额未知不得发送，禁止折算为美元 |

以下命令从业务仓库根目录运行。报告应保存 Go 版本、源代码版本及工作区差异摘要、矩阵版本和逐测试结论。失败或跳过均需单独追踪，不能只按命令退出码放行。

```sh
go test -mod=readonly -count=1 -timeout 12m -v -run '^TestProviderAcceptance' ./proxy
go test -mod=readonly -count=1 -timeout 12m -v -run '^(TestProvider|TestQuotaUsage|TestQuotaShadowPricedLedger|TestPersonalResponses)' ./auth ./proxy
go test -mod=readonly -race -count=1 -timeout 12m -run '^(TestProvider|TestQuotaUsage|TestPersonalResponses)' ./proxy
```

## 证据与门槛

| 测试 | 核对项 | 通过门槛 |
|---|---|---|
| [TestProviderAcceptanceContract](../proxy/provider_acceptance_test.go) | v1 与 B2 目录、能力、拒绝项、未验证项、默认预览 | 6 个唯一平台，12 次预览，任何缺行或能力漂移即失败 |
| [TestProviderAcceptanceManual](../proxy/provider_acceptance_test.go) | D09 网关侧。同一测试 Key 逐别名发起三种独立 HTTP 会话，比较目的地、账号、工作区、角色、工具、输出上限、流式终态和数据库原始用量 | 每行 3/3 命中，18 个独立逻辑 ID，观察队列失败和丢弃均为 0。每行另验错误 Key、未知别名、固定号冲突、父响应、私有文件、并行工具和撤权，42 次拒绝均无发送 |
| [TestProviderAcceptanceAutomatic](../proxy/provider_acceptance_automatic_test.go) | D10 网关侧。订阅单窗耗尽、订阅优先、冷却、跨平台开关、付费开关、缺价格、未知钱包、撤权、手动切回 | 已选订阅被窗口拦截时返回 429，不在本次尝试改付费。跨平台与付费须分别授权。每次模拟写具有唯一 sending 许可，目标、原币或批次、价格与路由版本可追溯，活动归零，未确认消耗保留 |
| [TestProviderAcceptanceContinuation](../proxy/provider_acceptance_continuation_test.go) | D11、D04 与 D06 的可模拟部分。交替使用 Responses 和 Chat 桥接，逐轮回填上轮公开调用与结果。另给两个协议各配置同平台备选，再于首段输出后截断 SSE | 5 轮历史逐项一致，每轮恰好一个新调用。两条故障流各一次发送、一次失败终态、一次 interrupted 记录，无成功终态或重放 |
| [TestProviderProtocolMatrix](../proxy/provider_matrix_test.go) 与 [计量字段样本](../proxy/provider_usage_test.go) | 六类自动别名的 JSON/SSE、模型版本、字段来源、快照和增量、独立账单确认 | v1 输入 1000、缓存 800、输出 100、其中推理 30、总量 1100。缓存示例按平台验证。仅对可核价样本在另行确认后记录 5600 个合成微单位，禁止重复加收推理或计入错误账本 |

B1 已存档的 44 组样本包含 36 组差异，逐项解释见[对照报告](../tools/protocolcheck/REPORT.md)。独立模块的复核方法见[运行说明](../tools/protocolcheck/README.md)。F1 不引入该模块或它的外部依赖，也不把旧报告算作本轮重跑。

## 放行边界

- [O05 个人注册的模型、权限和断流](../proxy/personal_responses_test.go)有独立测试。O01–O04 的注册、移交、刷新与密文隔离另按计划留证。这里的 Codex 样本走旧账号路径，不代表个人注册登录成功。
- D01–D11 的真实官方客户端、模型目录识别、浏览器、SSH、真实供应商权益与账单均须独立取证。以上网关夹具无法证明客户端识别别名、真实工具执行或上游执行了计费上限。
- 错误身份、凭据外泄、未经授权的付费、丢失用量或已提交重放任一出现，停止相关新增路径。先停付费与跨平台，再撤销关联别名，排空在途，保留未决账目并对账。禁止以清空账本或恢复旧余额处理未知发送。
