# Codex2API 多渠道网关与订阅账号池开发计划

**状态**　共六阶段 38 项。第一阶段 1.1–1.8 的审查结果已由用户确认。[1.8 个人自托管 OAuth](#oauth-self-hosted) 有独立的[运行说明](PERSONAL_OAUTH.md)，尚未做真实账号验收。第二阶段 2.1–2.7 已在本地实现，见[影子观测记录](DEVELOPMENT_PROGRESS.md#stage-2)。[A1–A4 补强和独立复核](DEVELOPMENT_PROGRESS.md#usage-a14) 的审查结果已由用户确认。[B1–B2](DEVELOPMENT_PROGRESS.md#protocol-b12-review) 的审查结果已由用户确认。第三阶段 3.1–3.6 已完成[本地开发](DEVELOPMENT_PROGRESS.md#stage-3)和[独立审查及修复](DEVELOPMENT_PROGRESS.md#stage-3-review)，审查结果已确认。[第四阶段 D1](DEVELOPMENT_PROGRESS.md#stage-4) 已完成[独立审查与修复](DEVELOPMENT_PROGRESS.md#stage-4-review)，用户已确认。[第五阶段 5.1–5.6](DEVELOPMENT_PROGRESS.md#stage-5) 已完成[独立审查与修复](DEVELOPMENT_PROGRESS.md#stage-5-review)，用户已确认。第六阶段 F1–F2 已进入[离线综合验证](DEVELOPMENT_PROGRESS.md#stage-6)，[灰度与回滚手册](QUOTA_ROLLOUT.md)已建立。未放行实际灰度。各项新能力默认关闭。勾选任务前须提供对应测试记录和提交号。

| 依据 | 本计划采用的版本或范围 |
|---|---|
| 业务源码 | [main · c5f0b276429130f336ab5c5765594893a8ef94ba](https://github.com/james-6-23/codex2api/tree/c5f0b276429130f336ab5c5765594893a8ef94ba)，与设计基线相差 0 个提交 |
| 方案 | [zhongzhuanfangan · f7d2ec3](https://github.com/zzzyyy123aaa/zhongzhuanfangan/tree/f7d2ec3811ac9695d7662e9361d7f8c9f65bf53c)，01–04 为现状，05–07 为设计，simulations 为离线参照 |
| 范围 | 1.1–1.6 限原生 Codex。1.7 覆盖六类渠道。1.8 为个人订阅新增隔离的授权方式。原双窗公式只用于已确认的双窗额度主体，Spark 等独立额度族分账 |
| 验收口径 | 下文数值中，回放数据是固定夹具的基线，其余时间、误差和性能阈值是建议的工程验收值，需在试点前冻结测试环境与参数。均不构成真实订阅吞吐承诺 |

<a id="new-api-roadmap"></a>

## 2026-12-26 重排后的实施顺序

**A1–A4 和 B1–B2 审查均已确认。** 见 [A1–A4 证据](DEVELOPMENT_PROGRESS.md#usage-a14) 和 [B1–B2 证据](DEVELOPMENT_PROGRESS.md#protocol-b12-review)。真实渠道、自动付费和生产强制模式继续关闭。保留六阶段 38 项及原编号，沿用「newAPI」对话最后的 A1–F2 工作包名称。下表是原任务的拆分，单独方案附件中的批次字母不作为任务编号。C1–C5 和 D1 审查已确认，E1–E5 审查已确认，F1–F2 已开展模拟、回退和证据核验。

| 顺序与优先级 | 原任务 | 下一次可评审的产物 | 通过条件 |
|---|---|---|---|
| [A1–A4 计量复核](#usage-review) · P0 | 2.1–2.7，重点 2.4–2.7 | 旧行为复现、原生用量证据、双库兼容、可信计价及第二阶段审查记录 | 缺失、非法、冲突不再被误计为已知零。原阶段回归无退化 |
| [B1–B2 协议对照](#protocol-review) · P1，复核已确认 | 1.7 兼容补充、6.2 | [44 例双向差异表](../tools/protocolcheck/REPORT.md)、[复跑与六渠道矩阵](../tools/protocolcheck/README.md) | 新转换路径启用前关键语义无未解释差异。继续用本地转换器时无须等待外部库引入 |
| [C1–C5 统一准入](#admission-work) · P0，已复核待确认 | 3.1–3.6 | 同步许可、定点预算、全部发送路径、统一重试及决策事件 | 参见[实施与验证](DEVELOPMENT_PROGRESS.md#stage-3)、[审查及 Linux 回归](DEVELOPMENT_PROGRESS.md#stage-3-review)。先用模拟传输验证，未获准写入、重复结算、未知退款均为 0 |
| [D1 需求与缓存收益](#forecast-work) · P1 | 4.1–4.5 | 168 小时预测、计划回放及亲和收益对照 | 使用 C 的真实发送计数，原三组基线逐点一致，预测绕过预算 0 次 |
| [E1–E5 资源与决策后台](#admin-work) · P1 | 5.1–5.6 | 先查资源和原因，再预览，最后编辑授权与价卡 | 预览业务写入 0 次，配置同版竞争仅一人成功，三实例版本可核验 |
| [F1–F2 联合验证](#release-work) · P0 | 6.1–6.6 | 协议、准入、故障、迁移、桌面端与回滚证据 | 所有适用门槛通过，模拟、实机和真实账单证据分列。发布须另行批准 |

**架构取舍。** Codex2API 统一负责授权、路由、上游发送、重试和资源账本。保留现有账号池、OAuth、健康、WS、会话、双窗配速和滚动规划设计。New API 只作源码和离线行为参考，不新增前置代理、第二次扣费或第二层重试。独立管理中心继续负责用户、设备、套餐和 Key 分发。本期不纳入 Coding Plan、充值商城、动态插件或任意上游改写。

**复用边界。** 对照 [New API 固定快照 6a39352e](https://github.com/QuantumNous/new-api/tree/6a39352e3877376fc2b833503d34a0217c18b3e4)。RelayKit 的 dto、relayconvert 只在独立测试模块中对照，match 仅评估后台规则预检。TokenKit 可作输入估算误差基线。独立适配用量、错误、渠道和决策逻辑，保留本地定点价卡与共享预算。生产依赖保持不变。若以后提议引入库或源码，另交固定版本、依赖图、性能、协议差异和许可审查记录，核对根目录 LICENSE、NOTICE 及各子模块说明。禁止把本机路径写进业务 `go.mod`。

**区分开发与发布。** 下表的阶段条件用于隔离开发的自动化验收。真实授权资格、完整适用周期、真实账单及桌面端兼容性属于相应能力的发布条件。只有明确授权才能开展实测，不用试点数据要求阻塞模拟开发。

## 实施顺序与共用约束

| 阶段 | 依赖 | 可交付成果 | 进入下一阶段的条件 |
|---|---|---|---|
| 1 刷新、路由与授权 | 当前基线 | 1.1–1.6 刷新合并，1.7 六类渠道路由，1.8 个人自托管多账号 OAuth | 原生刷新、渠道矩阵及 O01–O05 全部通过，存量账号兼容 |
| 2 用量与成本 | 1.7 路由快照与 1.8 注册身份 | 分窗、钱包与按量成本观测、影子对账 | A1–A4 通过，重复注册不增加额度，窗口与费用可解释 |
| 3 多预算准入 | 2 的可信快照与报价 | 可选 quota_paced、共享账本与统一发送检查 | 最后一份预算竞争、个人授权撤销及发送路径通过 |
| 4 滚动规划 | 3 的纯计算与真实到达统计 | 168 小时预测、跨渠道智能排序 | 未授权及重复容量为零，固定回放与故障回退通过 |
| 5 管理后台 | 1–4 的配置和指标契约 | 个人账号选择和退出、配置、可视化与跨实例同步 | 配置一致性、凭据隔离和权限测试通过 |
| 6 验证上线 | 1–5 | 回归报告、自托管与桌面端专项、灰度和回滚手册 | 分批审核，任何硬约束失败即停止扩量 |

### 统一请求语义

文中标注“新增”或“拟新增”的文件及其函数是计划接口。阶段一至四通过内部注入和测试夹具验收，阶段五完成设置校验前不得仅凭模式字符串启用强制路径。阶段二创建请求观测入口，阶段四在原入口上补充分桶与预测，避免重复埋点。

1. 在请求通过调用方鉴权、模型与路由校验后，首次进入选号前记录一次有效到达。沿用服务端逻辑请求 ID，不直接信任客户端提供的去重键。排队超时也计需求。WS 每个独立推理回合单独识别。
2. 第二阶段在发送点登记 `attempt_id`。第三阶段强制路径在预留前分配唯一 `attempt_id`，沿用至结算和覆盖。预留未写不计实发，写入结果不明单列。每次应用层推理发送使用独立 ID，记录 `logical_request_id`、尝试序号、路由与结果。内部重放、换号、工具后续推理不重复计用户到达。OAuth、用量探针和保活帧单独统计。核查传输层自动重试和重定向，对无法单独计量的非幂等重发禁用自动重发或保持结果未知。
3. 旧账号行 ID 与个人授权注册 ID 分开路由，凭据代次用于鉴权，`quota_subject_id` 用于订阅计量，窗口代次用于结算。重复导入的同一订阅共享账本。凭据换代、进程重启、主机移交、策略切换均不得补发预算。
4. 调用方模型周计次沿用 `proxy/apikey_model_requests.go` 的 `ConsumeAPIKeyModelRequestQuota` 和 `database/api_key_model_request_limits.go` 的 `ConsumeAPIKeyModelRequest`，同一请求同一规则计一次。金额日志仍按原费用语义处理，单独检查重试标志、唯一费用事件与账单对账。禁止把异步用量日志当成实时准入依据。
5. 所有新能力默认关闭。各阶段先提供可注入策略、时钟与测试开关，再由阶段五接入管理端。保留 legacy、shadow、indexed 引擎和原四种模式。shadow 比较、监控查询、预测回放均不得占槽、扣款或推进真实轮询游标。
6. 数据库变更使用 `database/postgres.go` 的 `migrate` 与 `database/sqlite.go` 的 `migrateSQLite`，逐阶段追加幂等建表、索引与兼容默认值。双库均测试空库、旧库升级、重复启动。PostgreSQL 承担多实例强一致准入，SQLite 限单实例写事务。回退保留数据，禁止直接删表或清空未决记录。

## 第一阶段　Token 并发刷新、多渠道接入与个人自托管授权

**1.1–1.6 目标与边界**　合并同一账号同一旧凭据的换发，等待者独立取消，避免迟到 401 处罚新凭据。首批仅覆盖原生 OAuth 的 Responses 和 Chat 普通 HTTP，以及尚未提交下游的流式 HTTP 明确过期响应。预检、401 重放设独立开关。

### 开发任务与算法

- [ ] **1.1 建立失败用例与快照。** 在 `proxy/handler.go` 的 `Responses`、`ChatCompletions` 和 `proxy/executor.go` 的 `ExecuteRequest` 之间传递请求状态。新增 `auth/codex_refresh_wait.go`，一次读锁取得账号、代次、AT/RT 摘要、主体、有效工作区、到期时间。实际 Bearer 仅随本次构造传递。检查自定义头后的最终身份，身份不明禁止重放。将捕获旧 AT 的 send 闭包改为接收显式快照，每次重建请求和 body reader。
- [ ] **1.2 合并并发布。** 新增 `WaitForFreshCodex`，以账号 ID、旧代次、旧 AT 摘要作为进程内 singleflight 键，使用 DoChan。先复核内存，再由唯一执行者进入 `auth/codex_refresh.go` 的 `refreshCodexAccount`，通过 `auth/oauth_refresh_lock.go` 的 `acquireOAuthRefreshLease` 取得 RT 租约后重读数据库。若同身份已有可用且不同的新 AT，直接发布。仅版本增长、AT 未变不算恢复。RT 已变则重新核验，禁止持旧锁消费新 RT。
- [ ] **1.3 复用现有事务。** 保留 `database/codex_refresh.go` 的 `BeginCodexRefresh`、`FinishCodexRefresh`、`FailCodexRefresh` 和新 RT 加锁逻辑。换发前校验取消，进入轮换后沿用 CriticalContext。先提交、重载并经 `publishCodexRefresh` 发布，再唤醒。保存失败只重试落库。使 `auth/store.go` 的 `RefreshSingle`、`triggerLazyRefreshAsync`、后台续期共享条件刷新核心，避免递归取锁。普通缓存命中不能满足“已拒绝 AT 必须更换”的等待者。
- [ ] **1.4 前台等待。** 后台提前量保留 5 分钟，前台预检安全余量初值 30 秒。将明确被拒的旧代次标记为待换发。等待时间取客户端、首字、总重试剩余预算与 10 秒的最小值。由 Store 生命周期托管共享任务，首个请求取消不取消其他等待者。已占本地账号与 scope 槽位者短等待期间只持有一份，未占槽者唤醒后重新准入。禁止持调度锁、账号锁或数据库长事务等待。
- [ ] **1.5 有限重放。** 新增 `proxy/codex_auth_retry.go`，在 `ReportRequestFailure`、解绑、排除、`applyCooldownForModel`、自动清理及最终计费前拦截。仅接受允许列表内的 AT 过期信号，或已过期且无相反证据的 401。有限读取并还原非目标错误体。每逻辑请求每账号最多一次恢复机会，包含预检换发。保留原代理、会话、请求 ID 与总截止时间，复核最新身份、权限、禁用、冷却及额度。第二次仍 401 时按新代次原子处罚一次，429 回原分类，普通换号预算单独计算。
- [ ] **1.6 补入口。** 处理索引直达、惰性扫描、仅 RT 冷启动、已有会话与 `auth/external_dispatch.go` 的 `AcquirePinnedAccount`。缺 AT 时先在锁外预热合格候选，再按剩余时间重选。固定号仅等待原目标。阶段三接入后，旧尝试先结算，刷新期间不新增推理预算，新发送必须重新预留。

### 数据库、并发与风险

新增 `database/codex_refresh_outcomes.go` 和 `codex_refresh_outcomes` 表。按账号、凭据代次、受保护的 AT 标识和轮次唯一，保存刷新操作 ID、失败类别、可重试时间、处罚事件 ID 和处理时间。对同 RT 关联行在明确失败事务内一起写入，锁后检查未到期结果。临时失败退避到期允许新轮次，永久失败沿用既有冷却，未知结果继续保留原 RT 保护记录。处罚和管理员换凭据通过相同版本条件互斥，恢复或换代后关闭旧事件。日志和指标禁含 Token、摘要及正文。

共享 Redis 租约不可用时停止跨实例换发。网络请求与数据库无法实现端到端恰好一次，禁止对未知结果重复消费旧 RT。仅 AT 账号只复用已验证的新值，Session-only 保留原流程。排除 missing_scope、撤销、停用、普通未知 401、403、429、Agent Identity、已提交 SSE、可能执行过的工具和不确定传输。WS 与 Compact 本阶段保持原重试规则。原有授权恢复仍经 `probeCodexAuthorization` 验证。

### 测试与验收

扩展 `auth/codex_refresh_test.go`，新增 `proxy/codex_auth_retry_test.go` 和数据库结果测试。用 httptest、屏障和可控时钟协调 20 个独立请求，关闭普通换号、固定 OAuth 首次返回，禁用 Session 回退。

| 场景 | OAuth 请求数 | 旧 AT / 新 AT 推理次数 | 其他断言 |
|---|---:|---:|---|
| 发送前已过期 | 1 | 0 / 20 | 每请求收到自己的结果 |
| 全部收到明确过期，含一个迟到 401 | 1 | 20 / 20 | 旧代次处罚 0 次 |
| 首个发起者在旧请求发出后取消 | 1 | 20 / 19 | 取消者重发 0 次 |
| 明确永久失败 | 1 | 20 / 0 | 同轮账号处置 1 次 |
| 重放仍被拒绝 | 1 | 20 / 20 | 新代次处罚 1 次，无第三次发送 |

双 Store、独立 Redis 客户端、共享 PostgreSQL 重复以上并发场景 100 轮。补测 RT 不变、管理员替换、缓存发布失败、提交回执丢失、重启、等待超时、已提交流。要求错误身份发送、重复计次、槽位泄漏均为 0。另测原生旧版 OAuth 内部最多 3 次网络尝试，区分逻辑刷新次数。

### 1.7 多渠道接入与统一路由

- [ ] **1.7 建立渠道目录、协议适配、手动选模和自动候选策略。** 依赖 1.1–1.6 的凭据隔离和重放边界。在既有 Codex 订阅基础上接入五类新渠道。阿里云百炼和火山引擎方舟仅接入按量付费 API。一个下游 Key 可被授权使用多条路由，客户端不接触各平台的上游密钥。本节交付后端契约、适配器和模拟验证。跨渠道自动决策先只记录建议，正式强制准入、智能排序、后台和桌面验收分别在第三至六阶段完成。

**本地实现边界。** 仅在 Store 初始化时读取 `CODEX_PROVIDER_ROUTING=observe`，其他值均关闭。预览请求通过校验后返回 HTTP 409 和 `provider_preview_only`，建议中包含渠道、目标模型、路由及资源版本、决策原因。不会使用真实渠道生成内容，模拟发送依赖包内隔离的测试传输。接入参数、示例和回退操作见[项目上下文](PROJECT_CONTEXT.md#provider-contract)。

#### 资源与接入矩阵

每行单独建档。下列地址是核对路径用的示例，不是自动导入的配置。按实际地域、工作空间、账号权限与模型能力签收。协议兼容不等于具备转发、共享或跨组织使用权益。

| 资源 | 凭据与计量 | 出站策略与首轮验证 |
|---|---|---|
| Codex 订阅 | 1.7 沿用原生 OAuth，按确认的订阅主体管理 5h 和周窗 | 原生账号使用 1.1–1.6 合并刷新。1.8 另行验证个人授权协议。不得跨渠道发送令牌、工作区头或安装标识 |
| Kilo Pass | 使用 Kilo Gateway 凭据，区分个人和组织钱包、赠送与付费额度、到期日和外部充值 | [Gateway](https://kilo.ai/docs/gateway) 的 `https://ai-gateway.kilo.ai/api/v1/chat/completions` 先走 Chat 适配。按[计费说明](https://kilo.ai/docs/gateway/usage-and-billing)核实实际扣款来源。不得假设独立月窗或无限余额。无法保证只扣指定权益时不加入仅订阅自动池，未验证的原生 Responses 能力关闭 |
| OpenAI 官方 API | API Key，按项目预算、实际模型和价格版本记账 | 复用 [OpenAI Responses 中转](API.md#openai-responses-中转账号)，普通 API 身份模式，核验 `https://api.openai.com/v1/responses`。与同品牌订阅分开记账 |
| DeepSeek 国内 API | API Key，按模型、缓存命中、输入及输出计价 | 按[官方 Responses 文档](https://api-docs.deepseek.com/guides/responses_api/)核验 `https://api.deepseek.com` 下的 `/responses`，不可自行假定父响应可存储。缺历史时明确报错，不伪造续链 |
| 阿里云百炼按量 | 普通 API Key，按地域、工作空间、人民币预算与模型计价 | 根据[百炼地域端点](https://help.aliyun.com/zh/model-studio/retrieve-a-response)使用工作空间对应的 `/compatible-mode/v1/responses`，核验创建、流式与工具能力 |
| 火山引擎方舟按量 | 普通 API Key，按地域、项目、接入点或模型 ID 及原币计量 | [方舟 Responses](https://console.volcengine.com/ark/region%3Acn-beijing/docs/create-model-responses-api)使用 `https://ark.cn-beijing.volces.com/api/v3/responses`，保留 v3，禁止追加 v1 |

#### 开发顺序与代码落点

1. **资源登记。** 在 `database/provider_resources.go`、`auth/provider.go` 的 `ProviderProfile` 与 `ValidateResource`。区分平台、产品、地域、凭据引用、计费主体、协议和能力版本。接入 `admin/handler.go` 的 `AddOpenAIResponsesAccount`、`UpdateOpenAIResponsesAccount`、`FetchOpenAIResponsesModels`。无模型发现能力时允许维护静态映射，发现失败保留最后有效版本。管理端密钥只写、回显脱敏，禁止在日志、指标、导出和别名中放密钥。
2. **协议和地址。** 在 `auth/store.go` 的 `NormalizeOpenAIResponsesBaseURL`、`OpenAIResponsesEndpoint` 旁新增按资源和操作解析路径的 `ResolveProviderEndpoint`。旧中转保留现有 v1 规则。新增 `proxy/provider_adapter.go` 的 `Capabilities`、`BuildRequest`、`ReadEvent`、`ClassifyError`，在 `proxy/executor.go` 的 `ExecuteOpenAIResponsesRequest` 分派。按操作校验 HTTPS、域名、路径和重定向，拦截内网及元数据地址。上下游鉴权头隔离，凭据轮换后旧连接不再接收新任务。
3. **协议转换。** 在 `proxy/provider_chat.go` 将 Responses 输入转换为 Chat，保留 system/developer 指令顺序、工具定义、调用 ID 与结果关联。将流式分片重组成输出事件，结束时只发一个终态和一份 usage。无法无损处理的图像、推理、并行工具、WS、远程压缩、后台任务和父响应引用，在发送前拒绝或排除。模型列表不等于能力清单。
4. **路由。** 在 `proxy/handler.go` 的 `ListModels`、`Responses`、`ChatCompletions`、`applyUpstreamChannelFilterWithGate` 和 `auth/provider_route.go` 接入 `ResolveRoute`。先校验下游 Key、分组、数据地域、产品权限及固定账号，再过滤协议、模型、工具、健康和预算。只返回该 Key 可用的别名。沿用 `auth/external_dispatch.go` 的固定号约束，绑定冲突时拒绝，不放宽权限。
5. **失败处理。** 静态 Key 的 401 只隔离当前凭据版本，403 标记权限问题，429 区分模型、速率、余额不足与订阅额度耗尽，遵循 Retry-After。仅对确认未发出或明确拒绝且可安全重试的请求，按原截止时间和次数上限重选。结果未知、已输出 SSE 或工具可能执行时停止重放。禁止跨平台转交文件 ID、加密推理项和私有续链标识。记录脱敏原因、候选版本和真实目标。

#### 手动与自动调度契约

| 方式 | 选择与失败语义 |
|---|---|
| 手动 | 示例别名 `provider/openai/<模型>`、`provider/deepseek/<模型>`、`provider/bailian/payg/<模型>`、`provider/ark/payg/<接入点>`、`provider/kilo/<模型>`、`provider/codex/<模型>`。解析为指定平台、产品和模型，仅允许该范围内合格账号轮换。固定账号优先。目标不可用时返回明确原因，跨平台替换和额外付费均为零 |
| 自动 | 示例别名 `provider/auto/coding`。必须显式授权可用资源、可替代模型集、数据出域范围和付费上限。先限定可行集合，再优先复用合格会话，按策略排序并以稳定 ID 决胜。订阅优先、成本优先、性能优先和综合策略在第四阶段实现。禁止将未经授权的付费渠道用作兜底 |
| 模式切换 | 新会话按新选择路由，旧会话保留原主体和版本。已有会话主动切换时，仅在用户允许且完整历史可安全迁移时重建，否则提示新建会话。硬禁用和授权撤销对下一次发送立即生效。无候选时区分权限、能力、预算和暂时不可用，不静默切回默认模型 |

针对每个目标，`paid_limit_minor` 和币种只定义直接付费的授权上限。订阅转付费另须 `allow_paid_fallback`，自动路由跨平台另须 `allow_cross_platform_fallback`，两者默认关闭且不得互相替代。权限、可用性、固定号过滤不能隐式改变首选计费类型。Kilo 轮换密钥后须单独核验权益。手动同类按量账号轮换仍受原授权约束，禁止自动跨平台重放。复核用例见 `proxy/provider_review_test.go`，四种授权组合中只有双授权可从订阅切换至另一平台付费目标。

跨平台选择与池内 `quota_paced` 分层，旧模式、旧别名和原有渠道不被自动纳入。默认关闭新增路由、跨平台回退及付费回退。1.7 只用模拟上游验证实际选路，生产启用依赖第三阶段硬准入、第五阶段授权配置和第六阶段专项验收。

#### 持久化、并发与验收

- 双库增量新增 `provider_resources`（资源 ID、平台、产品、地域、账号引用、计费范围引用、协议、版本）、`provider_models`（资源、上游模型、能力版本）及 `provider_routes`（租户、别名、模式、授权候选和版本）。租户内别名唯一，资源内模型唯一。沿用现有账号凭据保护，禁止复制明文。存量中转保持旧行为，无法确认归属的项目不得自动转换。版本比较更新与 outbox 同事务提交，读取不可变快照，网络 I/O 在锁外完成。回滚先禁新别名再排空在途，保留映射和审计。
- `auth/provider_route_test.go`、`proxy/provider_adapter_test.go`、`database/provider_resources_test.go`、`admin/provider_routes_test.go` 覆盖以下契约。六类渠道各覆盖正常、越权、能力缺失和撤销四类，至少 24 个测试场景。正常请求命中指定模拟上游，其余三类场景对被排除渠道的出站次数均为 0。双库空库、旧库、重复迁移与回滚读兼容均须通过。
- 用 httptest 覆盖路径拼接、重复 v1、SSE 断流、工具参数分片、401/403/429、超时与身份头隔离。100 个并发请求中切换路由版本、撤销 Key 并取消等待，要求旧代次误处罚、串钥、越权出域、重复工具执行、手动跨平台、未授权付费和槽位泄漏均为 0。相同快照下 1,000 次候选回放结果一致。关闭开关后原调度回归全通过。

<a id="protocol-review"></a>

#### 1.7 兼容补充 B1–B2

**B1 独立协议对照。** 在业务依赖图外准备测试模块，固定 New API 提交、工具链和自建合成样本版本。相同输入分别运行本地转换和 RelayKit，输出逐项语义差异、是否拒绝和诊断原因。只对照现有允许的 Chat 与 Responses 单跳转换，透传保持原路径。不得把某一方的返回成功直接当作标准答案。

本地基线采用 [protocolcheck](../tools/protocolcheck/README.md) 的 b1.1 样本、Go 1.26.12 和 New API `6a39352e`。双端均按每方向 11 个请求、5 个 JSON 回包、6 组 SSE 运行。要求本地契约违例为 0，重跑与已审阅的报告一致。聚合与流式另测终态、省略快照、参数冲突及半截调用。报告差异不授权切换生产转换器。

- 输入侧检验重复键、角色和顺序、工具定义、调用 ID 和结果、并行限制、父响应、推理档与输出上限。无法安全保留就明确拒绝。即使转换器只给警告，也不得静默丢失续链。
- 输出侧检验分片工具、拒绝、未完成、提前断开和尾部用量。每次尝试独立建流状态，成功终态唯一。关键字段静默丢失、虚假成功、已提交后换转换器或重放均为 0。差异未解释时保留当前实现并禁止该新增能力。

**B2 六渠道能力矩阵。** 在 `auth/provider.go` 的 `providerSpecs`、`proxy/provider_chat.go` 和现有 `provider_*test.go` 基础上，按资源、模型、协议、地域、版本列出允许、拒绝和待核实。每行至少一组允许与一组拒绝样本，覆盖适用的 JSON、SSE、工具及续链。未核实能力不得自动启用。下表保留验证重点。对应的[可执行矩阵](../tools/protocolcheck/README.md)每轮要求 12 次允许发送、25 次 HTTP 拒绝和 1 次工作空间换绑拒绝。拒绝样本触达模拟传输次数须为 0，路由版本和资源版本分别核验。

| 资源 | 对照重点 | 必须防住的错误 |
|---|---|---|
| Codex 订阅 | 原生 OAuth 重放、实际窗口、输出限制、WS 握手与跨轮身份 | 不把上游可能忽略的参数当费用上界。1.8 仍走专用校验，不经桥接开放 WS、Compact 或通用路由 |
| Kilo Pass | Chat 双向桥接、串行工具、尾部用量、个人与组织钱包 | 权益来源不明时不得进仅订阅池。不同批次和到期日分账，credits 不等同 USD |
| OpenAI 官方 API | 项目、回包与计费模型、缓存和推理子项 | 禁带订阅工作区头，输出已含推理时不得再加一次 |
| DeepSeek 国内 | 本地 `/responses`、推理档、缓存别名 | 未证实的字段不默认为零。禁止擅改模型后缀、追加 v1 或丢父引用 |
| 百炼按量 | 地域、工作空间和 SSE 行为，按端点对照是否需要 `X-DashScope-SSE` | 不透传任意头，不沿用旧工作空间权限 |
| 方舟按量 | 本地 `/api/v3/responses`，分别记录展示别名、授权目标、实发接入点、返回及计费模型 | 模型授权或价卡映射无法核实时禁止自动付费 |

B 可以独立产出差异报告。涉及新增协议的实发必须先通过该行矩阵与 F1，研究库是否可引入不阻塞 C 的模拟开发。

<a id="oauth-self-hosted"></a>

### 1.8 个人自托管多账号 OAuth 授权管理

- [ ] **1.8 为本人控制的多个 ChatGPT 账号或工作区分别注册、授权、移交、续期和退出。** 已在工作树交付本地授权工具、私有运行时的凭据管理与模拟上游契约。1.8.1–1.8.6 是同一任务的实施顺序。依赖 1.1–1.6 的并发控制经验和 1.7 的路由隔离，独立启停，默认关闭。真实推理、跨号自动调度和付费回退均不随授权开启。

**适用边界。** 仅限同一所有者在本机或自己控制的单台云虚拟机上运行同一款开源工具，逐个登录、同意、显式选择。不同账号、工作区和应用的限制分别遵守。不共享凭据、不开放公共授权入口，不用切号、换主机 ID 或重复注册绕过限制。付费或面向他人的托管服务超出本计划。官方区分客户端注册与运行主机，另有托管应用申请渠道。实施前重新核对产品资格与预览限制，未确认时保留关闭状态。[官方概览](https://developers.openai.com/siwc/token-sharing-open-source) · [自托管 VM 指南](https://developers.openai.com/siwc/token-sharing-open-source/self-hosted-vms)

#### 1.8.1 先锁定旧行为和新入口

- 先为 [admin/oauth.go](../admin/oauth.go) 的 `GenerateOAuthURL`、`buildOAuthAuthorizeURL`、`ExchangeOAuthCode`、`OAuthCallback`、`PollOAuthCallback`、`UpdateOAuthAccountCode` 和 `findOAuthIdentityDuplicate` 补回归。现有固定客户端、默认 `http://localhost:1455/auth/callback`、进程内 `globalOAuthStore`、手填回调和去重更新继续服务旧账号。保留 [Accounts.tsx](../frontend/src/pages/Accounts.tsx) 的 `startOAuthSession`、`handleOAuthComplete` 及现有接口入参、状态码。
- 由 [admin/personal_oauth.go](../admin/personal_oauth.go) 和 [私有通道](../internal/personalipc/channel.go) 在回环地址校验双向 TLS 与固定证书，提供创建移交、查询状态、选择、停用、退出操作。仅允许实例所有者经受保护的管理会话操作，校验来源与 CSRF，写操作核对版本，审计仅存操作、内部标识、结果和时间。缺少独立所有者校验时拒绝启用。管理密钥本身、下游 Key、别名或账号组均不能代替所有者绑定。
- 授权管理开关 `PERSONAL_OAUTH_ENABLED` 默认关闭。独立的 `PERSONAL_OAUTH_CLEANUP_ONLY` 显式启用受保护的清理入口，两者不能同时开启。推理仅测试代码有模拟传输，生产进程没有可打开真实推理的开关。`CODEX_PROVIDER_ROUTING=observe`、原刷新开关和调度模式都不能解锁新路径。新类型 `chatgpt_direct` 表示独立的订阅授权方式，沿用六类渠道目录。禁用时不监听、不换发、不发布候选，保留受控退出和清理能力。旧账号缺少新字段沿用旧逻辑，禁止猜测客户端类型。

#### 1.8.2 本地工具完成注册与回调验证

新增 `cmd/personal_oauth/main.go`、`auth/personal_oauth.go` 与 `auth/personal_oidc.go`。使用维护中的 OAuth/OIDC 库。以下端点和参数依据[注册与登录](https://developers.openai.com/siwc/token-sharing-open-source/sign-in)及[账号与会话](https://developers.openai.com/siwc/token-sharing-open-source/profiles-and-sessions)。五分钟有效期、存储和权限约束为项目设计。

1. `LoadOrCreateHostID` 在首次登录前为本机工具持久化随机 `urn:uuid:` 格式的 UUIDv4。每台独立主机各一个，同机跨账号、重启和升级复用。主机 ID 不参与鉴权。`BeginAuthorization` 先让本人选择新增或重新授权某一注册，再独占监听 `127.0.0.1` 的可用端口，最后打开系统浏览器。每次生成独立随机 `state`、OIDC `nonce`、PKCE verifier 与 S256 challenge。尝试绑定所有者、主机、目标注册、预期版本和精确回调地址，5 分钟过期，取消、退出或超时立即关闭监听并销毁临时值。
2. 授权地址固定为 `https://auth.openai.com/api/accounts/authorize`。共用 `response_type=code`、`ext_agent_host_id`、`resource=https://api.openai.com/v1`、`scope=openid profile email offline_access resource.invoke chatgpt.tokens.use.direct`。首次用 `client_id=dynamic_agent_client` 和实际应用名 `agent_name_hint`。重授权只用选中注册已签发的 `client_id`，省略应用名。若本机仍安全保有该注册的 ID Token，仅向官方授权端发送 `id_token_hint`。无提示或已退出时由用户选择账号，不按邮箱自动匹配。
3. `ClaimCallback` 只接收本次 `http://127.0.0.1:<port>/auth/callback` 的本地 GET，检查 Host、路径、来源地址、参数唯一性和 state，先处理拒绝授权。错误 state 不消费别人的尝试。对有效回调原子认领一次，重复或迟到回调不换码。首次必须取得签发的 `client_id`，拒收引导值。重授权允许省略 ID，返回不同 ID 则终止。回调页无第三方资源、禁止缓存与来源泄露，无回显或手工粘贴完整 URL。
4. `ExchangeAndVerify` 向 `https://auth.openai.com/api/accounts/oauth/token` 以表单提交 `authorization_code`、签发 ID、code、verifier、完全相同的 redirect_uri 与 resource，无客户端密钥。禁用跨域重定向。换码失败不重复发送同一 code，`invalid_grant` 仅保留待核实的签发 ID 供重新发起，不更新已生效记录。固定可信 issuer `https://auth.openai.com`，通过其发现文档和 JWKS 校验签名、算法、issuer、audience、有效期、nonce 和非空 `sub`。重授权还须匹配已存身份与注册。工作区由签发注册绑定，不从邮箱或 `sub` 推断。
5. 以令牌响应的授权范围为准。身份通过但缺 `chatgpt.tokens.use.direct` 时显示“已登录，未授权使用订阅”，不可推理。缺失必要调用权限、可续期凭据或有效期限时标记受限并给出原因。拒绝同意、身份冲突或验证失败均不得替换当前账号。重新申请权限须由本人操作。[授权失败处理](https://developers.openai.com/siwc/token-sharing-open-source/errors-and-recovery)

#### 1.8.3 本机运行或向个人云服务器安全移交

| 场景 | 设计与失败处理 |
|---|---|
| 本机服务 | 授权工具将选中的完整记录通过仅所有者可访问的本地通道送入同机服务，确认写入后由该服务独占会话。本机工具使用独立目录和身份，不读取或改写 Codex 桌面端的登录、配置或凭据文件 |
| Windows 浏览器与个人云 VM | 遵循[官方自托管流程](https://developers.openai.com/siwc/token-sharing-open-source/self-hosted-vms)，VM 预先生成并保存自己的主机 ID。本机用同一应用完成所选用户与工作区的 OAuth 验证。通过校验服务器主机密钥的 SSH 受限导入命令，以标准输入传送所选的一份受保护记录。不得开放公网回调、传输整个账号库、在命令参数中传令牌或用普通后台上传文件 |
| 移交协议 | 新增 `cmd/personal_oauth/import.go` 和 `database/personal_oauth_transfer.go`。`BeginTransfer` 在目标端签发一次性随机票据，绑定所有者、目标主机、注册或新建意图、预期版本和 5 分钟截止时间。源端先冻结该会话，传送授权结果、验证所需上下文及票据。`CommitTransfer` 校验来源权限、目标、签发身份、授权范围与时效，在一个事务内消费票据、写入会话及回执。目标主机 ID 永不被来源覆盖 |
| 失败与恢复 | 提交前断开保留冻结状态。回执丢失时仅凭移交 ID 查询，已成功则清除源端临时凭据，确认未提交且票据作废后才可重新移交。无法确认时两端不得竞争刷新。重放同一移交只能读原状态，不能重新写入。成功后仅 VM 负责换发。本机后续重授权仍走本机验证和移交，VM 自行发起授权时使用自己的主机 ID。转移会话暂不承诺按主机归因或按主机单独撤销 |

本地凭据默认只在受保护进程与系统安全存储中短暂保留。若需要中转文件，限制为本人可读写的 Windows ACL 或 Unix `0600`，异常退出后可清理。禁止记录授权 URL、回调查询串、验证码、票据、verifier、令牌及含提示的跳转地址。浏览器存储、代理访问日志、追踪、审计、导出、错误响应和测试快照都要做泄露检查。

#### 1.8.4 分离注册、凭据和额度主体

新增 `database/personal_oauth.go`，在 `migrate` 与 `migrateSQLite` 增量建表。表字段和约束见实际迁移。写入、唯一性和条件更新在双库用相同语义验证。

| 记录 | 主键或唯一约束与用途 |
|---|---|
| `personal_oauth_hosts` | 所有者与运行环境唯一，持久化主机 ID。复制到独立 VM 时必须先重新绑定目标主机，不复制活动会话 |
| `personal_oauth_registrations` | 独立 `registration_id`，所有者、issuer 与签发 client_id 唯一，绑定不可覆盖的已验证 sub。保存稳定标签、授权状态和版本。相同邮箱或同一 sub 的不同注册各自保留。不同 sub 复用同一注册必须拒绝 |
| `personal_oauth_sessions` | 按注册与目标主机定位会话，保存受保护的 AT、RT、ID Token、授权范围、到期和最早换发时间、凭据代次、会话状态与刷新轮次。带密钥的 RT 指纹阻止同一可续期会话重复激活。每个所有者在同一运行环境显式选择一个活动注册，切换使用选择版本做条件更新 |
| `personal_oauth_transfers` | 唯一移交 ID，票据摘要、目标、版本、过期时间、已消费结果。票据与密文分离，过期清理不得删除仍需对账的结果 |

- 复核 [credential_crypto.go](../database/credential_crypto.go) 的可选加密路径。新记录要求认证加密并将所有者、注册、主机、代次及字段名绑定至密文。密钥独立保管、带版本轮换。无有效密钥、密文被调换或校验失败时禁用受影响操作，不能沿用明文回退。Redis 和 outbox 仅发布不透明 ID、版本及失效通知。缓存、刷新结果、模型目录和绑定均须区分所有者、注册、主机与版本。
- 不向旧 `accounts` 或 `provider_resources` 写可调度副本，不走 `upsertOAuthIdentityAccountWithRuntime` 按邮箱合并。存量 OAuth、仅 AT、仅 RT、Session、Agent Identity、API Key 与其他平台均保留原 ID、权限、固定关系、用量和冷却。日后关联同一订阅要单独确认计量主体，禁止自动迁移、继承路由权限或复制预算。旧版本回读不得发现新凭据。

#### 1.8.5 串行换发、切换与退出

- 新增 `auth/personal_oauth_session.go` 的 `WaitForPersonalRefresh`，借鉴 [前台合并](../auth/codex_refresh_wait.go)、[租约](../auth/oauth_refresh_lock.go)和 [BeginCheckedCodexRefresh](../database/codex_refresh.go) 的版本复核。按所有者、注册、运行主机、会话代次合并，等待者可独立取消。多实例仅在同一受控运行环境共享 PostgreSQL 与 Redis，SQLite 限单进程。数据库条件写入先登记消费意图和轮次，Redis 负责协调。网络调用在事务与调度锁外，租约失效不能自动重用已提交的 RT。
- 按响应期限和 `earliest_refresh_at` 调度。向同一令牌端点提交 `grant_type=refresh_token`、已签发 ID、最新 RT 和原 resource，省略 scope。`FinishPersonalRefresh` 比对轮次、代次、撤销状态和身份，原子替换 AT、轮换后的 RT、有效期、授权范围和相关元数据。返回新 ID Token 时验证后更新，未返回则保留已验证的提示。提交回执丢失先读库。已发送结果未知时挂起并核实，禁止盲重试。仅确定未发送的暂时错误允许有限退避。不可用 RT 清理后要求原注册重授权，`invalid_client` 单列配置错误。[令牌参考](https://developers.openai.com/siwc/token-sharing-open-source/token-reference) · [错误恢复](https://developers.openai.com/siwc/token-sharing-open-source/errors-and-recovery)
- `SelectRegistration` 仅激活已验证且本人明确选中的会话。切换更新选择版本，清空旧候选与模型缓存，已发送流仍归原注册。旧续链必须结束或新建会话，等待者发送前复核。`SignOutRegistration` 先阻止新发送和续期，串行处理正在轮换的结果，迟到成功仅供撤销。按可信发现文档的 `revocation_endpoint` 用该注册签发 ID、最新 RT 和 `token_type_hint=refresh_token` 撤销。空 HTTP 200 视为确认，网络或 5xx 有界退避。最终清除本机或 VM 对应会话的三类令牌，保留注册映射和主机 ID。远端未确认时明确提示去 ChatGPT 设置断开，禁止显示已远端撤销。其他账号保持原状态。[退出与续期规范](https://developers.openai.com/siwc/token-sharing-open-source/profiles-and-sessions)

#### 1.8.6 隔离推理协议与验收

新增 `proxy/personal_responses.go` 的 `ListPersonalModels`、`ValidatePersonalRequest` 和模拟传输。依据[模型与推理](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference)和[预览限制](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations)，按选中注册读取 `GET https://api.openai.com/v1/models`，仅展示可见模型。只允许其目录内的模型向 `POST https://api.openai.com/v1/responses` 发送 HTTP/SSE，要求 `store=false`、`stream=true`、完整数组输入和支持的工具。HTTP 不透传 `previous_response_id`。不支持的字段、工具、WS、Compact、Chat 桥接明确拒绝。分别隔离旧 Codex 的 backend-api、OpenAI 按量 Key 和本授权路径的请求头、传输、模型缓存及重试策略。不得在同一请求中切换计费来源。

新增 `auth/personal_oauth_test.go`、`auth/personal_oauth_session_test.go`、`cmd/personal_oauth/import_test.go`、`database/personal_oauth_test.go`、`admin/personal_oauth_test.go` 和 `proxy/personal_responses_test.go`。使用模拟 OIDC、可控时钟、隔离 SSH 和两种临时数据库。以 `TestPersonalOAuth` 和 `TestPersonalResponses` 为测试名前缀。下表保留签收标准，实测结果及剩余差距见[1.8 进度](DEVELOPMENT_PROGRESS.md#oauth-self-hosted)。

| 编号 | 测试场景 | 通过标准 |
|---|---|---|
| O01 | 首次注册、同一注册重登、另一个账号、同邮箱不同工作区。插入错 state、重复参数、缺失或冲突 ID、错签名、issuer、aud、nonce、过期、拒绝和缺权限 | 3 个注册来回切换 100 轮，串号与误覆盖 0 次。100 个并发相同有效回调只换码 1 次。无效 state 与拒绝授权换码 0 次，权限不足推理 0 次 |
| O02 | 端口占用、取消、超时、重启、伪造 Host、SSH 主机密钥不符、错目标、移交过期、重复提交、提交前后断网 | 公网监听 0 个。100 次重放仅一次落库，成功后仅目标端可续期，两端主机 ID 不变。回执不明时源端换发 0 次 |
| O03 | 同一主机两 Store 共享 PostgreSQL 和 Redis，100 个同代等待者中取消 20 个，重复 100 轮。另测并行异号、租约失效、结果未知、退出与迟到成功 | 正常轮每轮令牌端点调用 1 次，80 个成功、20 个取消。重复消费、错误发布、退出后复活和竞态报告均为 0。撤销未确认必须有提示 |
| O04 | 空库、旧库、重复迁移、旧版读回、密钥缺失、跨行换密文、错误所有者、导出和日志扫描 | PostgreSQL 与 SQLite 全部通过。存量账号关键字段差异、越权读写、明文泄漏均为 0。关闭功能时旧 OAuth 契约与 1.7 预览回归通过 |
| O05 | 交替选择 A/B，模拟模型差异、权限不足、401/403/429/503、工具不兼容和流中断 | 合法请求仅命中选定模拟端点。错误身份、旧端点、跨号、未授权付费、已提交流重放均为 0。未开启推理时上游推理调用 0 次 |

## 第二阶段　用量观测、成本估算与影子对账

**目标与依赖**　使用第一阶段标识关联每次发送和反馈，按真实订阅主体分别还原短窗、长窗。先旁路试算，不改变原路由、计费和并发。

**多渠道增量（2.1–2.7）。** `auth/quota_subject.go` 区分订阅、钱包、云项目与模型限流范围，多把 Key 共用同一钱包时合并预算。扩展 `proxy/quota_attempt.go` 和 `database/quota_observation.go`，记录路由版本、计费主体、实际模型、原始用量、缓存、阶梯价、价格版本和原币最小计量单位。按量费用用定点数按项求和，CNY、USD、积分和 pp 分账。Kilo Pass 的批次、到期和外部扣款单列，不假设与美元等值。余额缺失时显示未知与时间戳，手工快照不能当实时余额。六类渠道分别回放 100 条乱序及重复账单，重复记账和跨币误加均为 0，固定价格夹具误差不超过一个最小计量单位。

**个人授权增量（2.1–2.7）。** 在 `auth/quota_subject.go` 和 `quota_subject_binding` 增加来源类型、注册引用、映射依据及适用窗口集合。先确认订阅主体，再叠加应用限额。按[官方用量说明](https://developers.openai.com/siwc/token-sharing-open-source/profiles-and-sessions)，Plus 的 5 小时额度跨应用共享，Pro 不适用该 5 小时限制。不得从注册数量、主机、邮箱或登录成功推导独立额度、周窗或重置时刻。缺少可信信号标为未知，禁止把旧版 WHAM 探针发给新通道。回放同一订阅的两项注册和一个旧账号、独立账号、无短窗及未知范围各 100 次，重复计量、虚构窗口、重授权补发额度均为 0。

### 开发任务与算法

- [ ] **2.1 确认主体。** 新增 `auth/quota_subject.go` 解析稳定订阅标识、工作区和共享范围。允许管理员映射，无法确定时标记 unmapped，仅观察。不同账号行、Key、路由和实例共用同一订阅预算。换工作区须重新确认映射，在途尝试仍归原主体。
- [ ] **2.2 统一观测。** 在 `proxy/handler.go` 的 `SyncCodexUsageState`、`syncCodexUsageState`，`proxy/codex_usage_frames.go` 的 `ApplyCodexUsageEventFrame` 和 `admin/usage_probe.go` 的 `probeUsageViaWham` 追踪来源。以 `auth/store.go` 的 `PublishUsageSnapshot`、`auth/premium_rate_limit.go` 的 `PublishUsageSnapshot5hOnly` 等有效更新点为准，新增 `auth/quota_observation.go` 的 `ObserveWindow`。记录来源、观测与接收时间、已用百分点、真实周期、重置时间、可信度和覆盖标记。
- [ ] **2.3 按窗排序。** 分窗维护版本，不用新短窗覆盖旧长窗。优先上游时间或顺序号，缺失时结合探测开始时间与单调性保守判断。同代相同值跨来源不重复计增量。重置时间漂移初始容差 60 秒，仅作归并线索。旧样本、同代明显下降、缺字段不得发放信用。到点先合并探测，确认新周期才单独换代。长窗优先真实长度，支持月窗。明确无短窗才按单窗处理。
- [ ] **2.4 采集任务特征。** 新增 `proxy/quota_attempt.go` 和 `proxy/quota_demand.go`，首次选号前计到达，发送前登记尝试，结束时记录套餐、有效模型、推理档、输入长度桶、缓存、输出量、服务耗时和结果。服务时长排除排队。区分未发、可能已发和已确认计费，禁止使用提示词作特征或索引。
- [ ] **2.5 估计成本。** 新增 `auth/quota_cost.go` 的 `UpdateCostProfile`、`Quote`。Codex 窗口单位统一为百分点（pp），时间为小时。同窗可信区间速度为 ΔU/Δt。快速与慢速 EWMA 半衰期初值 5、60 分钟，系数 α = 1 − 2^(−Δt/半衰期)，新值 = 旧值 + α × (样本 − 旧值)。间隔过短或受取整影响时合并样本。换窗不计算跨代差值，保留历史报价并标记置信度。
- [ ] **2.6 报价与降级。** 单类成本 = (ΔU − 可归因外部增量) / 已对齐的计费尝试数。混合流量用多区间非负拟合，样本不足或不可辨识时回退同套餐保守先验。每窗单独给出正的高分位报价 q、样本数和置信度。上调快、下调慢，估计为零不得免费发送。无可靠先验时强制模式暂停该类发送。预计触线时间按剩余预算除以近期总速度计算，速度为零时显示未知。
- [ ] **2.7 影子对账。** 新增 `database/quota_observation.go` 的 `ReconcileWindow`。U 表示上游已确认使用，P 表示尚未由 U 覆盖的预留和消耗。具备可靠覆盖证据时在同一事务推进 U 并核销对应 P。无证据时保留未决金额，等在途清空、经过观测延迟并取得稳定新样本后校准。持续繁忙时安排主体级短暂停发对账，超龄告警。影子期只记录拟暂停结果，不影响业务。

### 数据库、并发与风险

| 新增记录 | 关键约束 |
|---|---|
| `quota_subject_binding` | 来源类型、账号或注册引用、有效身份、主体、映射版本、有效期。同一来源仅一个当前映射，允许多个来源指向同一主体 |
| `quota_window_observation` | 主体、窗口、代次、观测时间、用量、重置点、来源、去重键。按主体和时间建索引 |
| `quota_cost_profile` | 套餐、模型、推理档、任务类别、窗口唯一，保存均值、分位数、样本量、置信度与版本 |
| `quota_attempt`、`quota_attempt_window` | 全局尝试 ID 唯一，逻辑 ID 可重复。每尝试每窗每代一行，记录预估、完成、覆盖、未决值、事件版本和 shadow 标记 |

同一主体串行更新，事务用版本条件防止乱序覆盖。完成与快照可任意先后到达，已覆盖部分不得重复加入 P。影子记录与正式余额隔离，切强制前从可信状态初始化并处理旧在途。观测失败时保留原处理，记录缺样率。不要把网关自身历史速度再次作为外部消耗扣除。

### 测试与验收

新增 `auth/quota_observation_test.go`、`auth/quota_cost_test.go`、`database/quota_observation_test.go`。

- 对 1,000 条含重复、乱序、部分缺失和跨代的合成观测做随机排列。具备可信序号的最终快照与顺序输入一致，重复增量、跨窗恢复、负成本均为 0。
- 同类 10 次计费合计 0.5 pp，均值应为 0.05 pp。单个半衰期后阶跃响应达到变化量的 50%，浮点误差 ≤ 10⁻⁶。固定价无噪声场景经过 5 个半衰期后均值误差 ≤ 初始误差的 3.2%。
- U=70，预留 0.5，完成估算 0.7，确认覆盖后 U=70.7、P=0。完成和观测交换顺序、各重复 10 次均同值。补测月窗、仅长窗、零增量、成本翻倍、外部占用、跨窗断流。
- 同一批 10,000 个确定性请求分别关闭和开启观察。固定时钟和随机种子后，选号、计次、拒绝结果差异为 0。输出按任务类别的报价误差、低估尾部、样本年龄和未确认 P，作为第三阶段误差准备依据。

<a id="usage-review"></a>

### 第二阶段复核补充 A1–A4

**复现依据。** [本轮离线复测](DEVELOPMENT_PROGRESS.md#new-api-baseline)在改造前确认了两处信息丢失。第一处在 `proxy/quota_attempt.go` 的 `quotaTokens`，第二处在 Chat 转换进入统一观察器之前。[实施记录](DEVELOPMENT_PROGRESS.md#usage-a14) 包含失败断言、修正及复跑证据。旧基线只用于定位差异。

| 顺序 | 开发落点 | 可单独验证的结果 |
|---|---|---|
| A1 用量字段契约与兼容 | `database/quota_types.go` 的 `QuotaCompletion`、`database/quota_attempt.go` 的 `FinishQuotaAttempt` 和回读函数，新增 `proxy/provider_usage.go` | 输入、缓存、输出、推理和总量逐字段保存已知值、缺失、非法或冲突，另记来源、协议、原生或估算及格式版本。已知零保留。只保留允许的计数和字段来源，不存原始报文 |
| A2 把采集点移至转换前 | `proxy/provider_adapter.go` 的 `BuildRequest`、`execute`，`provider_chat.go` 的 `providerPayload`，`grok_protocol.go` 的 `translate`、`chatUsagePayload`、`emitChatTerminal`，`quota_demand.go`、`quota_attempt.go` | 在最终 wire 生成处提取目标模型、协议、实际推理档、字节桶、资源及路由版本。保留逻辑入口字段，实发缺项标未知。原生 JSON、SSE 和支持的 WS 在同一读循环中先取证，再由原逻辑呈现给客户端 |
| A3 归一化与流结束 | 每个 `attempt_id` 一个有界累加器，接入 `QuotaSend.ObserveEvent`、`observeJSON`、`finish`、`Interrupted` | 仅按平台、协议、模型和版本采信已核实别名。累计快照取最新可信值，差量须按可去重序号合并。保留现有尾部 usage-only 读取能力。重复终帧、转换镜像及迟到帧不重复完成，意外 EOF 保留证据并标未完成 |
| A4 计价、训练与复核 | `auth/quota_bill.go` 的 `RecordPricedAttempt`、`quota_pricing.go` 的 `PriceQuotaBill`、`quota_observation.go`、`database/quota_billing.go` | 按价卡实际依赖字段检查完整性。影响金额的缺失、非法、冲突或估算只能标未计价，不能推导免费或核销 P。无影响须有明确价卡规则。保留 billed、可信账单 ID、实际计费模型和版本校验。独立外部账单仍可核对。pp 训练另须可信覆盖、区间对齐和外部占用证据 |

**兼容与并发。** 优先在已存 `completion` JSON 增可选嵌套字段，旧字段继续可读，旧无来源数据不追溯认定为已核实。格式版本与完成事件版本独立。当前同版按持久化 JSON 判等，保持旧事件重放时的序列化兼容，禁止默认补字段引起伪冲突。SQLite 和 PostgreSQL 均测旧记录读回、同版同值幂等、同版异值拒绝、高版纠正不重开已覆盖 P、并发终止只完成一次。需要新索引时另做增量迁移。队列关闭、过载和存储失败可产生可计数的缺样，不得影响业务响应。回退关闭新观测，保留历史和未决。

**A 的测试清单。** 新增 `proxy/provider_usage_test.go`，扩展现有 `quota_attempt_test.go`、`quota_observation_test.go` 与 `quota_pricing_test.go`。

1. 输入 1,000、输出 100，标准缓存 800 得普通输入 200。仅别名 800 在已核实范围得 800，未核实保留未知。省略字段为缺失，显式 0 为已知零，标准 0 与已核实别名 800 为冲突，负值为非法。追加 null、越界、溢出、缓存大于输入和推理重复计费。按支持范围覆盖 HTTP、SSE 和 WS，逐项结果符合契约。
2. 使用转换前后跨 1 KiB 边界、推理档变化的请求。验证先 finish_reason 后 usage-only、乱序、重复终态、断流、原生与转换事件同时可见。每次尝试只完成一次，二次读流、重复计价、未知转免费、凭据或正文入库均为 0。客户端输出与原兼容夹具一致。
3. 使用合成价卡，普通输入、缓存、输出每百万分别为 10、2、20 元。上述有效样本应为 0.0056 元，按全部普通输入误算会得到 0.012 元。固定点误差不超过一个最小单位。缺证据不自动出账。
4. 独立复核 2.1–2.7。保留 1,000 条乱序、六渠道账单、跨注册与旧账号、双库并发和 10,000 条开关对照。另用真实测试数据库接队列验证落库、满队列与关停，分别报告接收、丢弃、失败、未映射和缺样率。补 Linux 普通与竞态回归，隔离服务专项未运行须列出。真实费用、完整周期与生产吞吐继续单独验证。

## 第三阶段　双窗口动态配速与多渠道共享原子准入

**本地实施说明。** 3.1–3.6 的计算共用 `database/quota_math.go`，由 `auth/quota_budget.go` 暴露策略接口。新模式在三个选号引擎前进入 `auth/quota_selection.go`，以同一套准入算法替代各自的候选裁剪。正式尝试、分维度扣减、逻辑名额和事件表的实际名称及限制见[项目上下文](PROJECT_CONTEXT.md#quota-paced)和[测试记录](DEVELOPMENT_PROGRESS.md#stage-3)。未授权的发送路径保持关闭，F1 仍需完整实证后才能放行。

**目标与依赖**　基于第二阶段的主体和报价增加独立模式 `quota_paced`。同层内按可持续速率分配，发送前用共享事务保护两窗余额、信用和活动数。统计报价只能保证对已知预算的原子准入，外部消耗和尾部成本仍需对账。

**多渠道增量（3.1–3.6）。** 在 `database/quota_budget.go` 增加按主体、单位、维度和周期唯一的预算行，同一 `attempt_id` 关联多笔预留。已确认双窗的原生 Codex 用双窗，Kilo 按已核实钱包和到期批次，按量 Key 用原币日/月支出上限。另叠加下游 Key 限额、平台 RPM、TPM、并发与项目共享约束。按固定键序锁行，全满足才一次提交。无可信价格或最大可计费用量上界时不得自动付费。最终用量幂等结算，未知结果保留预留。覆盖 `ExecuteOpenAIResponsesRequest`、Chat 桥接和所有回退发送。两实例各维度合计 100 请求抢最后一份额度，恰好一笔成功，其余部分扣减 0 笔。手动、固定号和自动路径均重复该测试。

**个人授权增量（3.1–3.6）。** 在 `auth/provider_route.go` 的 `ResolveRoute` 之前过滤个人注册，在 `Reserve` 与 `BeginSend` 复核所有者、显式选择、会话代次、授权范围、撤销版本和适用预算。仅接受本人专用且明确绑定的请求，普通下游 Key、自动别名及 1.7 的付费授权均不能选中它。只锁定已确认的适用窗口与应用限额，未知必需预算不得强制发送。切换或退出后，确定未发的旧预留按原代撤销，已发未决继续对账。两实例 100 请求竞争共享最后一份预算最多成功 1 次，撤权生效后旧版本新发 0 次，限额触发后跨号或转付费 0 次。

<a id="admission-work"></a>

### C1–C5 的实施与评审顺序

| 工作包 | 实施动作 | 交付检查 |
|---|---|---|
| C1 尝试身份与许可契约 · 3.1、3.6 | 从 `proxy/quota_demand.go` 的 `withQuotaArrival`、`QuotaWire.RecordAttempt` 分离请求身份与观测。拟在 `proxy/quota_admission.go` 统一 Preview、Reserve、BeginSend、AbortUnsent、Settle。先分配尝试 ID 再预留，传至底层和对账 | 无 observer、关停或满队列时仍校验。诊断不得另生成 ID。预留本身不算发送。重试用新尝试 ID，网络回执查询沿用原 ID |
| C2 定点共享账本 · 3.1、3.2、3.6 | 先纯函数和可控时钟，再做数据库事务、恢复和单实例兼容。锁顺序、分账与版本见下文。正式状态只由同步事务及可恢复结算写入 | 100 轮两实例争最后一份。正常每轮仅 1 次获准。事务失败时无部分扣减，账本不可用时不发。诊断队列不参与授权 |
| C3 筛选、等待与逐路径接入 · 3.3–3.6 | 先接现有选号、等待队列和原生 HTTP，再接两类模拟出口、两条 WS 路径和 steer。共同使用下方许可与拒绝契约 | 每条路径分别提供允许、拒绝、撤权、取消和写入不明测试。全路径通过前保持强制模式关闭 |
| C4 故障分类与恢复 · 3.5–3.6 | `proxy/retry_exclusions.go` 汇合 `classifyProviderError`、原生 401、429、WS 和传输错误。先定义分类再接重试，统一剩余时间、可迁移性、下游提交及副作用判定 | 禁止把本地等待或许可拒绝当成上游故障。未确认已发不自动退款。每类故障有唯一可复核动作 |
| C5 决策解释 · 3.3–3.6、5.6 | 从 C1 同步定义事件，在 `auth/provider_route.go` 设计纯函数 `ExplainRoute` 与 `ResolveRoute` 共享筛选。记录选择、排除、等待、重选、拒绝和回退 | 给定相同可见快照，预览与实际决策的候选和原因一致。状态变化时记录新版本和最终拒绝原因，预览结果不能授权发送 |

**决策记录。** 事件包含行为、原因、来源、阶段、等待毫秒、策略和路由版本。授权明细才能关联逻辑 ID、可选尝试 ID 和资源引用。未授权资源不返回存在性。有限原因枚举沿用 5.6，补充 `usage_conflict`、`price_unverified`、`paid_fallback_disabled`、`permit_expired`、`write_unknown`。高基数字段不上指标标签，采样与丢弃只影响诊断，正式结算事件必须持久化。

### 开发任务与计算规则

- [ ] **3.1 拆出纯策略。** 新增 `auth/quota_budget.go` 的 `AdvanceWindow` 和 `auth/quota_pacer.go` 的 `Preview`、`SelectReady`。预览只读，返回限制窗、报价、速率、权重、并发上限、等待原因和下次可发时间。内部用定点整数保存 pp 及补充余数，防止低速账户长期被截断。
- [ ] **3.2 实现两窗独立推进。** H 取目标、有效自动暂停线和上游上限的最小值。ε 为观测和低估风险准备，e 为可信外部消耗 pp/h，T 为真实剩余小时，B 为当前可花信用。q 为当前任务每窗成本。窗口不存在才省略该窗。T≤0、无正报价或样本过期时等待探测。

```text
R = max(0, H − U − P − ε)
v = max(0, R / T − e)
λ(job) = min(各有效窗 v / q, 其他有效频率上限)
f = max(0, (R − B) / T − e)
B_next = min(R, burst_cap, B + f × Δt)
C_plan = min(C_safe, max(1, ceil(λ_mix × d_seconds / (3600 × ρ))))
```

先按上次状态推进到事件时刻，再应用观测与结算，最后截断正信用。跨重置边界分段处理。新代初始信用最多 1 个标准任务，桶容量初值 2 个标准任务，超过桶上限的任务明确分流或拒绝。低估允许形成负信用，后续先还债。C_safe 沿用账号、组、全局、健康及临界带限制。λ_mix 使用真实任务混合，不把各类型速率相加。ρ 初值 0.8。C_safe 或 λ 为零直接禁止新发。并发降低时让存量流自然完成。

- [ ] **3.3 分层选号。** 修改 `auth/store.go` 的 `SetSchedulerMode`、`NextExcludingWithDispatch`、`nextExcludingWithFilterLazy`、`nextForSessionWithFilter`、`nextAccountForFreshAffinityWithDispatch` 和 `auth/fast_scheduler.go` 的 `scanRangeLocked`、`acquireCandidatesOutsideLock`。保留 Key、分组、模型、代理、人工优先级、健康和冷却过滤。小池评估同层全部候选，不能只看索引前 8 个或亲和首个。大池按分段权重轮转并验证无饥饿。新模式禁用旧配速重复缩放和同层评分强排序。
- [ ] **3.4 平滑加权轮询。** 只对实时可发集合按 λ 累加权重，取累积值最大者，成功后减候选权重总和。冲突不提交本次轮询变化。限制退出再入的历史累积。普通绑定复用计入分配历史，首次散列仅用于同权决胜。跨实例默认局部近似公平，硬预算必须全局一致。
- [ ] **3.5 统一等待。** 接入 `proxy/retry_exclusions.go` 的 `nextRetryAccountWithGuard` 与 `auth/scheduler_wait_queue.go` 的 `armRecheckLocked`、`notifyAccount`。当 R≥q 且 f>0 时，单窗等待 max(0,q−B)/f，两窗取较晚值，可切换账号间取最早值。无确定时间等观测、重置或槽位通知。保留按 Key 轮转与 30 秒选号上限，所有重选共享剩余截止时间。等待额度不得持有新连接、事务或新槽位。
- [ ] **3.6 补齐强制准入。** 在新模式中，只有所有有效窗同时满足 R≥q、B≥q，且权限、健康、速率与活动数允许时才预留。不得因余额顶替、忽略额度、严格绑定或固定号绕过。账本故障返回可重试的服务不可用，本地配速等待不触发上游 429 健康处罚。

### 数据库与尝试状态机

普通首次发送依次执行只读预览、共享预留、本地占位、凭据预检、发送前复核。若预检需要刷新，先释放确定未发的共享预留，等待后使用新尝试 ID 重新预留，未发记录不计实际发送。若凭据或窗口在 BeginSend 前变化，废弃旧许可并在剩余时限内重做检查。仅持有本地会话槽位不能代表持有共享发送许可。

拟在 `database/quota_budget.go` 增建 `quota_subject_state`（主体、策略版本、共享活动数）、`quota_window_state`（主体、窗口、代次、H/U/P/B、余数、推进时间、版本）及独立的正式尝试、分维度预留和结算事件表。尝试 ID、租约、结算事件 ID 分别设唯一约束，预留按尝试、预算维度和周期唯一。保留绑定、资源、路由、策略、凭据、个人选择及撤权、报价及各窗版本，区分预留、实际写入、活动截止与心跳。按状态和到期时间建恢复索引。

**隔离原则。** 现有 `quota_attempt` 和 `quota_attempt_window` 默认写 shadow。现有 `QuotaPendingFor`、`coverQuotaAttempts` 及稳定校准查询没有全程区分正式数据。故本轮规划选择独立正式表，同一物理尝试两侧仅共享标识。影子覆盖不得修改正式 P，正式许可不能经异步 `StartAttempt` 重复扣减。双库测试同一主体、同一 ID 同时存在时双向误核销为 0。切换前按可信快照和未决清单初始化，单独校准 pp 精度，支出向上、可用额度向下取整，跨代保留风险。禁止复制影子余额为信用。

**事务边界。** 将需要参与准入的数据库操作拆成接收同一事务的内部函数。现有 `ConsumeAPIKeyModelRequest` 自开事务，禁止在持有预算锁时嵌套调用。下游 Key 的原模型周计次仍按 Key、规则、逻辑 ID 幂等，在 BeginSend 的事务内复核并一次提交。若周次数是硬约束，Reserve 还须在同一事务按逻辑键占用一次名额，BeginSend 转为已计，确定未发且无其他尝试引用时释放未转正的占用。后续已计次重试只重新预留物理成本。旧模式保留原计次路径。测试两个尝试争相同逻辑名额、两个不同请求争最后一个名额，以及先占位后撤销。

| 操作 | 原子动作 | 失败和补偿 |
|---|---|---|
| Reserve | 使用数据库一致时间，固定顺序锁适用的授权记录、主体、各预算维度、尝试。重算并校验代次，对适用窗口同时 B−=q、P+=q，共享活动数 +1 | 任一失败全部回滚。相同 ID 仅查原结果，禁止发第二份许可 |
| 本地占位 | 在调度锁外完成共享预留后，复核本地槽位、派发限制、scope、身份和权限。原槽位已持有时不重复抢占 | 本地竞争或 Key 模型限额拒绝，调用 AbortUnsent。回收本次新增资源 |
| BeginSend | 先校验有效租约，同事务按原逻辑键幂等计次，临发前 CAS 将 reserved 改为 sending，重新检查策略、窗口和凭据。只有状态转换获胜者可写网络 | 未发可证实时走未发补偿。Key 已计次但未发单列审计，按原规则核对，禁止自动增加第二次计次 |
| AbortUnsent | 仅确定未发送时按原代次归还对应预算和活动数，截断正信用 | 禁止跨代返还。重复调用无副作用 |
| Settle | 结束时仅一次释放活动数，以实际估算与预留差额调整 P、B，等待逐窗覆盖 | 断流、超时、崩溃或已发不明保留风险金额。活动租约过期不能直接退款 |
| Observe | 同事务推进 U 和核销覆盖的 P，按窗口独立换代 | 旧窗晚到仅更新旧记录，跨窗计费不明时新窗保留风险，确认后单边核销 |

事务外执行网络 I/O。锁冲突使用有界退避和原尝试 ID 查证，提交回执不明时不盲发。长流续租，失联后隔离不确定活动并对账，防止重复释放。明确未收费的 401 才能退款。新 AT 重放沿用逻辑 ID、创建新尝试，先完成旧活动结算。若需长时间等额度，释放本地执行槽并按原身份重新申请，避免自己阻塞自己。

### 发送路径与兼容性矩阵

| 现有入口 | 必做改造与风险 |
|---|---|
| `auth/store.go` 的 `takeByIDModeWithCapacity`、`tryReclaimSessionSlot`、`reserveOccupiedAccountSlot` | 复用会话槽位仍逐次预留。不可迁移的 previous_response_id、严格绑定和固定号只等原号或明确失败 |
| `auth/external_dispatch.go` 的 `AcquirePinnedAccount` | 原路径可越过内部并发上限。仅新模式追加共享上限和预算检查，保留指定目标 |
| `proxy/handler.go` 的 `Responses`、`ChatCompletions`、`ResponsesCompact`，`proxy/executor.go` 的 `ExecuteRequest`、`ExecuteCompactRequest` | 每次 HTTP 实发前校验，覆盖工具后续回合、压缩重试、刷新重放、换号。流已提交不得透明重放 |
| `proxy/quota_attempt.go` 的 `QuotaWire.doHTTP` | 在发起 I/O 前取得同步许可，覆盖上行映射、图片、工具后续和 OAuth 恢复等实际适用路径。核查旁路 `Do`、`RoundTrip`、重定向、SDK 内重试和连接重拨。未能限制隐式重发的路径不启用强制模式 |
| `proxy/provider_adapter.go` 的 `providerAttempt.execute` | 先在模拟传输前校验路由、资源、授权、价卡、地域及实发模型。跨平台与付费分别要求授权，禁止因真实通道关闭而转入其他出口 |
| `proxy/personal_responses.go` 的 `personalResponses.send` | 只对个人模拟推理检查选择、撤权和会话版本。目录查询、刷新不按推理扣款。退出、移交或切换后旧身份不能开启新请求 |
| `proxy/openai_responses_ws.go` 的 `openAIResponsesWSPool.roundTrip`、`writeObservedResponsesWS` | 每个推理回合重新申请并复核握手身份。旧连接失效不得把原许可带到新连接，写入不明禁止透明重拨重放 |
| `proxy/responses_ws.go`、`proxy/wsrelay/executor.go` 的 `ExecuteRequestViaWebsocket`、`sendRequest` 及 `manager.go` 的 `writeMessage` | 锁外办理有时限的准入，锁内只做本地许可、连接与代次校验。现有 `beforeWrite func()` 在 `beginReadLeaseWrite` 之后且无法拒绝。应在读租约进入 writing 前允许拒绝，走 `releaseUnsentRequest` 释放 pending 和保留的读租约。拒绝不能触发重发或转 HTTP |
| `proxy/responses_ws_steer.go` 的 `handleWSSteer` 与 `proxy/wsrelay/interrupt.go` 的 `writeInterrupt` | 此处有独立写入口。先在 `state.mu` 下快照目标，锁外计次与准入，再复锁核对父响应、回合、连接与许可。取消等控制帧不扣，实际新增推理独立获准。迟到的上轮取消不能结束本轮 |
| `proxy/handler.go` 的 `classify429RateLimit`、`Apply429Cooldown` | 真实 429 的账户、模型和窗口冷却优先。旧模式及未加入新策略的渠道保持原行为，1.7 按渠道分类。1.8 遇订阅限制暂停并提示检查应用用量，不从 429 单独推断整户耗尽或重置时刻 |

**共同故障规则。** 不持调度锁、WS 写锁或回合锁等待数据库、刷新、网络重建和额度。许可须绑定尝试、单一写入目标及短有效期。进入写锁前完成同步授权，在锁内校验并一次消费本地许可，禁止共享或复制。若锁等待期间过期或目标变化，在底层调用前阻止写入，锁外凭确定未发证据结清，重新预留。已有读租约进入 writing 时，`cancelUnsentReadLease` 无法安全撤销，必须走写入完成或隔离路径。版本切换应阻断旧许可并排空或隔离未决写入，不能只靠配置广播。

C4 至少区分确定未发、已发且明确拒绝、写入结果不明、下游已提交、工具副作用不明。只对符合 1.1–1.6 条件的原生 HTTP 过期 401 执行同身份刷新恢复。429 区分模型、账号、钱包、订阅和应用范围。手动路由不自动迁移，强绑定不换目标，软亲和在授权合格集内使用。权限拒绝、未知写入、已提交 SSE 或无法确认的副作用不透明重放。每次合法重选共享原截止时间，明确未收费仍须有结算证据。

**底层验证。** 在模拟传输和 WS 最终写入点独立记录许可 ID。逐条断言每次推理写入对应一次成功的 BeginSend，每份许可最多写一次。允许已获批后可证中止而零写，单列未确认状态。队列满、凭据变化、授权撤销、写锁等待过期、上游收到后断开、重建与 HTTP 回退各注入故障。拒绝后写入、重复释放、遗留 pending 或读租约均为 0。

### 测试与验收

- 新增 `auth/quota_pacer_test.go`、`database/quota_budget_test.go`，扩展 `proxy/quota_attempt_test.go` 以及 WS 重发测试。两个实例各发 50 个并发请求争最后一份预算，重复 100 轮，每轮恰好 1 次获准，半扣、重复发送和负活动数均为 0。
- 同一尝试重复预留、BeginSend、完成和取消各 10 次。最多 1 次写网络、1 次释放。注入崩溃、晚到、租约丢失、跨代退款和账本不可用，未知已发自动退款 0 次。
- 固定同层无绑定、信用充足、权重 5:12:18，连续 3,500 次分配应为 500/1,200/1,800。并发 1、持续速率 5/h 时检验初始信用加累计释放上界。模拟任务 20 秒时三号初始并发 1/1/1，300 秒时 1/2/2。
- 覆盖上述矩阵及三引擎、四旧模式、无会话、绑定与固定号。可控模拟上游实发均可关联唯一成功 BeginSend，未获准发送 0 次。所有等待在虚拟 30 秒内结束或取消。真实成本突增时允许已发低估形成债务，债务未弥补前不得透支。

## 第四阶段　168 小时容量预测与滚动调度

**实施状态**　[第四阶段记录](DEVELOPMENT_PROGRESS.md#stage-4)、[D1 独立审查](DEVELOPMENT_PROGRESS.md#stage-4-review)和[运行边界](PROJECT_CONTEXT.md#rolling-plan)列出实际测试与未验收项。试点独立开关为 `CODEX_QUOTA_PLANNER=1`，仅在已选 `quota_paced` 时生效。不开启管理界面或真实渠道。

**目标与依赖**　复用第三阶段的预算推进、报价和准入纯函数，提前识别重置之间的容量不足。规划器只能在实时可发的候选中调整排序，不能改变余额、权限、冷却或等待时限。

**多渠道增量（4.1–4.5）。** 在 `auth/quota_planner.go` 中先按可替代模型集和地域拆需求。手动及不可迁移流量锁定目标，不参与跨平台调配。按 168 小时预测可用订阅、确认的 Kilo 到期额度、限流与剩余付费预算。自动策略可按订阅优先、预计边际成本或首字延迟排序。综合策略在合格集合内最小化归一化成本、P95 首字、错误率、未来缺口和迁移代价的加权和，权重非负且和为 1。缺汇率时禁止跨币比价，估值绝不改变原币账本。计划过期回退到同一授权集合的确定性排序。新增缺口、余额未知、Kilo 权益到期、禁付费四类回放，输出各渠道流量、原币费用和未满足量。每类 100 次结果一致，违规回退 0 次。原三账号离线基线单独保留。

**个人授权增量（4.1–4.5）。** `Replay` 和 `Build` 按确认的订阅主体去重，区分应用上限与共享额度。只计当前选择、权限有效且预算可信的个人容量，其他已保存账号仅供本人查看。计划携带映射与选择版本，退出、授权失效或移交时立即失效，重算前拒用旧计划。增加别名重复、移交、切换、429 不明重置和无短窗回放，各 100 轮。重复容量、未授权分配和预测触发的自动切号均为 0，原 14 天固定夹具结果不变。

<a id="forecast-work"></a>

### D1 需求、亲和命中与缓存收益

从 C1 的尝试生命周期和 C5 的选择事件分桶。按模型、协议、窗口和授权范围记录逻辑到达、首次写入、额外写入、未发、写入不明及服务时间。使用明确分母。100 次到达中有 10 次在写前拒绝，另外 5 次合法重发，应得 100 次需求、90 次首次发送和 95 次总发送。每个已发逻辑请求的尝试倍率为 95/90，每次到达对应的实发量为 95/100。预测先计需求再估算服务所需的重试开销，不能因历史拒绝主动削减需求。

在 `quota_demand_bucket` 保存可比较样本的分子、分母和未知数量。亲和命中率按实际复用次数除以有可用偏好的选择次数，缓存比例按同一批可信记录的缓存输入数之和除以输入总数。分母为零显示未知。回放 10 次可复用机会命中 6 次，可信输入 1,000 中缓存 800，应分别显示 60% 和 80%。缺失、冲突与估算另列，不能拿命中率代替节省费用。只有价卡、模型和对照条件一致时才展示估计收益，不能据此增加信用。

### 开发任务与算法

- [ ] **4.1 建立需求序列。** 复用 `proxy/quota_demand.go` 现有 `recordArrival`、`withQuotaArrival`、`QuotaWire.RecordAttempt`，结合 C1 许可与实发结果统计分时段有效到达、实际发送、超时、取消、拒绝、服务时长和尝试倍率。复核 HTTP 和 WS 每一逻辑回合只在第一次重试循环前记一次到达，不重复埋点。使用路由可达集合、模型成本类和绑定类型分组，避免用成功量代替需求。
- [ ] **4.2 预测。** 新增 `auth/quota_forecast.go` 的 `ForecastDemand`。回归模式首次先验 30/h，此后用最近完整 4 小时到达均值。生产候选叠加同星期时段、近期趋势与已知批次。以历史尝试倍率换算推理负载，先为不可迁移需求分配容量，再规划自由请求。同一主体不能对不同分组重复提供全部余额。计算常态、流量上升、成本增加、账号失效场景，保留预测输入时间，禁止读取未来实测。
- [ ] **4.3 分段回放。** 新增 `auth/quota_simulator.go` 的 `Replay`，复制两窗余额和信用、在途、重置时刻、轮询累积值、序列号与配置版本。按重置、需求变化、维护和冷却边界分段，近期按事件细算，远期可按小时筛选，再用精确到达和 30 秒截止复核候选。输出每段需求、可发量、缺口、限制窗和预留理由。
- [ ] **4.4 选择计划。** 新增 `auth/quota_planner.go` 的 `Build`。对 k ∈ {0,4,8,12,14,15,16}，每 16 次到达中均匀安排 k 次“周重置早者优先”，其余用平滑加权轮询。序号 n 从 0 开始，满足 ((n mod 16) × k) mod 16 + k ≥ 16 时使用前者。依次最小化常态超时、压力超时和 k。比较固定周重置优先与 k=0 两组基线。这里的周重置顺序独立于已有 reset_5h_first。
- [ ] **4.5 发布与回退。** 新增 `auth/quota_plan_store.go` 的 `PublishPlan`、`CurrentPlan`，在 `main.go` 后台启动并随 Store 停止。模拟每 4 小时重算，只执行首段。试点从 10 分钟重算开始，合并重置、429、账号失效和成本突变触发。预测超时、数据过旧、策略版本不符时退回适用的实时准入与固定排序，原双窗主体优先周重置较早者。账本异常仍停止强制发送。

### 数据库、并发与风险

新增 `database/quota_plan.go`。用 `quota_demand_bucket` 保存分桶计数和去重批次，`quota_plan` 保存池、版本、策略代次、输入时间、起止时间、k、常态与压力缺口，`quota_plan_segment` 保存分段结果。发布者持有带递增任期的租约，事务校验任期与策略代次，仅允许新版本替换旧版本。实例读取不可变快照，无请求内整周回放。多实例分频序号按池和计划协调，记录实际早重置选择比例；严格回放使用单一全局序号。

有限候选无法保证全局最优。低估、峰谷错位、强绑定和真实成本尾部可能使预测劣于简单排序。记录每次预测与实际偏差，缺历史时保持保守基线。若固定周优先持续更好，保留简单策略，后续单独评估分段联合优化。

### 测试与验收

新增 `auth/quota_planner_test.go`、`auth/quota_simulator_test.go`，用注入时钟和固定标准任务复刻方案夹具。三账号同层，无外部消耗，立即确认，短窗/长窗初始已用及距重置小时分别为 A(70,2；60,100)、B(72,3；37,48)、C(40,4；49,40)。每任务 0.5/0.05 pp，目标 90/85%，初始信用 1 次、上限 2 次，服务 20 秒，每 120 秒到达一次，共 336 小时。

| 策略 | 前 48h A/B/C | 发出 / 选号超时 | 最大已发等待 | 短窗峰值 | 各自首个完整周末 A/B/C 已用百分比 |
|---|---|---|---|---|---|
| 双窗平滑加权 | 136/718/586 | 9951 / 129 | 30 秒 | 89% | 84.90/84.85/84.85 |
| 双窗周重置优先 | 1/720/719 | 10080 / 0 | 0 秒 | 89.5% | 84.95/84.95/84.95 |
| 双窗滚动 | 16/703/721 | 10080 / 0 | 0 秒 | 88.5% | 84.80/84.75/84.75 |

- 三组均核对 201 次短窗、6 次周窗独立换代。基线每 10 分钟采样共 2,016 点，按脚本精度比较全部一致。逐次断言两窗严格低于目标、信用不透支、到达 = 发送 + 超时 + 期末待处理。
- 第 48 至 100 小时需求 1,560。最后一笔截止距第 48 小时 51.975 小时。按每窗 floor(B + (R−B) × Δt/T) 求周窗上界，原策略 363+526+542=1,431，滚动 483+526+552=1,561。前 12 次规划选 k=15，随后 k=0，禁止硬编码切换时刻。
- 预测 28/h、实际 30/h 时滚动超时 104，加 2/h 压力情景后 0。关键区间升至 31/h 时分别 51、35。每日 24/36 峰谷交替时滚动 266、固定周优先 247。预测范围 12/24/48/72/168 小时对应 101/74/0/0/0 次。以上只验算法一致性。
- 两个规划者交替抢租约 100 次，过期任期覆盖新计划 0 次。计划过期、崩溃、重算超时各验证一次，预算绕过 0 次。100 个主体、168 小时、30/h 固定夹具下，规划 P95 耗时目标小于重算间隔的 10%，记录 CPU 与内存峰值。

## 第五阶段　管理后台、实时监控与跨实例配置

**目标与依赖**　把前四阶段策略和指标接入现有管理端。管理员应可回答某账号为什么被选中、为什么需要等待、何时可能触线以及计划失效后使用了什么策略。

**本地实现说明（2026-12-27）。** [本轮证据](DEVELOPMENT_PROGRESS.md#stage-5)、[独立复核](DEVELOPMENT_PROGRESS.md#stage-5-review)与[运行条件](PROJECT_CONTEXT.md#admin-runtime)记录实际状态。策略和模式通过 `/api/admin/quota/policy` 一起保存。账号页按需请求扩展投影。个人自托管在账号、设置页提供单独说明，实际控制由所有者在本机启动 `personal_oauth dashboard`。该窗口仍使用 1.8 私有客户端，普通后台不代理所有者请求。预测中的可发量是已知需求在模型约束下可完成的尝试数。没有报价、观察记录或有效计划时显示未知或回退。

**多渠道增量（5.1–5.6）。** 在 `admin/handler.go` 和现有 `admin/provider_routes.go` 暴露资源、能力、路由预览、版本冲突与审计接口。扩展 `frontend/src/pages/Accounts.tsx`、`APIKeys.tsx`、`Settings.tsx`，提供六类渠道筛选、密钥轮换、别名、手动锁定、自动候选、付费与地域授权、原币日月上限。显示 Kilo 权益及到期时间、余额来源及新鲜度、各渠道成功率、P95、预测缺口和逐项排除原因。预览不实发、不计费。双实例轮换与撤权冲突返回 409 或等价错误，旧版本不能新发。六类渠道权限用例全部通过，越权读密钥和预览扣款 0 次。

**个人授权增量（5.1–5.6）。** 在 `admin/personal_oauth.go`、`frontend/src/api.ts`、`Accounts.tsx` 和 `Settings.tsx` 区分原有 OAuth 与“个人自托管”。提供 `Continue with ChatGPT`、新增账号或工作区、选择、重授权、查看移交状态、退出与远端撤销提示。按[官方交互指南](https://developers.openai.com/siwc/ui-ux-guidelines)首次启用订阅时说明费用来源，持续展示当前注册的稳定标签、主机、有效权限和用量管理入口。限制原因区分缺授权、未移交、结果未知、撤销未确认及预算未知。界面不接收令牌或完整回调地址。两管理会话并发切换 100 次，过期版本全部拒绝，跨所有者可见记录和浏览器持久化令牌均为 0。

<a id="admin-work"></a>

### E1–E5 后台交付顺序

共用 5.1–5.3 的鉴权、配置版本和同步契约。先交付 E1 与 E5 的只读查询，再做 E4 预览，最后开放 E2、E3 的显式确认与 E1 的编辑。每批复测越权读、过期提交和界面状态。资源管理沿用 Codex2API 后台，用户套餐与设备管理仍归独立管理中心。

| 工作包 | 既有落点和交付 | 专项验收 |
|---|---|---|
| E1 六类资源 | `Accounts.tsx`、`APIKeys.tsx`、`admin/provider_routes.go` 展示资源、真实主体、来源、地域、能力、余额年龄及授权 | 一份订阅的两个注册不增加容量，普通 Key 看不到个人注册，跨域轮换不能继承旧授权 |
| E2 模型变化 | 基于 `providerModels` 的静态目录版本比较新增、移除、能力变化及影响的别名和价卡。逐项审批，保留旧版本 | 新模型自动获权 0 次。移除或降级使相关自动候选失效，未授权不得触发真实模型发现 |
| E3 原币价格 | `ModelPricing.tsx` 及拟新增的价卡版本存储，按平台、产品、实际计费模型、币种、阶梯、输入、缓存、输出、计量精度、生效时间、来源与核实状态管理 | 用 A4 合成账单预览变更差值，拒绝重叠生效区间。草稿不参与强制付费，已预留尝试按锁定版本结算，旧账不重算 |
| E4 调度预览 | 拟新增 `POST /api/admin/provider-routes/preview`，复用 `ExplainRoute` 与只读 `Preview`。保留现有 GET/PUT 路由及推理入口 409 `provider_preview_only` 语义 | 同一快照重复预览 100 次结果一致。网络调用、刷新、占槽、计次、预留、游标推进、写绑定和预算变更均为 0 |
| E5 决策和预算 | `SchedulerBoard.tsx`、`Operations.tsx`、`GetAccountLiveState` 和 5.4 预测接口，展示 C5 原因链、受限维度、未知用量、未决年龄、可发时间、策略版本和预测退回原因 | 以禁付费、余额未知、信用不足和策略失效夹具核对主因，脱敏后仍能区分限制来源，未授权候选泄露 0 次 |

**预览契约。** 只接受已授权的 `key_id`、精确别名、期望版本、有限能力集、输入桶和推理档。拒绝正文、密钥、任意头和上游 URL。先判访问范围，再检查版本。返回 `preview_only=true`、路由和策略版本、决策及可见候选的 `action/reason/source/wait_ms`。等待不可估时返回 null，旧版本返回 409。实发必须重新校验，预览不签发许可。

### 开发任务与配置

- [ ] **5.1 配置契约。** 扩展 `admin/handler.go` 的 `GetSettings`、`UpdateSettings`、`updateSettingsReq`，以及 `database/postgres.go` 的 `GetSystemSettings`、`UpdateSystemSettings` 和 `main.go` 默认设置。引入刷新预检与重放开关、quota_mode、短长窗目标、误差准备、突发上限、样本有效期、排队上限、预测范围、重算间隔、压力情景、回退策略和生效主体。缺省值保持旧行为。

| 配置 | 允许行为 | 冲突处理 |
|---|---|---|
| off | 原四模式，无新增准入 | 禁止与 quota_paced 同时提交 |
| observe | 原调度照常发送，影子预览、成本与预测 | 不允许写正式余额，不把影子估算当真实超时 |
| enforce | scheduler_mode=quota_paced，启用统一双窗准入，规划独立开关 | 要求映射、可信先验、账本及实例版本就绪。冲突返回字段级错误 |

- [ ] **5.2 处理单位和覆盖。** 界面以 90、85 显示百分数，设置接口按 0.90、0.85 传输，账本内部使用 pp。目标在 (0,1]，突发与样本期为正，等待不超过 30 秒。显示账号、组、全局有效阈值来源，服从更低暂停线。强制模式拒绝余额顶替和忽略窗口等冲突。无有效报价或快照不得展示为零成本或满额度。
- [ ] **5.3 配置同步。** 扩展 `database/scheduler_outbox.go` 的 `GetSchedulerRuntimeSettings`、`insertSchedulerOutboxEventTx` 和 `auth/scheduler_outbox_consumer.go` 的 `reloadSchedulerSettings`，同步模式、原配速字段、新策略及版本。当前重载仅涵盖部分配置。事务提交后发布不可变配置，重启全量加载，漏事件按版本补拉。强制准入事务拒绝旧版本，防止滚动升级时旧进程绕过。
- [ ] **5.4 实时接口。** 扩展 `admin/account_live.go` 的 `GetAccountLiveState` 与 `auth/store.go` 的 `GetAccountLiveUsageSnapshot`。新增 `admin/quota_plan.go` 的 `GetQuotaForecast`、`GetQuotaDecisions`。沿用后台鉴权和可见账号过滤，批量读取、分页，限制查询跨度。返回每窗 U/P/R/B/q、快慢速度、目标速度、样本年龄、预计触线、瓶颈、可发时间、权重、有效并发、实例策略版本与规划有效期。
- [ ] **5.5 前端。** 更新 `frontend/src/pages/Settings.tsx`、`frontend/src/pages/Accounts.tsx`、`frontend/src/api.ts`、`frontend/src/types.ts`、`frontend/src/hooks/useAccountLiveState.ts` 的 `useAccountLiveState` 和 `frontend/src/lib/accountLiveState.ts` 的 `mergeAccountLiveState`。新增 `frontend/src/components/QuotaForecast.tsx`，展示未来 168 小时需求、可用容量、缺口、重置点与压力对比。补齐 zh、zh-TW、en、ja 四份翻译。按版本合并局部响应，旧响应不得覆盖新值。
- [ ] **5.6 决策原因。** 将限制原因编码为 short_credit、long_budget、stale_sample、concurrency、auth_wait、upstream_cooldown、pinned、plan_fallback 等，显示主因和可选次因。区分本地等待与上游拒绝。统计刷新合并率、实际 OAuth 次数、排队 P95、发送/成功/超时数、提前触线分钟、重置结余与预测偏差。指标标签仅使用有限枚举。

### 数据库、并发与风险

新增单例版本化 `quota_policy` 和按实例记录能力、配置版本、最近心跳的 `quota_instance_status`。既有 scheduler_mode 与策略通过同一事务和期望版本写入，冲突返回 409 并重新加载。沿用配置事件表。决策明细用有界采样，仅存脱敏原因和数值，默认最多保留 7 天，未决账本不随采样清理。普通 Key 接口不得暴露其他订阅信息。新旧实例混用时强制模式保持关闭，先隔离不支持当前版本的实例。

### 测试与验收

新增 `admin/quota_settings_test.go`、`admin/quota_plan_test.go` 与 `frontend/src/lib/quotaPacing.test.mjs`。使用模拟接口验证设置保存、空样本、过期、债务、计划回退和权限拒绝。

- 3 个实例连续变更 100 次，正常事件链路配置收敛 P95 ≤ 5 秒，丢事件后 60 秒内补齐。旧版本准入成功 0 次。两个管理员同时保存同一版本，仅 1 次成功。
- 4 种旧模式和新增模式均可读取、保存、重启恢复。非法组合拒绝率 100%，无部分写入。90%/85% 往返转换无百倍误差。兼容缺字段的旧接口响应。
- 100 个可见账号、每页 50 行、10 个并发管理查询，预热后 1,000 次请求 P95 ≤ 500 ms，查询触发预算变化 0 次。未授权数据泄露、日志凭据和正文命中均为 0。
- 前端类型检查、单元测试和构建全部通过。桌面与窄屏人工检查四种语言，确认图表时区、未知值、单位、长标签和管理员权限。

## 第六阶段　综合验证、灰度与回滚

**实施入口**　[第六阶段记录](DEVELOPMENT_PROGRESS.md#stage-6) · [F1 支持矩阵](PROVIDER_ACCEPTANCE.md) · [F2 演练与离线判断](QUOTA_ROLLOUT.md)。里程碑按原量化门槛验收，模拟链路、真实供应商和桌面端分开判定。

**目标与依赖**　前五阶段分别通过单元和集成验收后，用模拟上游验证完整链路、容量边界和故障恢复。实际部署另行审批，本计划不执行部署。测试不使用真实用户凭据或付费上游。

**多渠道增量（6.1–6.6）。** 将 1.7 的六类渠道矩阵纳入 CI、双库迁移、滚动升级和撤权测试。逐渠道验证手动与自动、HTTP/SSE、模型和工具支持清单。未开放能力必须明确拒绝。先灰度手动别名，再开放自动候选，最后单独授权付费回退。越权出域、串钥或未经许可扣费立即停用相关资源。回滚先关闭付费及跨平台路由，再撤销新增别名、排空在途并对账，旧账号与未结算账目保留。

**个人授权专项（6.1–6.6）。** 将 O01–O05 纳入隔离 CI 与 Linux 竞态测试，用 Windows 隔离用户和本地临时 Linux VM 演练浏览器回调、SSH 移交、断线恢复、重启、轮换、退出、关闭开关及旧版读取。每种拓扑连续完成 3 轮，核对受保护存储、网络目的地和脱敏审计。必测项通过率 100%，秘密泄漏、错号发送和并发双写均为 0。模拟、真实官方授权、桌面端证据分列。真实授权或外部调用须单独获准，未测项不得宣称兼容。

<a id="release-work"></a>

### F1–F2 联合验收

| 工作包 | 证据 | 阻断条件与回退 |
|---|---|---|
| F1 供应商协议 · 6.1–6.2、6.5–6.6 | 固化 B2 六行矩阵与 A 的字段样本，按版本列明支持、明确拒绝、未验证。自有夹具进 CI，独立 RelayKit 对照结果另附。逐条比对最终载荷、角色、工具、续链、终态、原始用量与计价。关联 O01–O05、D01–D11 中的适用场景 | 关键语义未解释差异、丢用量、错误身份、静默扩大协议权限任一发生即停相关新增路径，保留原受支持路径。未测不得标兼容 |
| F2 许可与结算 · 6.2–6.5 | 对六组写入口逐项关联逻辑 ID、尝试 ID、许可、模拟底层写、活动释放、结算事件及逐窗覆盖。注入拒绝、重发、断流、过期、回执丢失、跨代、进程重启、旧实例混跑和影子队列故障 | 未许可写、同许可多写、重复计次、部分扣减、未知自动退款、已提交重放、未授权付费均须为 0。异常先停新增付费和跨平台发送，再隔离受影响主体，排空并对账 |

**分开验收。** 先完成模拟传输与双库故障演练。真实出口须另核实地域与目标地址、出站策略、凭据范围、协议能力、可执行计费上界和账单证据，按授权分批实测。适用订阅需完整长窗观测，无对应窗口的资源按其实际权益或账单周期核对。资料不全维持预览或模拟。运营后台、真实供应商和桌面端的结果不得互相代替。

### 开发与验证任务

- [ ] **6.1 固化环境。** 基于 `.github/workflows/pr-check.yml`，准备 Go 1.26.12、支持 race 的环境、Node 24、独立 PostgreSQL 和 Redis、临时 SQLite。通过测试环境变量 CODEX2API_TEST_POSTGRES_DSN、CODEX2API_TEST_REDIS_ADDR 注入隔离服务，并分别设置 `QUOTA_TEST_POSTGRES`、`PERSONAL_TEST_POSTGRES` 和 `PERSONAL_TEST_REDIS` 运行新增专项。检查依赖测试未因缺环境跳过。记录提交、依赖版本、CPU、内存、数据库连接数、时钟、种子及开关。
- [ ] **6.2 建立端到端夹具。** 新增 `proxy/quota_integration_test.go` 的 `TestQuotaEndToEnd`、`database/quota_recovery_test.go` 的 `TestQuotaCrashRecovery` 和 `auth/quota_benchmark_test.go` 的 `BenchmarkQuotaPreview`。以模拟 OAuth、模型 HTTP/SSE、WS、WHAM 和注入时钟覆盖完整请求。重放第 1–5 阶段验收矩阵，复核 `ExecuteRequest`、`sendRequest`、`Settle`、`reloadSchedulerSettings` 的边界。
- [ ] **6.3 回归与故障。** 对普通、固定、粘性、强续链、无会话、流式和 WS 重连逐一注入超时、401、429、接收后断开、错误工作区、数据库故障、Redis 分区、规划主实例退出及重启。随机打乱回调顺序，验证取消传播、无死锁、无重复计次、无错误身份重放。单独复测 `SetMaxRetries(0)` 与重启时默认回退 2 次的基线差异，测试显式锁定重试预算，避免误判。
- [ ] **6.4 双库迁移演练。** 本阶段不新增业务表。验证从基线升级、重复执行迁移、旧配置兼容、备份恢复和禁用新模式后的旧版本读取。核对每主体两窗、未决尝试、活跃租约与策略版本。演练从 reserved、sending、已提交但回执丢失三个位置重启。未知已发保留至对账，禁止通过恢复旧快照重新发放信用。
- [ ] **6.5 输出验收包。** 见 `docs/QUOTA_ROLLOUT.md`，保存执行命令、报告位置、基线对比、已知限制、值班检查点与回滚步骤。每次发布保留脱敏测试摘要及未解决差异。

- [ ] **6.6 官方 Codex 桌面端专项。** 按下文在隔离的 Windows 测试用户下完成接入、真实客户端回放、故障注入与恢复。将脱敏证据纳入 6.5 验收包，作为桌面端灰度前置检查。

### 6.6 官方 Codex 桌面端接入与兼容性验收

**适用范围**　以下是实施后的测试步骤，当前未执行。使用官方桌面端、临时 Git 仓库和连接模拟上游的测试网关，记录 Windows、桌面端、网关版本及生效策略。先用旧模式建立对照，再用同一组任务验证 `quota_paced`。保留原用户的登录、项目权限、MCP、沙盒和审批设置。参考 [OpenAI 网关接入指南](https://learn.chatgpt.com/docs/enterprise/connect-to-a-gateway)、[网关接口](API.md)和 [Responses 兼容性说明](RESPONSES_COMPATIBILITY.md)。

#### 接入准备与鉴权边界

1. 在测试网关管理后台创建仅允许测试模型、测试组的下游 API Key。通过 Windows 测试用户的环境变量界面设置 `CODEX2API_KEY`，值为该 Key。桌面端配置中只填变量名。不得使用管理员密钥或订阅账号 AT/RT，不将密钥写入仓库、命令历史、截图或验收日志。
2. 确认网关地址包含一次 `/v1`，例如 `https://gateway.example.com/v1`，不要再追加 `/responses`。仅同机回环测试可用 `http://127.0.0.1:8080/v1`。用测试 Key 请求 `GET /v1/models`，选取客户端已识别且网关授权的模型 ID。自定义别名需另验 Codex 模型目录及能力元数据，仅列出 ID 不足以证明可用。
3. 下方示例只验证网关 Key 作为 Bearer 的测试链路。若部署将推理发往 `chatgpt.com/backend-api/codex`，按官方指南另验 ChatGPT 登录、用户凭据转发及工作区策略。账号池代选凭据无法证明已转发登录用户身份。未验证时不得宣称该登录链路兼容，也不要把个人登录令牌填入网关 Key 字段。MCP、插件及云端功能各自验权。
4. 1.8 仅负责网关上游个人授权。D01–D11 继续验证原桌面端链路。另用隔离测试身份将下游测试 Key 显式绑定模拟个人注册，复测选中 A、切换 B、退出 B 和已提交 SSE 断开。桌面端接收上游凭据、旧续链转到 B、静默付费均为 0。若客户端需要不受支持的 WS、压缩或工具，明确记录能力缺口，禁止自动改走旧协议。不得以该专项替代桌面端自身登录验收。

#### 两种接入方式任选其一

**方式 A，桌面端界面。** 打开 Settings → Model Providers。已有网关时选 Switch provider。若版本及管理策略允许添加，选 Add → Gateway or custom provider，名称填 Codex2API，Base URL 填上述网关地址，Authentication 选 Environment variable，API key environment variable 填 `CODEX2API_KEY`。启用 Set as current provider 并保存。受管设备遵守管理员配置。

**方式 B，手动配置。** 测试用户获准自行配置时，先备份 `%USERPROFILE%\.codex\config.toml`，再合并下例。替换域名及模型占位符。顶层两项放在第一个 TOML 表头前，已有同名键或表就地更新，保留其他设置。

```toml
model_provider = "codex2api"
model = "<网关授权且桌面端识别的模型ID>"

[model_providers.codex2api]
name = "Codex2API"
base_url = "https://gateway.example.com/v1"
wire_api = "responses"
env_key = "CODEX2API_KEY"
requires_openai_auth = false
```

**确认实际路由。** 完全退出并重启桌面端，确认当前提供商与模型，新建对话发送“只回复 gateway-ok”。按时间、脱敏 Key ID、模型和请求 ID 匹配网关入站、上游尝试及终态。确认请求确实经过目标网关。无记录时先查当前提供商、环境变量是否被进程继承、配置优先级和路径。仅看到回复或模型列表不算通过。

#### 专项用例与量化门槛

以下为拟定验收值。使用确定性模拟响应和可计数的无害工具。分别记录桌面端到网关、网关到模拟上游的传输方式，不能用上游 WS 连接证明桌面端使用了 WS。

| 编号 | 操作与注入条件 | 通过条件 |
|---|---|---|
| D01 路由与鉴权 | 新建 3 个对话。再分别用无效 Key、无模型权限的 Key 访问 | 正向 3/3 匹配目标网关和模型。两种拒绝均可定位到鉴权或权限阶段，上游推理 0 次，无静默切换 |
| D02 本地编程与工具 | 在临时仓库完成读取、修改、PowerShell 测试及 Git diff，连续 5 轮工具调用。另拒绝一次需审批操作 | 文件差异与预期一致，工具调用 ID 与结果一一对应，重复执行、越权执行均为 0。启用 MCP 时另测只读工具和拒绝授权 |
| D03 长任务与压缩 | 持续至少 60 分钟、30 轮，首轮放入唯一标记，触发至少 1 次上下文压缩，压缩后继续编辑并复述标记 | 核实实际压缩路径及终态。远程压缩需有 `POST /v1/responses/compact` 成功记录。本地压缩单列。标记、工具上下文与文件结果正确，无串话 |
| D04 HTTP/SSE | 通过 `POST /v1/responses` 完成 3 次流式请求，另测首字前取消、已输出后断流 | 正常轮次均连续且各有 1 个终态。已提交内容自动重放 0 次，取消后活动槽最终清零，未知已发不自动退款 |
| D05 WebSocket | 在支持该能力的版本启用 WS，核实 `GET /v1/responses` 升级及逐轮 response.create。分别注入发送前断连、接收后掉线、用户中断 | 验证重连或明确错误。可安全重发时逐次重新准入，接收不明时盲重放 0 次，重复工具副作用 0 次。若回退 HTTP，单列结果 |
| D06 续链与换号 | 会话绑定 A 后注入 429 或预算不足。分别测试完整可重建历史、不可迁移的 previous_response_id、固定 A、共享上下文不可用 | 可迁移时在 B 上保持历史完整。固定号和不可迁移请求擅自换号 0 次。缺历史与存储故障分别核验 409/503 或等价 WS 错误，丢弃历史后静默续写 0 次 |
| D07 并发与多 Agent | 同一测试 Key 并行 5 个独立任务，各 3 轮，使用不同标记。支持多 Agent 时另由主任务启动 2 个隔离子任务 | 15 个轮次全部可追溯，交叉取消、串话、重复计次均为 0。子任务结果独立且正确汇总。普通并行对话不替代多 Agent 验收 |
| D08 刷新与重放 | 让 5 个已准入 HTTP 请求同代过期，屏障确保均已发出，延迟一个旧 401，取消一个等待者。模拟换发首次成功 | OAuth 1 次，旧 AT 推理 5 次，新 AT 推理 4 次，未取消任务全部完成。旧代次处罚、重复逻辑计次、额度重置均为 0。已提交流及 WS 不套用 HTTP 重放 |
| D09 手动选模 | 同一下游 Key 新建会话，按已授权的六类候选别名逐条选模，每条 3 次。测试不可用模型和固定号冲突 | 每条 3/3 命中对应模拟平台和产品，越权及静默替换 0 次。不能通过桌面端选择的别名单独标未支持 |
| D10 自动调度 | 使用自动别名，分别注入订阅容量不足、Kilo 余额未知、禁付费、价格缺失和允许付费 | 逐项核对决策、原币预留和归因，授权外发送 0 次。手动切回后新会话准确命中 |
| D11 跨平台工具与续链 | 交替测试原生和 Chat 桥接，连续 5 轮工具调用。携带不可迁移文件、父响应和已输出流触发故障 | 允许迁移的历史逐轮完整。私有引用外泄、重复工具及已提交重放均为 0 |

**判定与留证。** 每项记录版本、接入方式、测试策略、实际协议、关联 ID、期望值、实测值与结论。必测项通过率 100%，错误身份、越权、重复副作用和密钥泄漏均为 0。版本未提供或未触发的 WS、远程压缩、MCP、多 Agent 等能力注明限制和补测条件，不能标为通过。计划发布范围内的能力未验证时暂停该范围灰度。CLI、接口脚本及离线模拟仅作辅助证据。

**恢复演练。** 停止测试任务并核对未决尝试，切回原提供商或恢复测试用户备份，撤销临时 Key 并移除测试变量。重启后新建对话，确认原提供商生效、测试网关新增推理记录为 0，原有项目权限、审批与插件配置无变化。客户端恢复与下文网关回滚分别记录。

### 执行命令

以下为实施后的检查清单，Go 命令在业务根目录执行。完整 race 检查在支持的 CI 环境按现有工作流分组运行。后续新增测试必须进入 CI；测试被跳过需补跑。

```sh
go test -count=1 -timeout 8m ./...
go test -race -count=1 -timeout 12m -run 'TestPersonalOAuth|TestPersonalResponses' ./cmd/personal_oauth ./auth ./database ./admin ./proxy
go test -race -count=1 -timeout 12m ./auth ./proxy ./proxy/wsrelay ./database ./admin
go test -count=1 -run 'TestQuota|TestCodexRefresh' -v ./auth ./proxy ./proxy/wsrelay ./database ./admin
go test -run '^$' -bench BenchmarkQuotaPreview -benchmem ./auth
```

在业务仓库的 `frontend` 目录执行：

```sh
npm ci
npm run typecheck
npm test
npm run build
```

在独立方案仓库根目录执行并对照第四阶段基线：

```sh
node simulations/affinity.cjs
node simulations/dual-window.cjs
node simulations/rolling.cjs --verify
```

### 量化门槛与故障处置

| 检查 | 固定条件 | 通过条件 |
|---|---|---|
| 正确性 | 3 引擎 × 4 旧模式及新模式，双库按支持范围运行 | 测试失败 0，race 0，强制模式未授权实发、重复结算、跨窗误退款、已提交响应重放均为 0 |
| 一致性 | 3 实例共用 PostgreSQL 与 Redis，100 路并发，10,000 个逻辑请求，混入 10% 重试 | 每笔物理发送均可追溯，已结束活动槽泄漏 0，按报价超发 0，逻辑请求同规则重复计次 0 |
| 性能 | 同机型同数据，100 个主体、100 并发、固定 100 ms 模拟上游、信用充足。预热 2 分钟，稳定 15 分钟，重复 3 次取中位数 | 相对关闭新功能的同版本，观察模式吞吐下降 ≤ 5%，强制模式 ≤ 15%，强制模式准入 P95 新增 ≤ 20 ms。预算不足等待另计 |
| 过载 | 固定报价，持续 30 分钟，分别施加可持续吞吐的 0.5、1、1.5 倍 | 到达与终态及队列守恒，队列不超过配置，上限外主动拒绝，虚拟等待 ≤ 30 秒，无忙轮询 |
| 故障恢复 | 各故障点至少重复 20 次，含跨代晚到与双实例争抢 | 过期计划回退 100%，共享账本不可用期间新增强制许可 0，恢复后未知结果误退款 0 |
| 合成算法 | 三个脚本、Go 回放与相同参数 | 120 组短测、4 组长测通过，2,016 点一致，超时 129/0/0。固定样本中首次分配 legacy 5001/2499/2500、indexed 3387/3317/3296 |

统计时分别报告逻辑成功率、物理尝试倍率、本地等待超时、真实上游 429 和成本估计误差。离线 0 次超时不能代替实际灰度门槛。

### 灰度与回滚顺序

**个人授权独立回滚。** 先关闭个人推理并使选择版本失效，停止新授权和移交，排空或隔离刷新与未决转移，再禁用后台续期。核对旧账号、凭据版本和计量主体未变化。保留加密记录与回执供恢复。关闭功能不等于远端撤销，主动退出另走 1.8.5。回退旧二进制之前确认旧服务无法读取或调度新凭据，禁止将新记录改写为旧类型。

1. **准备。** 核验所有写实例支持同一策略版本，备份数据库和原配置。先上线兼容结构及关闭状态，再独立开启过期预检和明确 401 重放。若出现错误身份重放或重复处罚，立即关闭对应开关。
2. **观察。** 以完整订阅主体为单位进入 observe，至少覆盖一个完整真实长窗。对比报价、未决 P、实际消耗、提前触线、重置结余、排队和可用性。样本不足或主体未映射不得进入强制组。影子路由无法等价预测上线后的实际结果。
3. **小池。** 先启用共享双窗与周重置优先，再旁路计算滚动计划。按完整主体分组，禁止同一订阅部分流量绕开账本。建议按 1 个隔离主体、10%、50%、100% 递增，小池按主体数取整并去重。各批至少观察 24 小时和一次短窗重置，全量前至少比较一个完整长窗。
4. **扩量判断。** 与负载、模型组合相近的对照组比较。建议按 15 分钟窗口、至少 200 个有效到达统计，不足则延长采样。连续两窗业务成功率下降超过 1 个百分点、上游 429 增加超过 0.5 个百分点或排队 P95 增加超过 5 秒，暂停扩量并复核。滚动方案未减少超时或提前触线且无其他明确收益时，保留简单排序。
5. **立即中止条件。** 任一错误身份重放、报价预算超发、重复计次、旧代次误处罚、账本损坏或版本绕过均立即隔离受影响主体。规划异常只退排序，保留实时双窗。账本故障关闭相关新发送并告警，不允许切成本地独立预算。
6. **完全回滚。** 停止新准入，排空已发流或保留未决状态，保存对账快照。先将规划关闭，再经同一配置事务恢复原模式与开关，确认全部实例版本一致后恢复流量。旧模式没有双窗硬保护，仍要求硬预算的主体保持隔离。保留扩展表、失败事件和未决记录，避免直接降库。演练目标为 5 分钟内完成隔离和配置回退，未决账务另行跟踪至核销。

## 交付记录与变更控制

每阶段独立提交，记录基线、变更文件、迁移版本、验收命令、实际数值、未覆盖项和回滚验证。实施前重新核对分支及本地修改；若上游变更，先更新对应调用点和回归夹具。以下只记录本次计划状态。

| 阶段 | 当前状态 | 需提交的验收证据 |
|---|---|---|
| 1 | 1.1–1.8 审查已确认 | O01–O05 及 [1.7 离线补充](DEVELOPMENT_PROGRESS.md#protocol-b12-review)审查记录见进度页。真实资格、实机移交与回滚验收仍需独立核实 |
| 2 | 2.1–2.7 及 A1–A4 审查已确认 | [窗口重放、成本与对账误差、开关对照](DEVELOPMENT_PROGRESS.md#stage-2)及[用量证据、双库回读与独立审查](DEVELOPMENT_PROGRESS.md#usage-a14)。真实账单、完整周期及生产观测延迟待验证 |
| 3 | 本地实现与审查完成，用户已确认 | [C1–C5](DEVELOPMENT_PROGRESS.md#stage-3-review) 正式账本隔离、竞争、状态机、六组写入许可及决策证据 |
| 4 | 审查结果已确认 | [D1 审查记录](DEVELOPMENT_PROGRESS.md#stage-4-review) 需求、分段回放、双库发布与回退、Go 与 Node 固定样本、性能和竞态记录 |
| 5 | 审查已确认 | [E1–E5 进度](DEVELOPMENT_PROGRESS.md#stage-5) · [Linux 回归和竞态](DEVELOPMENT_PROGRESS.md#stage-5-review) |
| 6 | 已实施，SQLite 长测未通过，暂停灰度 | [F1–F2 进度与限制](DEVELOPMENT_PROGRESS.md#stage-6) · [验收包](QUOTA_ROLLOUT.md)。见[长测差异](DEVELOPMENT_PROGRESS.md#stage-6-load)。真实长窗、客户端和实网另验 |
