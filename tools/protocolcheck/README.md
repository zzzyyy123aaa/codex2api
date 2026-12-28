# B1–B2 离线协议验证

[逐例差异](REPORT.md) · [正式范围](../../docs/DEVELOPMENT_PLAN.md#protocol-review) · [运行记录](../../docs/DEVELOPMENT_PROGRESS.md#protocol-b12)

## 如何复跑

从业务仓库根目录运行。使用 Go 1.26.12，事先准备好本地依赖缓存。对照运行需要仓库外可信、固定在 [6a39352e](https://github.com/QuantumNous/new-api/tree/6a39352e3877376fc2b833503d34a0217c18b3e4) 的 New API 源码，`relaykit` 子树须干净。`NEW_API_ROOT` 和 `RELAY_MODCACHE` 分别指其绝对路径和已填充的 Go 模块缓存。共用默认缓存时可省略 `-relay-cache`。下例为 POSIX shell。

```sh
export GOWORK=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off
go -C tools/protocolcheck test -mod=readonly -count=1 ./...
go -C tools/protocolcheck run -mod=readonly . -reference "$NEW_API_ROOT" -relay-cache "$RELAY_MODCACHE"
go test -mod=readonly -count=1 -run '^TestProvider(ProtocolMatrix|Bridge|Output)' ./auth ./proxy
```

本目录是独立的标准库模块，根模块的 `go test ./...` 不会自动进入。第一条测试还会运行本地 44 例，无需外部源码。第二条对同一份序列化输入分别启动两个 Go 测试进程，用 `-overlay` 挂载[本地探针](probes/local_test.go.txt)和[对照探针](probes/relay_test.go.txt)，不修改两边依赖或源码。探针使用临时合成数据，禁用模块下载。只对可信源码运行测试，进程隔离不构成操作系统沙箱。第三条覆盖业务路径和六行矩阵。

双端运行会检查提交、子树、用例顺序、本地期望和报告内容。出现差异时返回非零，先检查输出。确认确需更新基线后，才在第二条命令末尾追加 `-write`，随后去掉该参数复跑。单端模式及本地违约均不能更新报告。改动输入或契约时同步更新 [cases.go](cases.go) 的样本版本。报告摘要覆盖输入，期望与注释不发给转换器。

## B1 如何判读

每方向各 11 个请求、5 个 JSON 回包、6 个 SSE 序列。请求走本地 `providerPayload` 和对照端单跳转换。Chat → Responses 目标允许推理和串行工具，反向目标只允许串行工具。回包在相反的下游协议中检查，每例独立建流。不同实现的资源授权策略有差别。比较器检查目标结构、角色和顺序、工具参数与身份、终态、拒绝、用量等[指定字段](semantic.go)，不会证明任意消息都能无损互转。

- 22 个请求中，4 个双端通过且所查语义一致，4 个双端拒绝。另 3 个在指令合并、空 assistant 消息、推理摘要默认值上有差别。其余 11 个仅本地拒绝，涵盖重复键、调用配对与 ID 重用、模型能力、父引用和控制项。对照端能编码某字段不代表目标有权限使用。
- 20 个完整输出均有目标用量字段差异。输入推理数为 20，Chat → Responses 的对照结果在 `usage.output_tokens_details.reasoning_tokens` 缺项，仍可在 `completion_tokens_details` 看到原值。反向 `usage.completion_tokens_details.reasoning_tokens` 为 0，原值留在 `billing_usage.openai_usage`。报告中 `?` 表示缺失。4 个拒绝样本还缺少独立的拒绝字段。禁止用转换后的补值替代计量证据。
- 另外 2 个提前 EOF 样本中，对照端的流收尾函数产生 `stop`。本地返回失败，已写出部分内容时停止，禁止重放。保留本地转换器与原生路径，没有启用新协议或引入对照端业务依赖。

复核时保留 b1.1 的 44 份原始输入。`TestProjectionRejectsHiddenProtocolChanges` 独立注入畸形输出，覆盖目标端重复键、额外选择项、错误索引、终态后的正文、相互冲突的用量和错误的流结束标记。Chat 的独立尾帧可在 finish_reason 后报告用量。只有本地 Chat SSE 成功输出要求最后且唯一的 `[DONE]`，中断流不得有该标记。RelayKit 只返回转换对象，不检查它是否生成传输层标记。两个 EOF 例的对照结果还补入总量 0，该值没有计量证明力。

业务侧 `TestProviderBridgeHistoryAndControls` 单独检查同一条助手消息里同时存在文本数组和工具调用时的内容与顺序、图像 detail、采样小数精度和默认串行约束。上述附加回归不计入 44 例差异表。

## B2 六渠道矩阵

以下均为本地测试约束。每行使用资源版本 2、路由版本 1，别名为 `provider/auto/<平台>-display`，下游 Responses 分别请求 JSON 和 SSE。授权模型须与实发目标一致，上游统一模拟返回 `reported`，下游恢复展示别名。版本号属于测试资源及路由，真实云端版本和模型能力待核实。

| 资源与地域 | 授权目标与本地出口 | 允许的合成行为 | 明确拒绝或隔离 | 待核实 |
|---|---|---|---|---|
| codex / subscription / global | mini · Codex `/backend-api/codex/responses` | 工作区绑定，原生 SSE 或聚合 | 无窗口映射不推断额度主体，通用入口不开放 WS、Compact | 实际窗口、重放资格和上限执行 |
| kilo / pass / global | compat-mini · Chat `/api/v1/chat/completions` | 已核实权益，串行工具，尾帧用量，个人与组织钱包隔离 | 换钥清除权益，未核实不可进订阅池，过期批次不记账，credits 不混入 USD | 权益证明、真实批次和到期规则 |
| openai / api / global | compat-mini · Responses `/v1/responses` | 项目归属，输入缓存与输出推理子项，合成 USD | 不带订阅工作区或转发请求方项目头，推理不重复计费 | 官方项目归属和真实费率 |
| deepseek / api / cn | compat-mini-2026 · Responses `/responses` | 保留模型后缀、high 和路径 | 缓存别名未核实保持 missing，拒绝记价，不补 v1 | 实际路径、推理档与缓存字段 |
| bailian / payg / cn-beijing | compat-mini · Responses `/compatible-mode/v1/responses` | 绑定工作空间，按 Accept 请求流式，合成 CNY | 拒绝原地改绑，不透传用户提供的工作空间和 SSE 头 | 按端点确认 X-DashScope-SSE 及工作空间要求 |
| ark / payg / cn-beijing | ep-fixture-v3 · Responses `/api/v3/responses` | 保留接入点，回包及价卡独立核验，合成 CNY | 不拿别名、接入点或未证实的回包作为计价授权 | 真实接入点、模型映射和账单 |

[目录测试](../../auth/provider_matrix_test.go)逐行拒绝未审核的产品、地域、协议、模型、额外操作和推断并行能力。未包含 Coding Plan。[处理器测试](../../proxy/provider_matrix_test.go)每行验证串行工具定义、调用和结果、上限、终态、凭据头及 SQLite 回读。每行的跨请求父引用、并行、孤立结果均为 400，资源过期为 403。Kilo 换钥并更新路由后仍无权益为 429。共 12 次模拟发送、25 次发送前拒绝，另有一次百炼存储层换绑拒绝。所有拒绝均不新增发送。

模拟价卡只在测试显式补齐结算证据后才可记账。合成用量为输入 1000、其中缓存 800、输出 100、其中推理 30。每笔为 5600 个对应单位的百万分之一，Kilo 两笔使用不同批次与到期日。Codex 和 DeepSeek 不生成价格行。未使用真实账号、网络上游或付费回退。原生 OAuth、WS 跨轮与个人授权另见进度记录。新增实发路径仍须逐行通过 F1 并单独获得授权。
