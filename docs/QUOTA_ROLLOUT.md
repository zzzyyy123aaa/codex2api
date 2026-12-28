# 双窗准入验收、灰度与回滚手册

[阶段任务](DEVELOPMENT_PLAN.md#release-work) · [本轮证据与未通过项](DEVELOPMENT_PROGRESS.md#stage-6) · [六渠道矩阵](PROVIDER_ACCEPTANCE.md) · [个人授权](PERSONAL_OAUTH.md)

**默认状态为暂停扩量。** 本手册用于离线演练和获批后的值班核验。仓库中的工具不接管实例、不修改线上开关、不创建真实出口。任何必测项缺证据、跳过或未达门槛，保持相关范围关闭。只对经过验证的区域、账号类型、模型、协议、客户端版本和负载作结论。

当前[九组长测](DEVELOPMENT_PROGRESS.md#stage-6-load)中观察和强制均未通过。常规 CI 只自动执行短测，正式验收还须执行下文的 `full` 长测。即使 CI 全绿也不得据此扩量。

## 1. 固化可重放环境

使用可丢弃的 Linux 环境，Go 1.26.12、CGO 和 GCC、Node 24、PostgreSQL 15 及其客户端、Redis 7、临时 SQLite。服务只监听测试环境回环，使用独立登录用户和空数据库。测试可能暂停 Redis、写测试数据和创建数据库，禁止复用开发或生产服务。旧版对照固定 `c5f0b276429130f336ab5c5765594893a8ef94ba`，需有该对象和对应模块依赖。工作流见 [pr-check.yml](../.github/workflows/pr-check.yml)。

从业务仓库根目录执行以下命令。预先通过隔离运行器注入测试用 `PGUSER`、`PGPASSWORD`、`QUOTA_TEST_POSTGRES`、`PERSONAL_TEST_POSTGRES` 和 `PERSONAL_TEST_REDIS`。PostgreSQL 使用回环 URL，Redis 使用 `127.0.0.1:6379`。旧的 `CODEX2API_TEST_POSTGRES_DSN` 和 `CODEX2API_TEST_REDIS_ADDR` 只在对应专项进程设置。不要把连接串写入报告。

```sh
git rev-parse HEAD
git status --short --branch
go version
node --version
date -u
nproc
free -m
psql -h 127.0.0.1 -d postgres -c 'SELECT version()' -c 'SHOW max_connections'
node --test .github/scripts/check-quota-tests.test.mjs
bash tools/quota-migration/drill.sh --isolated
bash .github/scripts/quota-acceptance.sh
go test -mod=readonly -count=1 -p 1 -timeout 20m ./...
go test -mod=readonly -race -count=1 -p 1 -timeout 20m ./...
```

先构建前端，或像 CI 一样为嵌入资源提供 `frontend/dist/placeholder`。前端在 `frontend` 下执行 `npm ci`、`npm run typecheck`、`npm test`、`npm run build`。安装隔离 Chromium 后用 `node --experimental-strip-types --test --test-concurrency=1 tests/quotaPacing.browser.test.mjs tests/providerAdmin.browser.test.mjs tests/personalDashboard.browser.test.mjs`。在独立方案仓库按[计划](DEVELOPMENT_PLAN.md#release-work)再运行三条 Node 模拟命令。保留两个仓库版本、未提交源码清单及摘要、依赖版本、UTC 时钟、并发、随机种子和环境开关。先前运行结果不能替代本次重放。

**留证方式。** 专项脚本在标准输出记录分组与通过数，`go test -json` 逐条检查，不上传原始输出。缺包、重名替代指定包、缺少指定分支、必测次数不足、失败或跳过均阻断。保留 CI 的 `quota-acceptance`、`test`、`test-race`、`frontend` 结果。仅在私有临时运行器内检查失败日志。归档使用相对位置 `<验收目录>/<源码摘要>/<UTC批次>/`，分为 `environment`、`offline`、`migration`、`load`、`desktop`、`reconciliation` 和 `decision`。只保存脱敏测试名、数值、版本、一次性关联编号、预期、实测、差异及处置。禁存请求正文、原始标识、URL 参数、凭据和数据库备份。受保护备份独立管理。

## 2. 证据与阻断项

| 范围 | 入口和核对方法 | 必须成立 |
|---|---|---|
| F1 六渠道 | `TestProviderAcceptance*` 读取版本化矩阵，按平台、产品、地区、别名及手动与自动逐项核对。另跑 `tools/protocolcheck` 的独立模块和 B2 合同 | 支持或明确拒绝可追溯。最终角色、工具 ID、续链、流终态、原始用量与计价单位不丢失。无模拟传输时预览路径仍拒绝实发 |
| F2 六组写入口 | `TestQuotaEndToEnd` 覆盖原生 HTTP 和 compact、池化 WS 和 steer、渠道模拟、个人注册。`TestQuotaEndToEndRelay` 覆盖独立 WS 中继。按每次发送记录逻辑 ID、尝试 ID、身份和工作区、许可、写、结算、活动与逐窗覆盖 | 每次物理发送恰有一份有效许可。被拒未写、已提交不重放、未知保留。重试重新准入，逻辑计次去重。固定账号、旧续链不能擅自换号 |
| 交错与故障 | `TestQuotaCrashRecovery` 双库各 20 轮，双连接竞争、乱序回执、跨代晚到。故障组重复取消、429、401、影子队列、结算失败与计划退出。缓存异常与账本不可用分别核验 | 无未经许可发送、重复结算、错窗返还或旧代处罚。超时退出可结束，过期计划只退排序。显式重试 0 和重启默认 2 分开核验 |
| 共享一致性 | `QUOTA_TEST_CLUSTER=1` 运行 `TestQuotaRecoveryCluster`。三组独立连接与缓存客户端，100 并发竞争 25 个主体，10,000 逻辑请求，额外 1,000 次重试 | 独立 Redis 见证 11,000 次唯一模拟写，11,000 次结算，22,000 次逐窗覆盖。周计次 10,000。活动泄漏与报价超发均为 0。此项在同进程中运行 |
| 回退与迁移 | [旧版探针](../tools/quota-migration/drill.sh)、`TestQuotaRolloutRollback`、`TestQuotaPolicyPostgresConvergence` | 版本单调、旧写者被拒，回读原配置，所有在途与未知债务完整。配置事务、三个 Store 的实际传播、人工隔离总耗时分别记录 |
| O01–O05 | 三次执行 `TestPersonalOAuth*`、`TestPersonalDashboard*`、`TestPersonalResponses*`。核对注册、回调、受限 SSH、凭据隔离、并发刷新、退出和旧账号 | 仅对模拟的回调和传输下结论。真实 Windows 隔离用户、真实 SSH 拓扑与官方授权分别留证，禁止推定已测 |

### 性能与过载

```sh
go test -run '^$' -bench '^BenchmarkQuotaPreview$' -benchmem ./auth
go test -v -count=1 -run '^TestQuotaRollout(Engines|Overload)$' ./auth
QUOTA_TEST_PERFORMANCE=smoke go test -count=1 -timeout 12m -v -run '^TestQuotaPerformance$' ./proxy
QUOTA_TEST_PERFORMANCE=full go test -count=1 -timeout 3h -v -run '^TestQuotaPerformance$' ./proxy
```

`BenchmarkQuotaPreview` 衡量一次纯计算。虚拟负载用真实双窗预览和测试 FIFO，在固定单价下按每秒 5、10、15 次各运行 30 分钟，目标速率每秒 10 次，队列上限 320，按下一次信用、到达或截止唤醒。逐事件校验到达数等于发送、超时、拒绝和仍排队之和。性能压测独立使用 100 个主体、100 并发、固定号、SQLite 和 100 ms 模拟传输，覆盖选择、许可、写、观测、结算与排空，不计 TLS、外层 Gin 和协议转换。

正式负载每模式预热 120 秒、稳定 900 秒，轮换顺序各 3 次，取中位数。测试环境防止磁盘写满，单轮超出容量上限或出现失败、观测丢失、信用等待等均判为无效。观察吞吐降幅 ≤5%，强制降幅 ≤15%，强制准入 P95 相比关闭新增 ≤20 ms。短测只验证工具。分别列出逻辑成功率、物理/逻辑倍率、预算等待、主动拒绝、真实上游 429 和逐单位报价偏差。无真实账单时成本误差记未测，禁止填零。

## 3. 离线判断与值班检查

**观测完整性是独立门槛。** 用同一批次每个观测器的差值填入 `ObservationDropped`、`ObservationFailed`。重启时按实例分段求和，避免计数器归零掩盖丢数。两项任一非零即暂停。分别对比应记录的需求、已完成尝试和实际行数。未对齐时 `PerformanceVerified` 必须为 false，不能用 HTTP 成功率覆盖该差异。丢弃工作项数量与丢失逻辑请求数分开记录。

```sh
go run ./cmd/quota_rollout gate-template > gate.json
go run ./cmd/quota_rollout desktop-template > desktop.json
go run ./cmd/quota_rollout gate < gate.json
go run ./cmd/quota_rollout desktop < desktop.json
```

在隔离目录保存模板并填入实际脱敏观测，模板原样执行必须被阻断。命令只读标准输入，不接收地址和秘钥。输入限制 128 KiB，字段区分大小写，不接受缺项、重复字段、额外字段、空值或多个文档。`review` 表示可交由人工复核，退出码 0。`hold` 暂停扩量，`fallback` 仅回退规划排序，`isolate` 要求立即隔离并对账，均返回非零。工具只判断输入记录的一致性，值班人员另核验来源、时间和实际执行，工具不发放权限。

1. **准备。** 冻结具名值班人、回退人和写者清单。`ExpectedWriters` 填独立编号，`Writers` 填每个编号的 `ID` 和当前 `Version`。对照管理后台策略、实例心跳和真实流量入口，排除不报心跳的旧二进制。备份原策略、路由、开关和数据库并验证恢复。`OfflineVerified`、`PerformanceVerified`、`RollbackVerified` 等根据证据填写。未验为 false。身份错误、超发、重复计次、旧代处罚、账本损坏、版本绕过、未授权付费或泄漏计数非零，立即停发。无可信计数时直接暂停。
2. **观察。** 使用原调度模式和 `observe`，完整观测至少一个真实长窗。记录 P、实际消耗、提前触线、周期结余、错误和排队，分别验证过期预检与明确 401 重放。`Subjects` 使用同一冻结批次的正整数编号，编号升序定义纳入顺序。同一主体多条绑定只计一次。`Active` 必须是已纳入的完整前缀，不接受重复或拆分。未映射或未验证的主体不进入候选。其他流量须另池隔离，禁止旧节点旁路同一订阅。
3. **逐批核验。** 完整主体按 1、向上取整 10%、50%、100% 去重推进。每批至少 24 小时并经过一次短窗重置，全量前再比较一个完整长窗。先启用早重置优先，滚动规划只旁路计算。无明确收益时保留简单排序。单独核验手动别名、自动候选和显式付费权限。真实供应商仍需另查目标地址、区域、凭据范围、价格上界与账单，缺任一项继续预览。
4. **判断退化。** `Windows` 填相邻两个窗口及各自 `Control`、`Trial`。`StartMinute` 用 UTC 分钟序号。每窗至少 15 分钟且两组各至少 200 个到达，样本不足延长窗口。使用同一模型和负载组合，`Success` 与 `Upstream429` 按逻辑到达去重，`WaitP95MS` 用毫秒。连续两窗任一项超过相应阈值则停扩，即成功率下降超过 1 个百分点、上游 429 比例增加超过 0.5 个百分点、等待 P95 增加超过 5 秒。继续单列物理尝试的 429。
5. **复查应用状态。** 通过管理后台读取 `GET /api/admin/quota/policy`，确认 `CODEX_QUOTA_INSTANCE_COUNT` 和实际清单一致。`PUT /api/admin/quota/policy` 只提交完整 `scheduler_mode` 与 `quota_policy`，带当前版本。强制模式匹配 `quota_paced`，其他模式沿用四种旧模式。409 要重新读取并人工比较，超时先查是否已经提交，禁止盲重放。所有实例刷新到相同版本后再评估下一批。结合 `/api/admin/quota/forecast` 和 `/api/admin/quota/decisions` 核查排序变化，规划不能放宽实时准入。

## 4. 回滚演练

| 相对时间目标 | 操作与确认 |
|---|---|
| 0–1 分钟 | 记录受影响主体、版本和最后发送序号。先关新增付费、跨平台回退，再撤新增别名，阻断受影响主体新准入。账本失联即停止强制新发，不能改用本机余额 |
| 1–3 分钟 | 排空已发流，未决流隔离并保留证据。逐项对照 reserved、sending、written、unknown 与终态，核对两窗代次、余额、未覆盖 P、活动槽、周计次、账单和回执。仅确认未写的许可可走未发送中止。跨代、未知和未覆盖记录继续跟踪 |
| 3–5 分钟 | 先关闭规划并核对硬预算仍生效，再经同一策略事务恢复原模式和原开关。对照写者清单、能力、实际生效版本及旧请求围栏。仍需要硬预算的主体保持隔离。五分钟计至隔离和配置回退，未决账务另跟至核销 |

**个人授权单独处置。** 关闭个人推理并使选择版本失效，停止新登录及移交，排空或隔离未决转移和刷新，再停后台续期。保留加密记录、凭据版本与回执。主动退出走独立撤销。旧服务无法调度个人凭据且原账号未改变后，才评估版本回退。

**恢复副本。** 演练仅处理回环数据库和临时目录。旧版种入合成旧账号及配置，当前版本重复初始化，经历 observe、enforce、off。SQLite 关闭且 WAL 空后复制，PostgreSQL 用 `pg_dump -Fc` 及 `pg_restore --exit-on-error` 恢复到独立空库。只在副本上启动旧探针读回，再由当前探针核对版本 3、一个活动槽、发送中和未知各一笔，短窗与长窗未覆盖量各 10 和 16。保留扩展表，禁止直接降库或用旧余额覆盖新账本。正式恢复须先核销快照之后的实际发送。

## 5. 官方桌面端证据

[6.6 原始步骤和 D01–D11 门槛](DEVELOPMENT_PLAN.md#66-官方-codex-桌面端接入与兼容性验收)须另在获准的 Windows 隔离用户下执行。`desktop-template` 生成十一项待测记录。`Version` 和 `Windows` 填数字点分版本，`Gateway` 填 16–64 位小写十六进制源码摘要，`Method` 为 `ui` 或 `toml`，`Policy` 填实际版本。`BaselineTrace` 和每项 `Trace` 填独立随机证据编号，同为 16–64 位小写十六进制，不得使用账号或密钥。

分别记录 `Downstream` 和 `Upstream` 的 `http`、`sse`、`ws`、`http+sse` 或 `sse+ws`。每项 `Measured` 使用实际计数，`Violations` 汇总该项错误身份、串话、越权、泄密、重放、重复副作用及其他违反计划的次数。仅实际通过时填 `Result=pass`，无法触发保留 `unverified`。本检查覆盖全部能力，远程压缩、MCP、WS 或多 Agent 未证实时不会给出全范围通过结论。单独保留仅支持范围与补测条件。客户端恢复后确认原提供商生效、临时 Key 已撤销、网关新增推理 0 次，并记录 `Restored`、`Revoked`、`PostRestoreHits`。网关模拟、官方授权和真实桌面端结果分别归档。
