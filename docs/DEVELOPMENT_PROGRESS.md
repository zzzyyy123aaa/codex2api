# Codex2API 开发进度

[协作指南](../AGENTS.md) · [项目上下文](PROJECT_CONTEXT.md) · [正式开发计划](DEVELOPMENT_PLAN.md)

## 当前交接点

**2026-12-28 · 第五阶段 5.1–5.6（E1–E5）审查结果已经用户确认。当前停在第六阶段 F1–F2 独立审查与性能优化中途，[此前的本地验证与演练](#stage-6)已记录，[SQLite 正式长测未通过](#stage-6-load)，暂停灰度。** [回退手册](QUOTA_ROLLOUT.md) · [协议矩阵](PROVIDER_ACCEPTANCE.md) · [第五阶段复核](#stage-5-review)。新增能力默认关闭。

- 业务分支 `main`，二开起点为 `c5f0b276429130f336ab5c5765594893a8ef94ba`。方案版本 `f7d2ec3811ac9695d7662e9361d7f8c9f65bf53c`。首次分析已读方案 README、CODEX_PROMPTS、7 篇文档和 3 个模拟程序。源码依据、流程及新增开关见[项目上下文](PROJECT_CONTEXT.md)。
- 本次设备迁移快照包含 `AGENTS.md`、三份项目文档、业务源码、前端和自动化测试。原始上游与独立方案仓库均保持不变。当前快照用于接续开发，验收项仍按证据和正式签收记录勾选。
- 本轮已改动观测分批写入与故障隔离、SQLite 预编译及许可合并提交、PostgreSQL 授权锁与写并发、恢复索引、分组权限和 Spark 分账。双库长测入口为 `QUOTA_PERFORMANCE_DRIVER=sqlite|postgres`（二选一），配合 `QUOTA_TEST_PERFORMANCE=full`。三套离线模拟已复跑。短测仍出现观测丢失、超时和强制准入延迟超标，临时虚拟机还遇到编译内存不足，迁移前最后一轮短测已中断。
- 恢复时先复核最后的索引迁移、取消与整组回滚测试，单独编译测试二进制。在隔离 Linux 环境按原门槛对 SQLite 和 PostgreSQL 各跑九组正式长测，补完整回归、竞态及专项 CI，记录失败和跳过项。以下早期验证仅对应当时的版本。本次尚未完成复验，保持 `PerformanceVerified=false`，不灰度、不部署。
- 使用仓库外独立 Go 1.26.12、MinGW、临时 PostgreSQL 与 Redis 工具。仅在测试进程设置路径和环境变量。1.8 新增 OIDC、OAuth2 依赖并更新 go.mod 和 go.sum。

### 1.7 接入范围

保留 Codex 订阅、Kilo Pass、OpenAI 官方 API、DeepSeek 国内 API、百炼按量 API 和火山方舟按量 API。手动指定平台和模型，自动候选只从授权集合选择。真实权益和扣费来源待核验。

### 1.8 授权范围

面向个人自托管，同一所有者可分别登记多个账号或工作区。已实现独立授权和手动选择，默认关闭。[运行说明](PERSONAL_OAUTH.md)。现有接入方式、六类渠道及本机 Codex 登录保持原状。[设计决策](PROJECT_CONTEXT.md#oauth-self-hosted) · [实施步骤与验收](DEVELOPMENT_PLAN.md#oauth-self-hosted)

## 阶段状态

| 阶段及任务 | 已验收 | 状态 | 下一份交付证据 |
|---|---:|---|---|
| 1 刷新、路由与授权 1.1–1.8 | 0/8 | 审查结果已确认，未提交 | 保留 1.8 审查与 Linux 证据。[B1–B2 独立复核](#protocol-b12-review)已确认。尚未验证真实授权、实机移交和官方撤销效果 |
| 2 观测与成本 2.1–2.7 | 0/7 | 2.1–2.7 及 A1–A4 审查已确认，未提交 | [合成回放](#stage-2)及[用量证据、队列与 Linux 复核](#usage-a14)。真实费用、完整周期和生产负载仍待独立验证 |
| 3 双窗准入 3.1–3.6 | 0/6 | 审查已确认，未提交 | [实施与验证](#stage-3)和[独立审查及 Linux 复测](#stage-3-review)。保留 F1 生产门槛 |
| 4 预测规划 4.1–4.5 | 0/5 | 审查已确认，未提交 | [D1 预测、分段回放、发布与验证](#stage-4) · [复核记录](#stage-4-review) |
| 5 管理后台 5.1–5.6 | 0/6 | 审查结果已确认，未提交 | [本地实现](#stage-5) · [复核与 Linux 证据](#stage-5-review) |
| 6 验证上线 6.1–6.6 | 0/6 | 独立复核与性能优化暂停，双库正式复验待完成 | [F1–F2 验证与限制](#stage-6) · [操作手册](QUOTA_ROLLOUT.md)。性能、真实出口、长窗与桌面端分别判定 |

### 第一阶段实施记录

| 任务 | 文件与结果 |
|---|---|
| 1.1 | `auth/codex_refresh_wait.go`、`proxy/executor.go`、`proxy/handler.go`。单次读锁取得快照，按每次发送重建请求，校验最终 Authorization 和工作区。在独立 c5f0b27 副本仅加入过期用例，`go test -run '^TestCodexHTTPRefresh$/^expired$' ./proxy` 复现 OAuth / 旧 AT / 新 AT 为 0 / 20 / 0 |
| 1.2–1.3 | `auth/store.go`、`auth/codex_refresh.go`、`auth/codex_refresh_wait.go`、`database/codex_refresh.go`、`database/codex_refresh_outcomes.go`。DoChan 合并、复用 RT 租约和提交后发布。显式失败按关联行持久化最近一轮退避，未知结果维持保护。最终 401 在写事务核验凭据，其他实例可同步已生效冷却 |
| 1.4–1.5 | `proxy/codex_auth_retry.go`、`proxy/handler.go`。独立等待取消、30 秒到期余量、10 秒等待上限，明确过期才允许同号重放。首次恢复消耗本账号唯一机会，调用方计次标识不变 |
| 1.6 | `auth/store.go`、`proxy/codex_auth_retry.go`、`proxy/retry_exclusions.go`。仅 RT 账号加载主体信息，在选号前预热并扣除已用等待时间。绑定与固定号限定预热目标，再走原有准入。索引直达仍在发送前检查 |
| 1.7 | `auth/provider.go`、`auth/provider_route.go`、`auth/store.go` 定义六类资源、权限和确定性候选排序。管理、存储、代理和测试清单见后文 |

### 1.1–1.6 自动化验证

新增 `auth/codex_refresh_wait_test.go`、`database/codex_refresh_outcomes_test.go`、`proxy/codex_auth_retry_test.go`。上游和 OAuth 均由 httptest 模拟。关闭普通换号，独立检查请求结果和并发槽位。以下计数为每组 20 个请求的断言。

| 场景 | OAuth | 旧 AT 推理 | 新 AT 推理 |
|---|---:|---:|---:|
| 预检过期 | 1 | 0 | 20 |
| 同时 401、迟到 401（分两组） | 1 | 20 | 20 |
| 一名请求取消 | 1 | 20 | 19 |
| 明确永久失败 | 1 | 20 | 0 |
| 重放仍 401 | 1 | 20 | 20 |

- `go test -c -o <临时测试程序> ./proxy` 后在 proxy 目录按 `-test.run=^TestCodexHTTPRefresh$|^TestCodexAuth` 运行 3 次，通过。包括 14 个 HTTP 场景、已提交响应、取消、鉴权分类、WS 旁路与 403/429。模型周计次夹具 40 次物理发送累计 20 次，结束后账号和 scope 占用归零。
- 隔离 PostgreSQL 与 Redis DB 15 仅监听回环地址。测试进程指定 `CODEX2API_TEST_POSTGRES_DSN` 和 `CODEX2API_TEST_REDIS_ADDR`，运行 `-test.run=^TestCodexHTTPRefreshCluster$`，双 Store、两个独立 Redis 客户端共享 PostgreSQL，100 轮 × 6 组 × 20 请求通过。最初逐组新建连接造成端口耗尽，改为复用服务和连接，逐组独立账号、Store、屏障与断言。无上述环境变量时测试跳过。
- `go test -count=1 -v -run TestCodexRefresh ./database` 指向隔离 PostgreSQL，SQLite 与 PostgreSQL 事务、重复提交、同 RT 多行、重启退避及加密兼容用例通过。auth 覆盖首个等待者取消、超时、缓存写失败、RT 不变、仅 AT、管理替换、停用、未知结果保护和默认 3 次 OAuth 网络尝试。
- `go test -count=1 -timeout 8m ./auth ./database ./proxy ./proxy/wsrelay ./admin` 首次回归出现 WS 连接失败和 CPU 计时失败。释放端口后增加 `-skip '^TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates$'`，五包通过。独立 c5f0b27 同样报 process CPU timer unavailable，`proxy/perfstat/cpu_other.go` 在非 Linux 平台明确不支持该计时。没有修改或放宽原测试。
- Windows 组合运行 `go test -race -count=1 -run 'TestCodexHTTPRefresh$|TestCodexRefresh|TestModelRequestQuota|TestCodexAuth' ./proxy ./auth ./database` 时 ThreadSanitizer 多次报 failed to restore address 并中止，不能记为全量通过。以 `go test -race -c` 编译 proxy 后，每个 HTTP 子场景使用独立测试进程，14 项均通过，边界与模型计次组也通过。最终补强断言后，`go test -race -count=1 -timeout 4m -run '^TestCodexHTTPRefresh$/^quota$|^TestCodexAuth|^TestCodexRefreshWait|^TestCodexRefreshOutcome' ./proxy ./auth ./database` 三包通过。双实例 100 轮为普通构建。

### 第一阶段独立审查 · 2026-12-25

基线为 c5f0b27 和本地第一阶段未提交变更，复查范围包括六份已有 Go 文件、六份新增 Go 文件，以及相邻的 RT 租约、冷却恢复、失败分类、计次与选号代码。此轮没有修改开关默认值或引入第二阶段逻辑。

| 风险与证据 | 修复和复测入口 |
|---|---|
| OAuth 进行中管理员替换凭据。原永久失败、未知响应两条路径均会把替换后的账号标成异常。新增用例在修复前两个分支都失败 | `auth/codex_refresh.go`、`auth/codex_refresh_wait.go`、`database/codex_refresh_outcomes.go`。开启第一阶段功能时，以发起快照约束失败写入，数据库核验代次、主体、工作区与 AT/RT，内存再次比对。结果未知仍保留旧 RT 消费保护。复测 `TestCodexRefreshWaitReplacementDuringFailure` |
| RT 不变且新一轮已经开始，旧轮迟到的失败会写回错误退避。修复前 `TestCodexRefreshStaleFailure` 复现 | `database/codex_refresh.go` 的 Fail 与 Finish 按相同顺序锁定轮次记录和账号行，先验证 attempt_id。BeginChecked 在登记意图的事务内检查凭据、退避和前台准入，失败回滚。补测 `TestCodexRefreshAdmissionFence` |
| 自动清理用 error_message 标记删除。原换发成功发布仍会恢复该行，修复前返回了已删除的账号 ID | 同 RT 关联行查询及提交回执复核同时排除两种删除标记。复测 `TestCodexRefreshCannotRestoreAutoCleanedAccount` |
| 迟到的普通 401 仍可经过外层解绑和排除，自动清理也有误删重新加载对象的时间窗口 | `proxy/codex_auth_retry.go` 终止失配响应后续处理，收紧相反证据判断。`auth/store.go` 和等待模块按账号变更锁、冷却持久化锁、账号锁的顺序执行清理，串行复核本地冷却，避免重复处罚。成功探测清除旧拒绝标记。复测 `TestCodexAuthBoundaries/stale` |

**Linux 复核环境。** 仓库外的本地 QEMU/WHPX 临时虚拟机，Linux x86_64、Debian bookworm 用户空间、Go 1.26.12。关闭虚拟网卡，只启用回环。源码及依赖由只读虚拟磁盘带入，使用仓库 CI 的 frontend/dist/placeholder，仅在测试副本创建。首次副本遗漏 frontend/index.html 导致 CSP 测试失败，后续带入完整前端源码。第一轮并发执行 race 时多个重包超时，改用 `-p 1` 串行调度包，保留包内并发及原测试超时。未修改原有测试阈值。

| Linux 验证项 | 结果 |
|---|---|
| 第一阶段定向回归 | `go test -count=1 -timeout 5m -run 'TestCodexHTTPRefresh$\|TestCodexAuth\|TestCodexRefresh' ./auth ./database ./proxy` 通过。补充删除标记用例后，Windows 上 `go test -count=1 -run '^TestCodexRefresh' ./database ./auth` 通过，最终代码亦纳入 Linux 全仓与数据库复测 |
| 全仓普通回归 | `go test -count=1 -p 1 -timeout 8m ./...` 通过，22 个测试包，GOMAXPROCS=2。此前并行运行时 TestReadPumpEnforcesQueuedPayloadLimit 和 TestWSTransportHandshakeFallback 曾失败，两个用例独立 `-count=3` 均通过，随后 wsrelay 整包及全仓通过。未添加排除条件，测试自身的环境限制见下文 |
| 全仓竞态 | `go test -p 1 -race -count=1 -timeout 12m ./...` 执行完成，21 个测试包通过。仅 proxy 中的输出防护性能门槛失败，未报告 DATA RACE。第一次测得 CPU 增幅 52.97%，上限 20%。原样使用 `go test -race -v -count=1 -timeout 5m -run '^TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates$' ./proxy` 独立复测，GOMAXPROCS=2，CPU 增幅 9.06%，首字延迟 P95 增量 0 ms。两次差异表明有波动，不能据此承诺稳定性能 |
| 双实例 | 临时 PostgreSQL 19 beta 和 Redis 7.2.7，仅回环、独立数据目录。指定测试 DSN 和 Redis 地址后，`go test -count=1 -timeout 5m -run '^TestCodexRefresh' ./database ./auth` 和 `go test -count=1 -timeout 15m -run '^TestCodexHTTPRefreshCluster$' ./proxy` 通过。后者 74.294 秒，100 轮 × 6 组 × 20 请求，使用同一 Linux 进程内的两个 Store 和两个独立 Redis 客户端。没有使用真实订阅 |
| 数据库竞态 | 连接上述隔离服务，`go test -race -count=1 -timeout 8m` 对 database、auth 执行 TestCodexRefresh 前缀与 CI 中 5 个 PostgreSQL 兼容性用例，通过。全仓默认命令未设置外部服务变量，依赖外部服务的其他可选用例不计入通过数 |

**竞态分组复验。** Linux 内核 6.12.123-0-virt，4 个虚拟 CPU、4.5 GiB 内存。沿用 `.github/scripts/go-race-packages.sh` 选择器，在虚拟机临时副本将脚本换行规范为 LF。GOMAXPROCS=2，运行 `go test -race -count=1 -timeout 12m -run '^Test[A-G]' ./proxy/...` 和互补的 `'^Test[^A-G]'`。A–G 整组通过，包含刷新用例和输出防护性能门槛。后一组首次 proxy 进程收到 signal: killed，wsrelay 的 early_close 握手次数为 4，预期为 2。相同命令复跑整组通过。加上全仓通过的其他包，22 个测试包均有竞态通过记录，未发现 DATA RACE。单次全仓竞态命令曾失败，不能表述为一次全绿。

**独立对照。** 在同一虚拟机用 `go test -race -count=10 -timeout 4m -run '^TestWSTransportHandshakeFallback$' ./proxy/wsrelay` 对照。工作树连续 10 次通过。由 `git archive HEAD` 导出的 c5f0b27 在 early_close 复现 6 次握手、2 次 HTTP 发送。证据说明原始基线也会发生该问题，无法证明其已消失。第一阶段边界要求保持 WS 回退规则，本轮未改 WS 行为或放宽测试。建议另案跟踪该间歇问题。数据库、Redis 和临时虚拟机均已停止。

### 1.7 多渠道接入与统一路由 · 2026-12-25 至 12-26

本轮基于原有未提交的 1.1–1.6 工作树。新增配置仅允许关闭或 `observe`，没有生产发送开关。启用后 `provider/` 前缀保留给授权别名。对新别名选路成功后返回 409 和脱敏路由建议。用隔离传输注入响应的自动化用例才执行完整转发路径。未接真实密钥、未付费、未更改本机 Codex 配置。[接口说明](PROJECT_CONTEXT.md#provider-contract)包含管理参数、版本规则和回退操作。

| 范围 | 实际文件与行为 |
|---|---|
| 数据库 | `database/provider_resources.go`、`postgres.go`、`sqlite.go` 增量建立三张表。密钥只进入原有账号凭据列。资源、能力与授权修改以版本比较和事务内 outbox 发布。授权目标固定资源版本，轮换后旧授权失效 |
| 管理端 | `admin/handler.go`、`provider_routes.go`、`grok_export.go` 接入独立登记、静态模型、凭据轮换、按下游 Key 读写授权、版本冲突和导出隔离。未改前端 |
| 代理 | `proxy/handler.go`、`responses_ws.go`、`executor.go`、`provider_route.go`、`provider_adapter.go`、`provider_chat.go`、`provider_dispatch.go` 处理模型发现、过滤、固定号、请求转换、模拟发送、流式转换与分代冷却。沿用 1.1–1.6 的原生恢复边界。静态凭据不触发 OAuth |
| 自动化 | `auth/provider_route_test.go`、`admin/provider_routes_test.go`、`database/provider_resources_test.go`、`proxy/provider_adapter_test.go`。6 类 × 4 场景检查正常、越权、缺能力和撤销。其他测试覆盖版本失效、账号及模型权限、余额授权、工具参数分片、断流、重定向、超时、401/403/429 和迟到 401 |

#### 本次执行证据

- Windows Go 1.26.12 与 MinGW。100 个请求先获取旧快照，再撤销路由及 Key 并取消其中 50 个，未发送请求，槽位归零。1,000 次相同快照回放顺序一致。先前管理端测试发现关闭开关时 Gin 延迟写出状态码，已改为立即结束 404 并复测。
- 对仓库外仅监听回环的临时 PostgreSQL 和独立 SQLite 运行 `go test -count=1 -run '^TestProvider' -v ./database`，并增加 `-race` 重跑，均通过。包括重复建表、旧中转读取、CAS 冲突、轮换、事务回滚与 outbox。SQLite 在测试文件模拟旧库缺表。另在仓库外运行一次性 `go run -p 1 verify.go`，核对数据目录后从隔离 PostgreSQL 克隆含旧中转记录的测试库，把三张新表移出当前 schema 后再次执行 `database.New`。旧凭据读取正常且无自动登记。20 个写入者并发更新同一路由同一版本，成功 1 次，版本冲突 19 次，新增路由 outbox 事件恰好 1 条。临时 PostgreSQL 已停止。
- 在方案仓库固定版本重跑文末三个 Node 命令，退出码均为 0。它们只对照历史算法，不验证此次渠道协议或真实费用。
- `go test -race -count=1 -timeout 5m -run '^TestProvider' ./auth ./proxy ./database ./admin` 四包通过。随后补充 Gin 路由注册与鉴权的 HTTP 用例，使用 `go test -count=1 -timeout 5m -run '^TestProvider' ./proxy ./auth ./admin ./database` 重跑，四包通过。包含两个入口、模型发现和越权请求。
- `go test -count=1 -timeout 8m ./auth ./proxy ./proxy/wsrelay ./database ./admin` 仅 proxy 的 `TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates` 因 Windows 缺少进程 CPU 计时失败。使用 `-skip '^TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates$'` 复跑时，auth、wsrelay 和 database 通过，proxy 与 admin 在系统响应明显变慢期间超时。没有放宽任何用例断言。
- 12 月 26 日串行复验，在测试进程设置 `GOMAXPROCS=2` 和 `GOMEMLIMIT=384MiB`，运行 `go test -p 1 -count=1 -timeout 8m -skip '^TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates$' ./proxy ./admin`。proxy 用时 113.999 秒，admin 用时 63.261 秒，均通过，包括前次超时涉及的测试。五包在分次执行中除该 Linux 专用门槛外均有通过证据。该轮未运行 1.7 的 Linux 全仓测试、真实渠道付费联调或桌面端验收。

- 12 月 26 日对包含新增 HTTP 鉴权用例的 proxy 专项重跑 `go test -p 1 -race -count=1 -timeout 5m -run '^TestProvider' ./proxy`。Windows ThreadSanitizer 在合并进程报告 `failed to restore address` 并退出。改用 `go test -race -p 1 -c -o <仓库外测试程序> ./proxy`，在 proxy 目录用同一二进制逐项运行 `-test.run=^<用例名>$ -test.count=1 -test.timeout=3m -test.v`，9/9 个顶层用例均通过，包括 100 请求撤权和 HTTP 鉴权。分进程复验未报告数据竞态，不代表整包单次竞态复跑成功。

### 1.7 独立审查及 Linux 复核 · 2026-12-26

复核依据为本地 c5f0b27 工作树内的新增文件和已跟踪改动，包含 1.7 的管理入口、目录迁移、老账号写入及导出、路由与认证、两种 HTTP 协议、WS 和 Compact 入口、执行器与模拟传输。以原始工作树为修复前对照，未用旧的 Linux 结果代替本次测试。没有启用真实网络发送。

| 发现 | 修复与验证落点 |
|---|---|
| 普通及固定号请求在首选订阅被禁用后仍选中付费资源 | `auth/provider.go`、`auth/provider_route.go` 按原授权固定首选计费类型。跨平台和订阅转付费分别显式授权，沿用 `provider_routes.targets`，无新增表。核验双开关四种组合、稳定排序和固定号。详见[契约](PROJECT_CONTEXT.md#provider-contract) |
| 换钥可能沿用 Pass 核验，已有凭据可能进入目录或别名，通用写接口可绕过版本限制 | `database/provider_resources.go`、`postgres.go`、`grok_state.go` 和 `admin/provider_routes.go` 隔离旧写路径，检查引用的账号和 Key，换钥清除核验。双库验证事务、旧中转、CAS、拒绝未授权写入和撤销 |
| 认证后修改 Chat 权限仍可发送，匿名目录、模型别名、分组和实际模型检查不一致 | `proxy/provider_route.go`、`handler.go`、`responses_ws.go` 重读权限，核对分流组、实际模型及固定号。预览开启时检查重复和非标准拼写的保留别名，关闭后保持旧路径 |
| 旧请求可能使用新版本，Codex 模拟发送未占原槽位，转换失败污染会话 | `proxy/provider_adapter.go`、`provider_dispatch.go` 在编码后核对最新首选和凭据，单条查询检查 Key、路由、资源与账号代次，绑定延至发送前。普通 Codex 使用 `TakePreferredAccountWithFilter`，固定号沿用 `AcquirePinnedAccount`。检查取消、撤销和槽位归还 |
| 可能跨协议传递私有字段、丢失指令角色、重复调用 ID、误报失败或截断为成功 | `proxy/provider_chat.go`、`provider_dispatch.go` 严格检查输入及工具历史，保留指令顺序和角色，未明确允许并行时显式关闭。检查 JSON、SSE 终态及错误，保留截断内容、原因和 usage |

**测试证据。** 新增 `proxy/provider_review_test.go`，扩充 `auth/provider_route_test.go`、`database/provider_resources_test.go` 和 `admin/provider_routes_test.go`。修复前在 Windows 和 Linux 运行 `go test -p 1 -count=1 -run '^TestProviderReview' ./proxy`，首批 5 组均复现失败，涉及授权变更、付费回退、协议、异常响应、未授权模型构造请求。所有凭据和发送均为测试夹具。

- Windows 上 `go test -p 1 -count=1 -run '^TestProvider' ./auth ./proxy ./admin` 通过。加入指令角色、截断、重复模型和双租户并发用例后再跑 proxy 通过。对仅监听本地回环的隔离 PostgreSQL 设置测试 DSN，`go test -race -count=1 -v -run '^TestProvider' ./database` 的 SQLite 和 PostgreSQL 子用例均通过，已停止临时服务。

- Linux x86_64 6.12.115-0-virt，QEMU/WHPX 临时虚拟机，3 个虚拟 CPU、2.5 GiB 内存、4 GiB 交换空间，Debian bookworm 用户空间，Go 1.26.12，`GOMAXPROCS=2`、`GOMEMLIMIT=650MiB`、`CGO_ENABLED=1`。禁用网卡，仅开放虚拟机回环。使用本地源码和依赖缓存，测试副本按 CI 创建 `frontend/dist/placeholder`。未设置外部服务变量，默认跳过的用例不计为通过。没有使用真实账户、外部主机或桌面客户端。
- 首轮 Linux 四包渠道普通测试通过。首轮全仓普通及竞态各 21 个测试包通过，数据库包的 `TestGPT63PricingKeysAndOverrides` 因制作测试副本时遗漏根目录 `pricing.json` 失败。原仓库文件存在，修正测试副本清单，核对宿主和 Linux 内文件及增量包 SHA-256 一致。未改定价逻辑或测试门槛。最终轮还带入新增的角色、截断、双租户和歧义模型用例。

- 对加入 13 组 `TestProviderReview` 的版本，Windows 再跑 `go test -p 1 -count=1 -run '^TestProvider' ./auth ./proxy ./database ./admin` 通过。Linux 执行 `go test -race -p 1 -count=1 -timeout 5m -run '^TestProvider' ./auth ./proxy ./admin ./database` 返回 0。覆盖 100 请求等待期间取消与撤权、两个租户共用别名和会话 ID 的 100 请求并发隔离、四种回退授权组合和 1,000 次确定性回放。
- 补齐定价文件后，第二轮普通回归仅 `TestWSTransportHandshakeFallback/early_close` 失败，实际 3 次握手、2 次 POST，预期 2 次握手、2 次 POST。第二轮竞态仅 `TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates` 失败，CPU 增幅 32.57%，门槛 20%，首字延迟 P95 增量 7.08 ms。紧接着原样运行 `go test -race -count=1 -p 1 -v -timeout 5m -run '^TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates$' ./proxy` 通过，测得 CPU 增幅 −11.46%、首字延迟 P95 增量 0 ms。保留两次结果，不能据此推断稳定性能。
- **WebSocket 兼容修复。** `proxy/wsrelay/post_write_test.go` 在 Windows 修复前稳定复现底层写入已成功、读端抢先关闭、提交读租约失败后仍触发内部重拨的时序。`proxy/wsrelay/read_pump.go` 保留原错误链并标记已写入，`executor.go` 对该情况禁止额外重拨。原有外层重试预算、HTTP 回退规则、写入失败重试及 1009 处理不变。此处是原有传输路径的兼容性修复，不开放渠道 WS。修复后 Windows 普通构建、Linux 普通和竞态构建分别执行 `go test -p 1 -count=20 -timeout 5m -run '^TestSuccessfulWriteWithEarlyCloseDoesNotRedial$|^TestWSTransportHandshakeFallback$|^TestShouldRetryWebsocketSendError'`（竞态构建追加 `-race`），目标包 `./proxy/wsrelay`，全部通过。

**最终 Linux 结果。** 纳入 WebSocket 修复后，按包串行运行，包内保留并发。未加 `-skip`，未降低原有性能阈值。两个全仓命令均独立返回 0。另有 4 个包没有测试文件。

| 最终命令 | 结果 |
|---|---|
| `go test -p 1 -count=1 -timeout 8m ./...` | 22 个测试包全部通过，包含 proxy 性能门槛、WS 回退、认证和数据库 |
| `go test -p 1 -race -count=1 -timeout 12m ./...` | 22 个测试包全部通过，未报告 `DATA RACE`。proxy 用时 427.703 秒，wsrelay 用时 17.067 秒 |

已核对 Linux 最终增量包与宿主哈希，工作树新增和修改的 34 个 Go 文件与测试副本逐字节一致。`git diff --check` 通过，暂存区为空。虚拟机已关机并清理本轮临时磁盘和源码副本。本轮未重新执行依赖 Redis 的双实例集群演练。未验证真实权益、扣费、生产网络出站和客户端行为。未修改本机 Codex 配置，未提交、部署或推送。

### 2026-12-26 · 第一阶段 1.8 个人自托管多账号 OAuth（前期计划记录）

| 项目 | 本轮记录 |
|---|---|
| 范围 | 仅更新 [DEVELOPMENT_PLAN.md](DEVELOPMENT_PLAN.md#oauth-self-hosted)、[PROJECT_CONTEXT.md](PROJECT_CONTEXT.md#oauth-self-hosted) 和本页。六阶段由 37 项调整为 38 项，1.8.1–1.8.6 为实施步骤，未新增独立阶段 |
| 核对依据 | 只读检查 `admin/oauth.go`、`admin/handler.go`、`frontend/src/pages/Accounts.tsx`、`database/credential_crypto.go`、刷新和路由入口。对照官方[动态注册](https://developers.openai.com/siwc/token-sharing-open-source/sign-in)、[自托管 VM](https://developers.openai.com/siwc/token-sharing-open-source/self-hosted-vms)、[会话管理](https://developers.openai.com/siwc/token-sharing-open-source/profiles-and-sessions)和[预览限制](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations) |
| 方案 | 保留旧 OAuth 和账号记录。新注册独立验证签发 ID 与身份，本机完成浏览器回调，向本人控制的 VM 单次移交选定会话。接收方独占换发。按注册隔离存储，显式选择，禁用自动跨号、共享和付费回退 |
| 依赖变化 | 阶段二按确认的主体去重，阶段三发送前复核选择与撤权，阶段四剔除未授权或重复容量，阶段五提供选择、移交和退出，阶段六分开验证 O01–O05 与桌面端 D01–D11 |
| 文档核验 | 执行 `git status --short --branch`、`git diff --check`、`git diff --cached --stat`、`rg` 与 `Get-FileHash -Algorithm SHA256`。额外校验未跟踪文档的本地链接、锚点、表格、任务编号及验收编号。阶段任务数量为 8、7、6、5、6、6。未修改原有 Go 工作树，暂存区为空 |
| 尚未执行 | 未编写代码、建表、生成主机标识、启动监听、登录账号、移交凭据或调用上游。未运行 1.8 自动化、Linux VM 或桌面端测试。没有可启用的新开关或可执行的新工具。未修改本机 Codex 配置，未提交、推送或部署 |

<a id="oauth-self-hosted"></a>

### 2026-12-26 · 第一阶段 1.8 个人自托管多账号 OAuth（工作树实现）

**交付边界。** 已实施 1.8.1–1.8.6，授权和清理开关默认关闭，推理只有内存模拟。没有把个人注册绑定给下游用户、账号组或管理中心。旧 OAuth、原生调度和 1.7 候选预览保持原入口。未实施第二阶段，未修改本机 Codex 配置，没有真实登录、真实推理、机器间凭据移交、提交、部署或推送。未经正式签收，任务仍不勾选。配置、参数、退出、恢复与回滚条件见[运行说明](PERSONAL_OAUTH.md)。

| 步骤 | 修改文件与关键决策 |
|---|---|
| 1.8.1 | `main.go`、`admin/personal_oauth.go`、`admin/personal_oauth{,_legacy}_test.go`、`internal/personalipc/`、`internal/personaltest/`。独立回环 mTLS 管理会话，严格证书、文件权限、来源与单次 CSRF 校验。管理密钥和下游 Key 均不能替代个人身份 |
| 1.8.2 | `auth/personal_oauth.go`、`auth/personal_oidc.go` 及对应测试，`go.mod`、`go.sum`。使用 go-oidc v3.22.0、x/oauth2 v0.38.0。绑定票据的随机 nonce、独占回调、PKCE、可信发现与 JWKS，禁止跨域跳转和同一授权码重试。仅显式允许时用新票据及签发 ID 重新打开浏览器 |
| 1.8.3 | `cmd/personal_oauth/` 的入口、浏览器、SSH 导入及测试，`database/personal_oauth_transfer.go`。目标端先验票再复验身份，事务内重新核对并提交回执。源端持有一次内存授权，无续期能力。未知回执只查状态。SSH 只执行固定命令，退出时不与异步写操作争用敏感缓冲区 |
| 1.8.4 | `database/postgres.go`、`database/sqlite.go`、`database/personal_oauth{,_types,_crypto,_test}.go`。双库增量创建 hosts、registrations、sessions、transfers 四张个人表。独立的 32 字节版本密钥、AES-GCM 关联数据和 HMAC 指纹。原账号、provider 资源及调度 outbox 不写入新凭据 |
| 1.8.5 | `database/personal_oauth_session.go`、`auth/personal_oauth_session{,_test}.go`。请求独立取消，Redis 租约与数据库轮次共同控制换发。仅对选中项主动续期，登记消费意图时同步核对选择版本。已发送结果不明时挂起。退出先禁止新工作，等待迟到换发，撤销后清除令牌。未知的新会话不得凭旧 RT 撤销结果宣称已确认 |
| 1.8.6 | `proxy/personal_responses{,_validate,_test}.go`。仅对显式选中项模拟模型目录和流式 Responses，复查目录、代次、权限和模型。只接受文本历史及支持的函数和自定义工具，未经验证的搜索、多媒体、WS、Chat、Compact 和跨注册续链一律拒绝 |

**本轮验证环境。** Windows x64，Go 1.26.12 与 MinGW，临时目录位于仓库外。仅测试进程设置环境变量。共享用例使用 `PERSONAL_TEST_POSTGRES`、`PERSONAL_TEST_REDIS` 指向隔离回环 PostgreSQL 19 和 Redis 8，使用随机 schema。与旧回归分开执行。官方规范依据见[1.8 计划](DEVELOPMENT_PLAN.md#oauth-self-hosted)及[自托管说明](https://developers.openai.com/siwc/token-sharing-open-source/self-hosted-vms)。

| 证据 | 自动化结果 |
|---|---|
| O01 | 模拟签名、签发身份、同意、范围、错误 state、回调重复参数和过期。100 个并发回调仅一次换码，错误与拒绝场景未换码。3 个注册切换 100 轮，旧身份未覆盖 |
| O02 | 临时真实回环 SSH 连接验证正确和错误主机密钥、受限命令、错目标、取消、超时、移交前后断开与丢回执。双库各自 100 次并发重放只写入一次。源端不落地令牌，也不换发 |
| O03 | 同一主机的两个独立连接池和 Redis 客户端，100 轮 × 100 个同代等待者，模拟端点共 100 次换发，8,000 个成功、2,000 个按预期取消。异号并行、过早换发、未决轮次、切换后旧续期、退出和迟到成功、远端未确认均有专项覆盖 |
| O04 | 双库新建及模拟旧库重复迁移、七类旧记录逐项对照、原资源目录和 outbox、不匹配的所有者和密钥、密文对调、轮换重封、固定证书、文件 ACL、拒绝重放和日志检查通过。旧 OAuth 自动回调、手填、换码、重登和去重保持兼容 |
| O05 | A/B 选择、100 个待发送请求切换后的拒绝、目录差异、模拟状态码 401/403/429/503、流内用量限制、工具验证及断流测试通过。禁用时模拟调用为 0。无真实推理传输，未启动跨账号或按量回退 |

**定位与修正。** 前期构建曾与并行生成的迁移及测试辅助包重叠，遇到缺失符号。改用基线副本并在文件齐备后复测。Windows 默认临时路径导致 SQLite 无法打开，改用独立临时目录。受限沙箱不能读取仅本人可见的密钥夹具，使用本机正常权限复测，未放宽访问控制。跨命令隔离导致回环服务不可达，改为同一测试进程组启动和关闭。PostgreSQL 测试修复了连接池未设置 schema 的错误，再启动第二个 Store 前等待旧版 usage_logs 在线建索引完成，避免旧迁移并行死锁。两份 Store 的实际换发仍然并发。没有改动通用建索引策略，多实例同时首次启动仍需额外验证。

**实际命令与结果**

- 基线使用 1.7 工作树独立副本执行 `go test -p 1 -count=1 -run '^Test(OAuth|Provider|GenerateOAuth|ExchangeOAuth|PollOAuth|UpdateOAuth)' ./auth ./proxy ./database ./admin`，四包通过。
- 连接两种隔离服务后执行 `go test -mod=readonly -race -count=1 -p 1 -timeout 6m -v -run '^TestPersonal(OAuth|Responses)' ./auth ./database ./internal/personalipc ./cmd/personal_oauth ./admin ./proxy`，六包 33 个顶层测试通过，无跳过、无竞态报告。普通模式的独立双库与 100 轮共享专项亦通过。
- 前端未改动，使用 Go 的 `-overlay` 从仓外提供与 CI 相同的 `frontend/dist/placeholder`。未排除用例的 `go test -mod=readonly -overlay <嵌入清单> -p 1 -count=1 -timeout 8m ./...` 有 23 个测试包通过。仅 `proxy` 的 `TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates` 因 Windows 缺少 Linux 专用进程 CPU 计时器而失败，无真实 CPU 结论。未更改该用例或性能门槛。
- 仅增加 `-skip '^TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates$'` 并改为 `-p 2` 重跑全仓，24 个测试包通过，5 个包无测试文件。未设置外部服务变量的其他可选用例不计为通过。上述双实例专项另外显式传入 PostgreSQL 与 Redis。六个涉及包使用 `go vet -mod=readonly -overlay <嵌入清单> -p 2 ./auth ./database ./proxy ./admin ./internal/personalipc ./cmd/personal_oauth` 通过。
- 额外用仓外临时夹具分别编译 1.7 工作树读写程序和 1.8 写入程序。SQLite 与 PostgreSQL 各执行 1.7 建库写入六个旧账号 → 1.8 增量迁移并选中一个独立个人注册 → 1.7 重启读回。旧账号目录始终仅见原六项，凭据标记一致，无个人凭据混入。此项只验证旧程序对新表的隔离。
- Linux amd64 使用 `CGO_ENABLED=0 go build -mod=readonly -p 2 -overlay <嵌入清单> -o <隔离输出目录> ./cmd/personal_oauth .` 交叉编译通过。此项仅验证构建。本次未运行 Linux VM 或 Linux 全仓竞态测试。
- 方案仓库 `f7d2ec3` 重跑 `node simulations/affinity.cjs`、`node simulations/dual-window.cjs`、`node simulations/rolling.cjs --verify`，三个命令均返回 0。下方历史数据只描述合成夹具。

<a id="oauth-review-18"></a>

### 2026-12-26 · 第一阶段 1.8 独立审查与 Linux 复核

审查以工作树为准，覆盖 1.8 的 32 个专属 Go 文件，以及 `main.go`、双库迁移入口、模块依赖和旧账号调用边界。对照[注册与登录](https://developers.openai.com/siwc/token-sharing-open-source/sign-in)、[会话与撤销](https://developers.openai.com/siwc/token-sharing-open-source/profiles-and-sessions)及[自托管 VM](https://developers.openai.com/siwc/token-sharing-open-source/self-hosted-vms)复核授权流程。没有启用实际个人授权、对外拨号推理、进入第二阶段、修改本机 Codex 配置、提交、部署或推送。

| 领域 | 本次修复与验证重点 |
|---|---|
| O01 注册与换码 | `auth/personal_oauth.go`、`auth/personal_oidc.go` 及对应测试、`go.mod`。拒绝畸形回调和跨客户端、主体、权限的访问令牌，源端交付前与目标端各自验签。凭据有效期不超过签名到期时间。将已有 go-jose v4 声明为直接依赖，拒绝有歧义的 OAuth JSON。含凭据的错误响应不再误删旧授权 |
| O02 本机与 SSH | `internal/personalipc/channel.go`、`cmd/personal_oauth/{main,import,import_test}.go`、`admin/personal_oauth{,_test}.go`。校验证书用途、互异密钥和请求字段唯一性。固定主机公钥只解析经过权限校验的文件内容。首次注册、指定重授权、失败后新票、提交与回执逐一核对身份和版本，混合操作拒绝执行 |
| O03 并发与退出 | `auth/personal_oauth_session{,_test}.go`、`database/personal_oauth_session.go`、`main.go`。最早换发时间向上取整到毫秒。只有明确未发送时允许再试一次，之后共享至少两秒退避。替换 RT 冲突转入未决保护。停用重复执行也作废新票。先持久停用再争取退出租约。停机等待在途换发落库、释放租约和退出撤销。只有空正文 HTTP 200 且不存在未知后继会话才确认远端撤销 |
| O04 隔离与兼容 | `database/personal_oauth{,_crypto,_transfer,_test}.go`。对选择、选择版本和退出后保留的身份增加分域校验，拒绝用原 RT 重授权清除未决状态。复用现有个人表，不改旧账号结构。升级前停掉旧 1.8 实例，未受保护的旧选择需重新选择，未签名的已退出注册拒绝直接重授权。详见[升级说明](PERSONAL_OAUTH.md) |
| O05 私有模拟协议 | `proxy/personal_responses{,_test}.go`。禁止重放 POST，401/403 精确失效本代目录，迟到错误不影响新代次。缩小诊断元数据范围，拒绝未知事件、矛盾的结束状态及非 UTF-8 流。保持个人入口和 1.7、原生路由相互隔离 |

**失败复现和环境处理。** Windows 新增用例先复现了异常权限分隔符、凭据与错误并存、Unicode 等价字段重复等问题，修复后定向测试通过。Windows 各模块另执行过定向竞态测试。第一份 Linux 镜像缺少 zlib，导致 CGO 编译失败。补齐依赖后发现早期源码副本漏带 CSP 夹具 `frontend/index.html`，停止该轮，重新制作最终测试副本。未调低原测试门槛。

**Linux 验证环境。** 仓库外本机 QEMU/WHPX，3 个 vCPU、2600 MiB 内存、4 GiB 交换空间。Linux 6.12.115-0-virt x86_64，Debian bookworm，Go 1.26.12、GCC 12.2，`GOMAXPROCS=2`、`GOMEMLIMIT=650MiB`、`CGO_ENABLED=1`。虚拟机没有网卡，只有回环。以非特权用户运行，离线加载依赖，测试副本按 CI 创建 `frontend/dist/placeholder`。校验了 1,784 个输入文件的 SHA-256。专项测试使用虚拟机内临时 PostgreSQL 15.18、Redis 7.0.15 与 SQLite，仅给专项进程配置 `PERSONAL_TEST_POSTGRES`、`PERSONAL_TEST_REDIS`。全仓回归不带这两个变量，按环境跳过的可选用例不计为通过。

**执行命令与结果**

| 命令 | 实测 |
|---|---|
| `go test -mod=readonly -count=1 -timeout 8m -p 1 -v -run '^TestPersonal(OAuth\|Responses)' ./database ./auth ./admin ./cmd/personal_oauth ./internal/personalipc ./proxy` | 六包 47 个顶层测试通过，无跳过。SQLite、PostgreSQL 各自的移交、选择、密钥、刷新、绑定、重授权子项均通过 |
| 同一命令加入 `-race` | 六包 47 个顶层测试通过，无跳过，未报告数据竞争 |
| `go test -mod=readonly -count=1 -timeout 8m -p 1 ./...` | 24 个测试包通过，5 个包无测试文件。未使用筛选或跳过参数。含前端 CSP、旧 OAuth、1.7 路由和 Linux CPU 门槛，proxy 用时 115.361 秒 |
| `go test -mod=readonly -count=1 -timeout 12m -p 1 -race ./...` | 同一份源码连续跑完全仓，24 个测试包通过，5 个包无测试文件。无竞态报告，proxy 用时 368.629 秒，wsrelay 用时 17.157 秒 |
| `go vet -mod=readonly -p 1 ./auth ./admin ./database ./internal/personalipc ./cmd/personal_oauth ./proxy` | 六包通过，返回码 0 |
| 方案仓库 `f7d2ec3` 的 `node simulations/affinity.cjs`、`node simulations/dual-window.cjs`、`node simulations/rolling.cjs --verify` | 均返回 0。稳定负载 10,080 次请求下，原配速超时 129 次，滚动调度超时 0 次。仅为离线合成结果 |

普通与竞态模式分别运行两套 Store 共享 PostgreSQL 和 Redis 的 100 轮并发测试。每轮 100 名同代等待者，各轮都只有一次换发。每种模式合计成功 8,000 次、按预期取消 2,000 次、模拟换发 100 次。没有接触真实凭据。

**升级与剩余边界。** 同库、同指纹密钥才有一致的 RT 去重。没有验证不同密钥域、数据库回档后的全局防重、真实 OAuth 签发和订阅资格、实际跨机 SSH 或官方撤销效果。旧账号兼容以自动化契约、双库模拟旧数据迁移及上轮 1.7 旧二进制读回记录为依据。前端 CSP 测试使用原 `index.html`，本轮未修改或构建前端。保留 1.8 默认关闭与待签收状态。

**收尾检查。** 私有授权相关 Go 文件的 `gofmt -l` 无输出。已检查暂存、未暂存和未跟踪文件，`git diff --check` 与 `git diff --cached --check` 均通过，暂存区为空。保留本轮和之前的工作树变更。虚拟机正常关机，已清理本轮临时测试磁盘、工具和源码副本。

### 第一阶段复核时的交接记录

本轮 Linux 复核完成，测试输入清单的 SHA-256 为 `7c8d634585048de9cd6ff2115d9cf100ca40ecd7cb15c9ba645f71844a1c4ee1`。关机后再次核对与本地工作树一致。第一阶段仍待签收，不进入第二阶段。导入与换发额外要求 AT 的 RS256 签名可以用同一可信发现服务的 JWKS 验证。该条件未获真实账号实证，校验不符时拒绝继续。保留官方注册资格、订阅权限、真实浏览器跨机移交、远端撤销范围、服务异常退出和多实例同时首次启动的独立验证项。

保留 1.7 的签收事项。按量付费上限仍是授权意图，模拟发送前的版本复核没有提供分布式额度预留。真实使用前须复核端点地域、出站 DNS 和地址策略、上游权益与扣费行为。当前仅有固定 URL 和隔离传输，未开放网络拨号。保留手动授权和全部开关默认值。

<a id="stage-2"></a>

## 2026-12-26 · 第二阶段 2.1–2.7 用量观测、成本估算与影子对账

本轮从第一阶段审查后的工作树继续。仅采集影子数据，默认关闭。启停、来源确认及管理员映射输入见[项目上下文](PROJECT_CONTEXT.md#shadow-observation)。本轮没有改动本机 Codex 配置，没有真实登录、真实扣款、部署、提交或推送。

| 任务 | 实现及边界 |
|---|---|
| 2.1 主体 | `auth/quota_subject.go`、`cmd/quota_bind/` 和 `database/quota_attempt.go`。账号、注册、计费范围和应用分别标识。按来源保存半开生效区间与版本。没有可信映射只保留未归属尝试。管理员本地工具要求在库尝试、来源匹配及期望版本，避免错绑或追溯生效。 |
| 2.2–2.3 观测 | `auth/store.go`、`quota_observer.go`、`quota_observation.go`，`proxy/handler.go`、`codex_usage_frames.go`、`usage_wham.go`、`quota_usage.go` 和 `admin/usage_probe.go`。只在原发布成功后取本次窗口事实，排除补算重置和旧兄弟窗口。分别校验 5h、长窗和 Spark。优先序号或上游时间，探测保留开始时间。重置容差 60 秒，到点等实证，整数百分点保守合并。 |
| 2.4 到达与发送 | `proxy/quota_demand.go`、`quota_attempt.go`，及 HTTP、Chat、Compact、Messages、图片、SSE、WebSocket、steer、`wsrelay/`、`provider_*` 和 `personal_responses.go` 路径。逻辑 ID 和物理发送 ID 分开，复用连接沿用原握手来源。重试另计物理尝试，旧 Key 计次不变。耗时从发送边界起算。只采集稳定标识、长度桶和用量等结构化字段。 |
| 2.5–2.6 成本 | `auth/quota_cost.go`、`quota_cost_fit.go`、`quota_pricing.go`、`quota_bill.go`。各窗 5/60 分钟半衰期 EWMA，跨代清速度，保留低置信历史。仅可信对齐区间训练单类或非负混合模型。未知报价保留未计价笔数。按价卡版本、阶梯和缓存用量定点计价，按原币、积分批次和外部扣款分组。 |
| 2.7 对账 | `database/quota_{types,shadow,attempt,observation,billing}.go` 与 `postgres.go`、`sqlite.go`。增建 10 张影子表。按主体串行，版本条件写入，已覆盖尝试迟到完成不能重开 P。没有覆盖证据时等空闲、延迟和双探测确认。超龄未决及重置待查按主体合并，只作提示。 |

### 可复核的合成用例

- `auth/quota_observation_test.go` 将 1,000 条含镜像、缺用量、缺重置及跨代事件打乱，逐窗核对最终用量、代次与边界。两个个人注册与旧账号共享同一订阅，100 轮重复和凭据代次变化未增加窗口。覆盖独立主体、Pro、未知映射、换工作区、旧响应与跨代迟到完成。旧代 P 单列，不污染新窗。
- `database/quota_observation_test.go` 分别在 SQLite、PostgreSQL 验证绑定、并发、乱序和重复。初始 U 为 70，估算 0.5，完成修正至 0.7，先完成和先覆盖各重放 10 次，结果均为 U 70.7、P 0。六类渠道各 100 条账单乱序回放两遍，按最小单位合计 pp、credits、USD 各 5,050，CNY 15,150。无重复累加。手工快照和缺失余额都不能作为实时余额。
- `auth/quota_cost_test.go`、`quota_pricing_test.go` 验证半衰期、成本翻倍、取整、跨窗断流、混合退化与分项定点误差。10 次同类消耗 0.5 pp 得到 0.05 pp/次，总速度 6 pp/h 跳变至 12 pp/h 后，快慢速度分别在 5、60 分钟达到 9 pp/h。5 个半衰期后均值误差在初始误差的 3.2% 内。
- `proxy/quota_demand_test.go` 使用固定种子 20261225、实际优先账号选择和 SQLite Key 周计次。两组各 10,000 个逻辑请求，三个账号各选中 2,954、2,999、3,047 次。每组均计次 9,000、拒绝 1,000、重试 1,000、物理发送 10,000，逐项差异 0，活动槽无泄漏。开启组使用独立内存回调核验 30,000 条事件，无丢弃。该用例不代表默认队列的数据库吞吐。另用 `quota_attempt_test.go`、`quota_usage_test.go`、HTTP 刷新、WS 复用及引导测试验证本地模拟传输和实际 SQLite 落库。

### 报价误差回放

`auth/quota_cost_replay_test.go` 单独按相同的到达、拒绝和重试节奏构造已知成本，先报价再学习。每分钟 10 次到达，共 1,000 分钟，中途成本翻倍并加入尾部扰动。末分钟不发快照，保留尚未经覆盖的估算。表中误差、低估和 P 单位均为 pp，低估取 `max(实际−报价,0)` 的 P99。每行末次样本年龄均为 1 分钟。

| 窗口 | 任务 | 尝试 | 平均绝对误差 | 低估 P99 | 末分钟 P |
|---|---|---:|---:|---:|---:|
| 5h | responses | 3333 | 0.00057707 | 0.00228872 | 0.01912326 |
| 5h | chat | 3334 | 0.00053520 | 0.00151551 | 0.02146072 |
| 5h | compact | 3333 | 0.00036719 | 0.00075250 | 0.00765381 |
| 周 | responses | 3333 | 0.00010889 | 0.00046719 | 0.00382465 |
| 周 | chat | 3334 | 0.00007872 | 0.00030311 | 0.00359092 |
| 周 | compact | 3333 | 0.00007328 | 0.00015058 | 0.00153076 |

### 本轮验证与交接

本轮使用本机 Windows 的 Go 1.26.12、MinGW、临时 SQLite 与隔离的 PostgreSQL 19、Redis 8。数据库服务仅绑定回环。首次 PostgreSQL 40 路并发用例耗尽临时服务连接，已将测试连接池限制为 8，保留 40 路并发和原断言，未修改业务连接池。

| 实际命令或检查 | 结果和限制 |
|---|---|
| `go test -mod=readonly -count=1 -p 1 -timeout 8m -v -run '^TestQuotaShadow' ./database` | 指定隔离库 `QUOTA_TEST_POSTGRES`，SQLite 和 PostgreSQL 的 Storage、Advisories 均通过，含重复迁移、并发写与覆盖后迟到完成。 |
| `go test -mod=readonly -overlay <嵌入清单> -count=1 -timeout 8m -p 2 -skip '^TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates$' ./...` | 25 个测试包通过，5 个包无测试。前端未改动，用仓外占位文件满足 Go embed。仅显式排除 Windows 无法提供的 Linux CPU 计时门禁。测试自行跳过的环境专项不计为通过。未重新运行 Linux 全仓门禁。 |
| `go test -mod=readonly -p 1 -timeout 6m -v -count=1 -run '^Test(Quota\|ExecuteOpenAIResponsesWebsocketDialAndReuse\|ResponsesWSSteerNativeRelay\|SendRequestWritesResponseCreatePayloadDirectly\|CodexHTTPRefresh$\|NativeCodexAuthorizationRecoveryThroughUsageProbe)' ./proxy ./proxy/wsrelay ./admin ./auth ./cmd/quota_bind` | 五包通过。HTTP 401 恢复夹具中 20 次逻辑请求对应 40 次发送和 20 次周计次。WS 复用仍归原握手代次，模型目录调用未计作推理。全仓回归启动后将开关对照夹具改用两个从同一时刻开始的 `testing/synctest` 环境，此专项已使用虚拟时钟。 |
| `go vet -mod=readonly -p 2 ./database ./auth ./proxy ./proxy/wsrelay ./admin ./cmd/quota_bind` | 六包通过。 |
| `go test -mod=readonly -p 1 -timeout 8m -count=1 -skip '^TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates$' ./proxy` | 加入虚拟时钟后整个代理包再次通过，用时 119.914 秒。 |
| 独立方案库 `f7d2ec3` 下的 `node simulations/affinity.cjs`、`node simulations/dual-window.cjs`、`node simulations/rolling.cjs --verify` | 均返回 0。固定负载 10,080 次的超时数仍为 129 和 0。为方案模拟，与本轮 Go 影子回放分开记录。 |

**复跑说明。** 早期一轮并发编译遇到工作树正在增加 `SentAt` 或 `WithSocketSource`，另一次 Windows 代理竞态进程输出 `ThreadSanitizer: failed to restore address` 并中止。上述运行不计通过。未删除断言或放宽任何竞态检查。

最终复跑在测试进程提供 `QUOTA_TEST_POSTGRES`、`PERSONAL_TEST_POSTGRES` 和 `PERSONAL_TEST_REDIS`。以下是专项竞态命令，不代表全仓竞态测试。

```sh
go test -mod=readonly -count=1 -timeout 8m -p 1 -race -v \
  -run '^Test(Quota|CodexHTTPRefresh$|Personal(OAuth|Responses)|ExecuteOpenAIResponsesWebsocketDialAndReuse|ResponsesWSSteerNativeRelay|SendRequestWritesResponseCreatePayloadDirectly|NativeCodexAuthorizationRecoveryThroughUsageProbe)' \
  ./database ./auth ./cmd/quota_bind ./proxy ./proxy/wsrelay ./admin ./internal/personalipc ./cmd/personal_oauth
```

八个包、107 个顶层测试通过，含 30 个第二阶段新增独立用例。无跳过、无竞态报告，退出码 0。双库并发对账、虚拟时钟开关对照、HTTP 换发重试、WS 原握手代次和个人授权兼容性均已覆盖。个人授权双实例共享库与 Redis 的 100 轮中成功 8,000 次、按预期取消 2,000 次，共 100 次模拟换发。未将另一套 `TestCodexHTTPRefreshCluster` 计入本轮。临时数据库和 Redis 均正常关闭。

**工作树。** 本轮新增 25 份 Go 实现及测试文件，另有对既有文件的修改。新增 Go 文件 `gofmt -l` 无输出。对所有变动和未跟踪 Go 文件比对格式，六份已有文件仅涉及 CRLF 行尾差异，保留原行尾。已检查暂存和未暂存差异以及未跟踪文件，`git diff --check`、`git diff --cached --check` 通过，未暂存任何内容。

第二阶段待独立复核。未对接真实账单、真实订阅和后台配置页。生产观测的缺样率、积压、保留周期和真实长窗误差仍待实测。不会依据离线均值填充默认费用或准入参数。未经用户进一步授权不进入第三阶段。

<a id="new-api-baseline"></a>

## 2026-12-26 · 对照 New API 重排后续开发

**范围。** 已读「newAPI」两轮讨论、配套 `New-API-Reuse-Plan.md`、两个用量探针与原始记录，复核本地 Codex2API 工作树及 [New API 6a39352e](https://github.com/QuantumNous/new-api/tree/6a39352e3877376fc2b833503d34a0217c18b3e4)。仅更新 `DEVELOPMENT_PLAN.md`、`PROJECT_CONTEXT.md` 和本页。原六阶段和 38 项编号、既有自动化结果、授权范围及未勾选状态保留。新工作包按对话末尾 A1–F2 命名，均未实施。

**本轮复测。** Windows、Go 1.26.12，`GOWORK=off`、`GOPROXY=off`，本机已缓存依赖。使用对话附件中的仓外 `usage_probe_test.go` 和 `relay_usage_probe_test.go`，通过 overlay 分别挂载到业务 `proxy` 和 RelayKit 的 `dto`。下列清单参数指仓外映射文件，未将其写入业务模块。

```sh
go test -mod=readonly -overlay <业务清单> -count=1 -v -run '^Test(ReviewUsageBoundaries|ReviewChatBridge|ProviderReviewInstructionRoles|ProviderReviewIncompleteBridge|QuotaProviderAndPersonalIsolation|QuotaAttemptBoundaries|ProviderNoReplayAfterAmbiguousResult)$' ./proxy
# 以下在独立的 New API 快照根目录执行
go -C relaykit test -mod=readonly -overlay <对照清单> -count=1 -v -run '^TestReviewCanonicalUsage$' ./dto
go -C relaykit test -mod=readonly -count=1 ./dto ./relayconvert ./match
go -C tokenkit test -mod=readonly -count=1 .
```

业务侧 5 项既有回归、2 项现状探针、RelayKit 1 项用量探针及 4 个独立包均返回成功。探针断言的是**现有行为**。以下使用输入 1,000、输出 100 的合成数据，数值列是解析出的缓存 token 数。

| 上游字段 | 本地现状 | RelayKit 对照 | A1–A4 目标 |
|---|---:|---:|---|
| 标准字段 800 | 800 | 800 | 已知 800 |
| 仅 `prompt_cache_hit_tokens=800` | 0 | 800 | 经平台、协议及模型核实后采信，否则未知 |
| 缺失 | 0 | 0 | 缺失 |
| 明确为 0 | 0 | 0 | 已知 0 |
| 标准 0 与别名 800 并存 | 0 | 800 | 已核实同义时为冲突 |
| 标准字段 −1 | 0 | 未测 | 非法 |

另已复现 Chat SSE 桥接将缺失用量与显式全零转换为相同终态，缓存别名没有保留。该现象会影响估算，不能据此认定发生过真实误扣。现有 `RecordPricedAttempt` 仍要求已确认计费。此次未做真实调用、两套转换器全量对照、生产依赖接入、全仓回归或新一轮 Linux 测试。

**当时的交接建议，已由下方实施记录更新。** 获准继续开发后先按 [A1–A4](DEVELOPMENT_PLAN.md#usage-review) 新建面向目标行为的失败用例，再修正转换前取证、实发特征、流结束、计价及双库回读。完成第二阶段独立复核后再评估第三阶段。B1–B2 可并行做离线协议对照，不恢复已剔除的 Coding Plan。第三阶段拟采用独立正式表，先把尝试 ID 前移和同步许可做好，再接入全部实发路径，特别检查 WS 读租约与 steer 独立写入口。仅更新计划不构成开始实施或开放真实出口的授权。

<a id="usage-a14"></a>

## 2026-12-26 · 第二阶段 A1–A4 计量补强与独立审查

复核对象为 `c5f0b27` 加本地第一、二阶段未提交改动。以原 [2.1–2.7 实施记录](#stage-2) 和 [New API 对照基线](#new-api-baseline) 为起点，检查发送、观察、异步入库、对账和估算全链路。独立复查发现的问题均在本轮处理。没有引入外部网关代码、开启真实渠道或变更调度准入。

### 实施及修复

| 工作项 | 主要文件及可核对行为 |
|---|---|
| A1 用量证据 | `database/quota_types.go`、`quota_attempt.go`、`proxy/provider_usage.go`。完成 JSON 可选 `Usage`，格式版本 1，保留计数来源和估算标志。显式零为已知，未报、非法、相互矛盾分别记录。只保留白名单字段。旧版 JSON 同版重投不补默认字段，异值拒绝，高版修正不重开已覆盖 P。 |
| A2 物理发送 | `proxy/quota_demand.go`、`provider_adapter.go`、`executor.go`、`grok_protocol.go`、`opencode_upstream.go`。保留逻辑到达，实发记录最终模型、协议、推理档、压缩前字节桶、路由与资源版本。队列清空正文前取快照。跨 1 KiB 夹具由桶 4 变为 1，入口 high 转换后缺失记 unknown。无载荷的旧适配器不借用入口模型和长度。 |
| A3 原生流 | `proxy/quota_attempt.go`、`provider_usage.go`、`responses_ws_steer.go`。沿同一读循环取证，原生 Chat、Messages 优先于兼容投影，保留 usage-only 尾帧。累计数按字段更新，识别乱序与重复，异常 EOF 保留部分证据。终态和取消竞争只提交一次。仅内部明确声明的差量可按连续序号合并，未启用新渠道。 |
| A4 计价 | `auth/quota_bill.go`、`quota_pricing.go`、`database/quota_billing.go`、`quota_shadow.go`。要求可信的 billed、模型、事件与价卡版本。按价卡实际依赖拒绝缺证据、估算或协议不符的输入。独立外部扣费仍可核对。新增影子账单索引 `quota_bill_attempt_lookup`。同主体串行复核完成版本和已计价尝试，防止不同事件号重复收费。 |
| 2.1–2.3 身份及覆盖 | `admin/usage_probe.go`、`proxy/usage_wham.go`、`quota_usage.go`、`wsrelay/interrupt.go` 等。WHAM 响应沿用发起时的工作区与代次。连接复用时不把握手头当作新样本。steer 控制流程先给原回合交付终帧，原回合和新回合的输入分别为 11、22。 |
| 2.4–2.7 模型与队列 | `auth/quota_observation.go`、`quota_observer.go`、`database/quota_observation.go` 等。修正乱序首条渠道映射、同时间戳增量和覆盖版本竞争。训练要求可信覆盖、对齐区间、已确认模型与明确外部占用，允许有证据的外部零。旧模型标签仅供回读。队列复制可变映射、计数及覆盖 ID，强制停止也统计缺样。 |

**测试定位。** `proxy/provider_usage_test.go`、`provider_usage_bridge_test.go`、`quota_attempt_test.go`、`quota_wham_identity_test.go`、`wsrelay/quota_interrupt_test.go` 覆盖 HTTP、SSE、WS、原生与投影、并发重试、握手、工作区与中断。另见 `auth/quota_pricing_test.go`、`quota_observation_test.go`、`quota_queue_test.go` 及 `database/quota_observation_test.go`。保留 1,000 条乱序、六渠道、跨注册与旧账号、两组 10,000 条合成回放。

**失败复现。** 旧无来源记录能按价卡计算。第一次补强后，重复外层 usage、重复模型、无关 Messages 事件、错协议字段和未核实别名仍可能被采信。追加断言还复现了无实发快照时借用逻辑入口、无来源的旧模型参与训练。修复后保留全部断言。合成输入 1,000、缓存 800、输出 100，普通输入 200。每百万 10、2、20 元，价卡结果为 5,600 微元，明确缓存为零时为 12,000 微元。未核实的缓存缺项在差价非零时不自动出账，推理不重复计费。

### 真实 SQLite 队列验证

`TestQuotaQueueSQLite` 使用临时库和受控阻塞。接收、丢弃和失败统计所有事件，缺样率只以窗口样本为分母。已入队但尚未处理的事件在停止时可能再计为丢弃。

| 场景 | 接收 | 丢弃 | 失败 | 未映射 | 窗口样本 | 缺样 | 缺样率 |
|---|---:|---:|---:|---:|---:|---:|---:|
| 正常排空与快照隔离 | 5 | 0 | 0 | 0 | 2 | 0 | 0% |
| 队满 | 2 | 2 | 0 | 0 | 2 | 1 | 50% |
| 关闭后提交 | 0 | 2 | 0 | 0 | 1 | 1 | 100% |
| 强制停止 | 3 | 2 | 1 | 0 | 1 | 1 | 100% |
| 数据库关闭 | 1 | 0 | 1 | 0 | 1 | 1 | 100% |
| 未映射 | 2 | 0 | 0 | 2 | 1 | 1 | 100% |
| 非法与重复 | 3 | 0 | 0 | 0 | 3 | 1 | 33.33% |

强制停止直接触发排空超时所用的取消函数，未等待 30 秒。回调由测试主动释放，不承诺永久阻塞的回调能被计时器终止。以上为定向故障注入，不能用于估计生产缺样率。

### A1–A4 验证记录

**Windows。** 使用 Go 1.26.12，临时工具链与构建缓存。下列命令均加 `-mod=readonly`，测试用 `-count=1 -timeout 8m -p 1`，重复次数另列。

- `go test -run '^TestQuota' ./database ./auth ./cmd/quota_bind ./proxy/wsrelay ./proxy` 五包普通通过。另有一次带 admin 的筛选中该包未匹配用例。
- Windows 上前两轮合跑 `-race -run '^TestQuota'` 的 proxy 进程均被 `ThreadSanitizer: failed to restore address` 中止，含低并发串行重试。这两轮不计通过。后续定向 `go test -race -run '^TestQuota(Usage|Bridge|Concurrent|Attempt|Pooled|Wham|HTTP|ShadowProfile|ShadowReconcile|Pricing|Queue|ShadowStorage|Provider)' ./database ./auth ./proxy/wsrelay ./proxy` 四包通过，未包含 10,000 条选号回放。以 Linux 未筛选的全仓竞态为完整门禁。
- `go vet -p 1 ./database ./auth ./proxy ./proxy/wsrelay ./admin ./cmd/quota_bind` 通过，修正下述管理端测试后另复跑 admin 的 vet 和 `go test -count=20 -timeout 4m -run '^TestScopedReauthPaths$' ./admin`，均通过。38 个相关 Go 文件按统一换行比较 gofmt 无差异。

**Linux 首轮及问题定位。** 首份快照已完成 8 包隔离专项，沿用[第二阶段原记录](#stage-2)的筛选命令并分别运行普通和 `-race`，各通过 125 个顶层测试，均无跳过。普通全仓中 `admin/key_usage_reauth_test.go` 的 `TestScopedReauthPaths` 执行故障注入 DDL 时发生 `SQLITE_BUSY`。授权提交同时异步写账号事件，而该测试的独立 SQLite 连接没有等锁时间。只在此处设置 3 秒 busy_timeout，保留原故障与授权断言，未改线上授权逻辑。首轮还未包含无快照和旧模型的最后两项修复。首轮未筛选的 Linux 全仓竞态返回 0，25 个测试包通过。

**Linux 最终快照。** 本机仓外临时 QEMU/WHPX，3 vCPU、3300 MiB 内存、4 GiB 交换空间。Linux 6.12.115-0-virt amd64，Debian bookworm、Go 1.26.12、GCC 12.2，`GOMAXPROCS=2`、`GOMEMLIMIT=650MiB`、`CGO_ENABLED=1`。无网卡，仅回环，非特权测试用户，离线 Go 依赖。测试副本按 CI 提供 `frontend/dist/placeholder`，保留 CSP 所需的 `frontend/index.html`。1,815 个源码、夹具和构建输入文件的 SHA-256 清单摘要为 `57402258ed84107f7b592c8947eacef7b27f91a3d5d972f169a17232b60e4197`，不含本文档与测试副本占位文件。

临时 SQLite、PostgreSQL 15.18 和 Redis 7.0.15 均在虚拟机内，最终全仓测试提供 `QUOTA_TEST_POSTGRES`、`PERSONAL_TEST_POSTGRES`、`PERSONAL_TEST_REDIS`。完整回归无 `-run`、`-skip` 或 `-short`。环境条件触发的跳过单列，未计为通过。

| 最终命令 | 结果 |
|---|---|
| `go test -mod=readonly -count=20 -p 1 -timeout 4m -run '^TestScopedReauthPaths$' ./admin` | 20 次通过，包耗时 1.604 秒 |
| 同一专项加 `-race`，超时 6 分钟 | 20 次通过，包耗时 32.088 秒 |
| `go test -mod=readonly -count=1 -timeout 8m -p 1 -v ./...` | 25 包通过、5 包无测试。顶层通过 6,753、跳过 32。含子测试共跳过 55。proxy 95.154 秒 |
| `go test -mod=readonly -count=1 -timeout 12m -p 1 -race -v ./...` | 25 包通过、5 包无测试。顶层通过 6,740、跳过 45。含子测试共跳过 68。proxy 367.356 秒。无竞态报告 |

两种模式各有 74 个名称以 `TestQuota` 开头的顶层用例通过，未见该组或 `TestPersonal` 组跳过。包括 SQLite 和 PostgreSQL 的旧版回放、同版幂等与冲突、高版修正、并发覆盖和重复出账保护，另含个人授权共享 PostgreSQL 与 Redis 兼容性回归。10,000 条选号开关对照按原断言通过，计次 9,000、拒绝 1,000、物理发送 10,000。Linux CPU 验收用例未排除。临时服务和虚拟机均已停止，最终退出状态 0。关机后从工作树重取同范围的清单，摘要一致。已移除本轮临时虚拟机目录和专用磁盘。

**跳过范围。** 未提供另一组 `CODEX2API_TEST_POSTGRES_DSN` 和 `CODEX2API_TEST_REDIS_ADDR`，如 `TestCodexHTTPRefreshCluster`、旧 Redis 缓存专项和 `TestProviderResourceMigrations` 的 PostgreSQL 分支。其他条件跳过包括真实上游、在线价格、外部语料和部分竞态模式受限用例。下方列出完整测试名，含仅子项跳过的父用例，按名称去重。

<details>
<summary>两种模式共同有跳过记录的 54 个测试名</summary>

```text
TestAPIKeyAuthCacheRedisAcrossInstances
TestAPIKeyAuthCacheRedisTimeoutFallsBack
TestAPIKeyAuthRevisionPostgres
TestAPIKeyIPAllowPersistence
TestAPIKeyModelRequestQuotasPostgres
TestAPIKeyWeeklyQuotaResetPostgres
TestAPIKeyWeeklyResetSQLite
TestAcceptanceScenario21_DBCurrencyAndRestoreDefaults
TestAntigravityInteractionsRealUpstream
TestChannelMonitorPostgresLifecycle
TestCodexAccountModelWrites
TestCodexHTTPRefreshCluster
TestCodexPlanModelAllowlistsPersistence
TestCodexRefreshOutcomeRestart
TestCodexRefreshTransactions
TestExhaustedResetSettingsPersistence
TestExternalSemanticCorpusReplay
TestFilteredUsageCleanup
TestGPT63SubscriptionBillingPostgres
TestGPTImage25UsagePersistencePostgres
TestGetChartAggregationFilteredMatchesUsageStats
TestImageUserBillingPersistencePostgres
TestImagesSettingsPersistencePostgres
TestIntelligenceCheckNewAccountConcurrentSettings
TestIntelligenceCheckPostgres
TestKeyUsageAccountPermissionsPostgres
TestLiveOfficialPricingSyncGPT63
TestLiveOfficialPricingSyncIsolated
TestOptionalLocalCorpusAudit
TestPendingAccountTransaction
TestPersistentSettingsSystemSettingsRoundTrip
TestPostgresTraceAndCapabilities
TestProductionCorpusReplay
TestProductionInterceptReplay
TestProviderResourceMigrations
TestReasoningDeclarationTracksOneObservationPerModel
TestRedisAuthInvalidationAndBoundedRead
TestRedisAuthSubscriptionCancellationWhileUnavailable
TestRedisRuntimeCooldownMerge
TestRedisRuntimeCounterBatchPreservesPartialSuccess
TestResponseBindings
TestRuntimeBatchDrivers
TestSalvageDropsPoisonRowAgainstPostgres
TestSaveAntigravityConfigCAS_WholeJSONCompareAndSwap
TestSchedulerOutboxRelayBillingOption
TestSchedulerOutbox_TriggersOnQuotaAndEpochChange
TestScopeWindowUsageAcrossLogModes
TestTrafficSnapshotUsesCompletionSecondsPostgres
TestUpstreamHeaderOverridesPersistence
TestUsageHourlyRollupMaintainedByLogFlushPostgres
TestUsageHourlyRollupMatchesRawLogsPostgres
TestUsageLogCreatedAtIsCompletionTimePostgres
TestUsageLogUpstreamPhaseTimingPersistencePostgres
TestWSFallbackPersistence
```

</details>

<details>
<summary>竞态模式另有跳过记录的 13 个测试名</summary>

```text
TestAmbientSafetyOversizedSignedTemplateUsesExactBuilderSource
TestEncodedCurrentUserPrecheckDoesNotExpandWindowContainedCandidateFlood
TestExactGuardSegmentCacheReusesCurrentUserPrecheckKindsWithoutPromptRetention
TestExactPrecheckBlocksDerivedContentOutsideEnvelopeSample
TestExactPrecheckBlocksSafetyEvidenceInsideOversizedEncodedBlock
TestExactPrecheckDerivedReviewOnlyAndReactivationSemantics
TestWindowedCurrentUserPrecheckBlocksDangerousDerivedView
TestWindowedCurrentUserPrecheckBlocksTerminalBeyondSynchronousCeiling
TestWindowedCurrentUserPrecheckDoesNotPromoteSignalOnlyVocabulary
TestWindowedCurrentUserPrecheckKeepsStrictSignalOnlyRuleDecisionBearing
TestWindowedCurrentUserPrecheckPreservesDoubleURLSafetyEvidenceAfterCompetingTransforms
TestWindowedPrecheckBlocksCompressedEncodedTokenSpanningSourceWindows
TestWindowedPrecheckKeepsQuotedCompressedCrossWindowFixtureNonPunitive
```

</details>

**离线对照。** 方案库 `f7d2ec3` 中 `node simulations/affinity.cjs`、`node simulations/dual-window.cjs`、`node simulations/rolling.cjs --verify` 均返回 0。14 天稳态 10,080 次请求的双窗和滚动模拟分别超时 129 次、0 次。该结果不代表真实订阅、生产吞吐或网关已经启用滚动调度。

**A1–A4 当时的交接。** 独立审查结果现已确认，后续 B1–B2 见下文。真实价卡及账单、真实订阅完整周期、生产缺样与性能、真实多实例故障演练和前端构建未验证。未使用真实凭据，未修改本机 Codex 配置，未提交、部署或推送。后续须按新的授权确定范围。

<a id="protocol-b12"></a>

## 2026-12-26 · B1–B2 离线协议对照与六渠道兼容性

用户已确认第二阶段审查。本轮仅做 1.7 的兼容补充，给 6.2 留下离线证据。业务 HEAD 仍为 `c5f0b27`，验证对象包含原有未提交的 1.1–2.7 与 A1–A4 工作树。保留原有改动。

### B1 单跳协议

- 新增独立标准库模块 [tools/protocolcheck](../tools/protocolcheck/README.md)。固定 Go 1.26.12、New API `6a39352e3877376fc2b833503d34a0217c18b3e4` 和自建样本 b1.1。`main.go` 用两份只读测试映射运行当前 `proxy` 与外部 `relaykit/relayconvert`。`cases.go` 独立定义期望，`semantic.go` 核对目标载荷、字段与流状态，`report.go` 生成[逐项差异表](../tools/protocolcheck/REPORT.md)。`main_test.go` 防止原样透传误报、终态重复、调用 ID 冲突和缺值当零。根模块依赖未因 B 改动。
- 22 个请求、10 个 JSON 输出、12 个 SSE 序列，共 44 例。**本地 27 例通过转换、17 例按预期拒绝，契约违规 0。** 双方均接受且所查语义一致 4 例，均拒绝 4 例，差异 36 例。14 个请求差异涉及模型权限、校验、角色与控制项。20 个完整输出的目标协议推理字段缺失或为零，原值仍可在对照端其他字段看到，另有其中 4 例丢失拒绝类型。两例缺终态 EOF 对照端均补出 stop。差异按样本解释，继续使用本地转换，不把对照端接入请求或计量链路。
- `proxy/provider_chat.go`、`proxy/provider_input_test.go` 先复现再修复桥接丢失 strict、结构化输出约束和大整数精度，拒绝冲突、非正、非整数及不安全的长度上限、未知推理档和不可表示的控制项。原生转发不套用跨协议上限校验。
- `proxy/provider_dispatch.go`、`proxy/provider_output.go`、`proxy/grok_protocol.go`、`proxy/provider_output_test.go` 保留拒绝类型、未完成原因与终态补齐内容。单次尝试独享流状态。校验工具 ID、名称、索引、参数、重复键和完成原因。提前 EOF、冲突、异常输出均不得生成成功终态。输出已提交时只报错，不切换转换器或重试。共享读取器的严格检查仅对渠道预览启用。
- 独立复核补测发现 SSE 汇总 JSON 可漏掉只有增量的拒绝或接受空工具调用，未完成的半截工具参数也可能被误拒，反向桥接可能先发无效工具的完成事件。`TestProviderOutputAggregateParity` 和 `TestProviderOutputInvalidChat` 修复前失败。修复后聚合与流式都验证序列，长度截断保留部分参数与 length，无效参数不得先发完成事件。

### B2 六渠道

[六行能力矩阵和复跑命令](../tools/protocolcheck/README.md)逐行列出允许、拒绝与待核实项。`auth/provider_matrix_test.go` 固定产品、地域、协议、操作和精确模型授权，验证 Kilo 钱包隔离。`proxy/provider_matrix_test.go` 通过真实处理器、模拟传输和临时 SQLite 回读路由、实发及用量证据。每轮 6 行 × JSON/SSE，12 次模拟发送、25 次 HTTP 拒绝，拒绝请求触达传输 0 次。百炼另拒绝工作空间原地换绑。未映射 Codex 不推断主体，DeepSeek 未核实缓存字段不计价，Kilo 换钥重新核实权益。展示别名、授权目标、回包模型及计价证据分别断言。

### 执行记录

本机 Windows、Go 1.26.12、离线缓存，Go 命令均使用 `-mod=readonly`。单测使用 `-count=1`，重复次数另列。

- 最终工作树执行 `go test -v -p 1 -timeout 8m -skip '^TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates$' ./auth ./proxy ./proxy/wsrelay ./database ./admin`，五包退出 0，按包统计 6,101 个顶层 PASS，含本轮 12 个新增顶层测试。显式排除一项 Linux CPU 计时门禁。另有 26 个顶层和 25 个子测试自行跳过，涉及平台计时、隔离数据库与 Redis、真实上游和其他环境条件，均不计通过。首轮受限进程有 5 个旧版个人授权测试报私有通道不可用，保留原证书权限及断言，在普通用户权限下重跑五包，5 例均通过。
- `go -C tools/protocolcheck test ./...` 3 个顶层测试通过。使用外部固定副本与缓存运行 `go -C tools/protocolcheck run . -reference <固定源码> -relay-cache <离线缓存>`，首次带 `-write` 生成报告，修复后不带写入参数复跑完全一致。外部子树与 HEAD 复查干净。 单端请求覆盖、传入错误的参考版本两次负测均退出 1，报告摘要未改变。
- `go test -p 1 -count=3 -run '^TestProviderProtocolMatrix' ./auth ./proxy` 及一次同范围 `-race` 通过。另跑 `TestCodexHTTPRefresh`、`TestQuotaShadowUsageIngress`、`TestQuotaWhamUsesDispatchWorkspace`、`TestExecuteOpenAIResponsesWebsocketDialAndReuse`、`TestResponsesWSSteerNativeRelay`、`TestQuotaPooledControlParentTerminal`、`TestQuotaPooledHandshakeIsNotATurnSample`、`TestPersonalResponsesCapabilities`，8 个原生兼容用例通过。
- `go test -race -p 1 -timeout 6m -run '^Test(Provider|QuotaBridge|QuotaProvider|Grok.*(Responses|Chat))' ./auth ./proxy ./admin ./database` 中 auth、admin、database 通过，PostgreSQL 迁移子例未配置。proxy 合跑时 Windows ThreadSanitizer 报 `failed to restore address` 并中止，该轮不计通过。使用 `go test -race -c -o <临时文件> ./proxy` 编译相同工作树，按同一正则列出全部 38 个顶层测试，在 proxy 目录每批最多 5 例，各批使用独立进程，8 批全部通过，无跳过或竞态报告。另合跑 `^TestProvider(ProtocolMatrix|Bridge|Output)` 的 10 个 proxy 用例，竞态通过。
- `go vet -p 1 ./auth ./proxy ./proxy/wsrelay ./database ./admin` 和独立模块 `go vet ./...` 通过。 15 个 Go 源文件及探针模板经 `gofmt -l` 检查均无输出。
- 方案仓库固定版本的 `node simulations/affinity.cjs`、`node simulations/dual-window.cjs`、`node simulations/rolling.cjs --verify` 均退出 0。稳定负载 10,080 次的双窗与滚动超时仍为 129 / 0，离线合成结果不代表真实吞吐。

**首次验证时的边界。** 当时没有启动 Linux 全仓验证、实机或真实上游测试，没有启用新协议、付费回退或强制准入。真实权益、端点、额外请求头、模型与账单仍需按矩阵逐一核实，新增实发继续受 F1 限制。未改本机 Codex 配置，未提交、部署或推送。后续见 [B1–B2 独立复核](#protocol-b12-review)，第三阶段须另行授权。

<a id="protocol-b12-review"></a>

## 2026-12-26 至 12-27 · B1–B2 独立复核

基于 `main` 的 `c5f0b27` 及当前未提交工作树。按请求转换、流式输出、计量和权限分开复核，使用自建输入、故障注入、模拟传输与隔离数据库。下方记录补充[首次 B1–B2 验证](#protocol-b12)。补跑旧测试时另修正 PostgreSQL 启动死锁和跨库测试语句。未新增生产出口或第三阶段准入逻辑。

### 36 例差异复查

复用[原始 44 例及逐行结果](../tools/protocolcheck/REPORT.md)。Go 1.26.12，New API `6a39352e3877376fc2b833503d34a0217c18b3e4`，b1.1 输入摘要 `ebb1266c3577be228b9c2286b89df1355fe94f014b4fc5f0b5512ab0b8ca1867`。修复后在 Windows 使用仓外固定副本执行 `go -C tools/protocolcheck run -mod=readonly . -reference <固定源码> -relay-cache <离线缓存>`，本地违约 0，27 例转换、17 例按契约拒绝。未覆盖原报告。双方接受且检查项一致 4 例，双方拒绝 4 例，其余逐类核对如下。

| 数量 | 样本 | 复核结论 |
|---:|---|---|
| 3 | c-roles、c-tools、c-effort | 对照端合并 system 与 developer、插入空 assistant 或将摘要默认设为 detailed。本地保留角色顺序及工具历史，沿用 auto |
| 11 | c/r-duplicate、c/r-orphan、c/r-parallel、c-parent、r-effort、c-aliases、r-id-reuse、r-verbosity | 对照端接受。本地在解码和授权边界拒绝重复键、孤立结果、未授权能力、不可移植的父引用、冲突上限、重用 ID 及无法保留的控制项。对照端放行不证明渠道有权调用 |
| 20 | c/r × JSON/SSE × 文本、拒绝、长度、过滤、工具 | 原生推理数为 20。Chat 转 Responses 时对照端目标字段缺失，原值仍在 completion_tokens_details。反向目标字段为 0，原值仍在 usage.billing_usage.openai_usage。4 个拒绝类型丢失的样本已包含在这 20 例内。继续按协议原生证据计量 |
| 2 | c-eof、r-eof | 对照端收尾产生 stop 与合成零总量。本地报告中断，不制造成功终态或据此确认费用 |

`tools/protocolcheck/semantic.go`、`main_test.go` 和 [README](../tools/protocolcheck/README.md) 补充 10 项故障注入。修复判定器可能接受重复输出键、多 choice、错误索引、终态后正文、冲突用量及错误结束标记的问题。Chat 的尾部用量帧依然允许。保留本地转换器，未引入对照端依赖。

### 已复现和修复的问题

| 影响 | 涉及文件 | 修复与验证 |
|---|---|---|
| 模型与账号权限 | `proxy/provider_route.go`、`provider_matrix_test.go` | 旧模型族映射可能意外授权其他渠道的变体。精确核对目标，固定次选同平台账号时保留主候选的策略信息。Codex 实发前复核数据库凭据和生效工作区，拒绝过期快照及冲突覆盖头。六渠道双协议增加 12 个私有续链头样本，均在发送前拒绝 |
| 路由归属与权益 | `database/provider_resources.go`、`postgres.go`、`provider_resources_test.go` | 原版本比对不能证明目标属于该路由。现按 Key、别名、版本和完整目标复核，包含付费限制。通用单条和批量元数据更新不得为渠道账号换钥或改写身份字段，避免沿用 Kilo 权益。保留普通账号原路径 |
| 请求内容与精度 | `proxy/provider_chat.go`、`provider_input_test.go` | 修复 assistant 数组正文伴随工具调用时被字符串化、图片 detail 丢失和采样参数被浮点改写。双向核对历史、精度与工具关系 |
| 输出与工具身份 | `proxy/grok_protocol.go`、`provider_dispatch.go`、`provider_output.go`、`provider_output_test.go` | 聚合与流式共用响应和模型身份检查，识别错误事件、已取消状态、索引漂移、item_id 与 call_id 混用、done 与增量矛盾、未确认的工具参数。保留可核实的省略快照、拒绝和截断。历史并行能力不能替代本轮明确授权 |
| 返回未授权工具 | `proxy/provider_dispatch.go`、`provider_route.go`、`provider_call_policy_test.go` | 在两种桥接方向和两种输出模式中，原实现会交付未声明、显式禁用、非指定函数或历史重用 ID。16 个反例修复前全部失败，修复后不再交付越界工具，4 个合法对照正常返回，每次仅一次模拟上游发送 |
| 用量先于校验完成 | `proxy/provider_usage.go`、`provider_dispatch.go`、`grok_protocol.go`、`provider_meter_review_test.go` | 渠道读取先检查身份、状态和转换，再确认终态。异常中断保留已验证的部分计数，拒绝的投影不能确认计价模型，也不标记为未发送。聚合与流式共 20 个计量用例，核对真实失败、跨响应或跨模型串接、Chat 尾部缺失及迟到终态，每次尝试只产生一条完成记录 |

原矩阵 12 次允许、25 次 HTTP 拒绝及 1 次存储拒绝按原口径保留。额外拒绝测试单列。发送前拒绝与收到非法上游输出后停止交付是两种不同场景，后者不能推断为未发生上游消耗。

### 测试与边界

Windows 使用 `go test -mod=readonly -count=1 -p 1 -timeout 6m -run '^Test(Provider|QuotaBridge|QuotaProvider|Grok.*(Responses|Chat))' ./proxy ./database ./auth ./admin`，四包通过，PostgreSQL 迁移子项留给虚拟机。`go vet -mod=readonly -p 1 ./auth ./proxy ./proxy/wsrelay ./database ./admin` 和 `go -C tools/protocolcheck vet -mod=readonly ./...` 通过。22 个 Go 文件及探针模板按统一换行检查 gofmt 一致。方案仓库 `f7d2ec3` 的 `node simulations/affinity.cjs`、`node simulations/dual-window.cjs`、`node simulations/rolling.cjs --verify` 退出码均为 0。10,080 次固定负载的双窗与滚动超时为 129 / 0，仅为离线回归。

### Linux 复核过程

使用本机临时 QEMU/WHPX 虚拟机，Linux 6.12.115 x86_64，Go 1.26.12、GCC 12.2、CGO=1，3 vCPU、3300 MiB，GOMAXPROCS=2。仅开放客机回环，依赖来自离线缓存，使用 SQLite、一次性 PostgreSQL 15.18 和 Redis 7.0.15。按 Go 源文件、模块、测试数据及独立对照模块生成 SHA-256 清单，来宾机执行前校验。仅在来宾机副本给 Go embed 提供前端占位文件，未做前端构建。

首次全仓普通回归 25 个有测试的包通过。首轮竞态仅 `proxy/acceptance_benchmark_test.go` 场景 24 未达标。该测试用模拟上游比较原生 Responses 输出防护开关，不经过渠道转换。普通首包 P95 增量 3.04 ms、CPU +9.81%，竞态首包 +14.28 ms、CPU +30.65%，门槛分别为 10 ms、20%。同一份源码执行 `go test -mod=readonly -count=5 -timeout 6m -p 1 -race -v -run '^TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates$' ./proxy` 五轮均通过，测试输出的 P95 增量均为 0.00 ms（负值按零记），CPU 分别为 +7.53%、+4.28%、+2.92%、+2.98%、−3.42%。保留首轮结果和性能波动风险，未改基准、阈值或加跳过条件。

**隔离服务补测与修复。** 主套件显式连接测试用个人授权和影子计量服务。另取 [A1–A4](#usage-a14) 跳过清单中的 47 个相关顶层名称，按包对 `./cache`、`./database`、`./proxy` 执行 `go test -mod=readonly -p 1 [-race] -c`，逐名从包目录运行 `-test.count=1 -test.timeout=18m -test.v -test.run '^名称$'`。每次使用独立空库和隔离 Redis 服务，设置 `CODEX2API_TEST_POSTGRES_DSN` 与 `CODEX2API_TEST_REDIS_ADDR`。以下两项在补测的普通模式中复现。

- `database/scheduler_outbox_antigravity_test.go` 的夹具使用 SQLite 占位符、数字布尔和取回 ID 的方式，PostgreSQL 报 42601。两库统一改为编号参数、布尔字面量及 `RETURNING id`，保留三项变更通知断言。 修复 SQL 后发现旧测试还统一断言 `updated`。PostgreSQL 的 `lower(TG_OP)` 产生 `update`，SQLite 产生 `updated`，现按库严格断言。水位改在插入完成后获取，排除建号通知的干扰。现有调度器按实体类型和 ID 重载，生产事件格式保持原样。
- `TestResponseBindings/postgres` 连续打开两个实例，第二次启动在初始建表批次报 40P01。PostgreSQL 日志显示其与 `usage_logs` 上的 `CREATE INDEX CONCURRENTLY` 互相等待。`database/postgres.go` 仅重试 PostgreSQL 确认死锁回滚的首个隐式事务，原 10 秒启动上下文内最多执行 4 次，退避 25、50、100 ms，取消立即停止。未重放后续迁移、请求、计量或结果不明的写入，未串行化测试中的双实例操作。新增 `database/postgres_schema_batch_test.go` 覆盖成功、回滚恢复、耗尽、语法错、连接错、非结构化消息及取消。Windows 定向测试、`go vet -mod=readonly -p 1 ./database`、新增或调整的数据库文件 gofmt 检查均通过，Windows 的 PostgreSQL 分支按环境跳过。

**补测口径。** 第一份快照 94 次进程调用中，普通模式 44 个顶层通过、2 个失败、1 个跳过，竞态模式 45 个通过、触发器 1 个失败、1 个跳过。不能以进程退出码为零替代用例通过。两种模式的 `TestIntelligenceCheckNewAccountConcurrentSettings` 作为顶层均走 SQLite，按设计跳过。已另核对同一函数在 `TestIntelligenceCheckPostgres/concurrent_defaults` 通过。周重置的亚秒精度和会话时区两个 SQLite 子项也只在 PostgreSQL 版本中通过。两种模式下 `TestCodexHTTPRefreshCluster` 的 100 轮、每轮 6 种情形、每种 20 个并发调用均运行至末轮。未将真实上游、在线价格及外部语料 7 个名称计入补跑，竞态另有 13 个条件跳过名称，见 [A1–A4 清单](#usage-a14)。

**复跑命令。** 在业务根目录运行下列各行，普通和竞态分别执行一次，竞态在 `-v` 前加 `-race`。完整命令未设 `-run`、`-skip` 或 `-short`。独立模块不在根模块的 `./...` 内，单独运行。其测试进程的竞态选项不自动传给派生的 Go 探针，业务代码另有全仓和渠道专项的竞态覆盖。

```sh
go test -mod=readonly -count=1 -timeout 15m -p 1 -v ./...
go test -mod=readonly -count=1 -timeout 12m -p 1 -v -run '^TestProvider' ./database ./auth ./proxy ./admin
go -C tools/protocolcheck test -mod=readonly -count=1 -timeout 12m -p 1 -v ./...
```

主套件使用 `QUOTA_TEST_POSTGRES`、`PERSONAL_TEST_POSTGRES`、`PERSONAL_TEST_REDIS`。渠道专项另配隔离的通用 PostgreSQL 和 Redis，普通及竞态均 48/48，跳过 0，明确包含 `TestProviderResourceMigrations/postgres`。独立模块两次均 4/4，跳过 0，44 例本地契约违例 0。双实例子项两种模式各用 3 个新库运行 `go test -mod=readonly -count=1 -timeout 5m -p 1 -v -run '^TestResponseBindings$/^postgres$' ./database`，预留和结算均通过。

### 复跑结果与交接

全仓按未过滤的根模块命令统计。两轮均无 `WARNING: DATA RACE`。顶层通过和跳过按测试名计，不把子项与顶层相加。专项与补跑的数量也不能再加到全仓总计。

| 模式 | 通过包 / 无测试包 | 顶层通过 / 跳过 | 含子项跳过记录 | TestProvider / TestQuota 顶层通过 | 场景 24 首包 P95 增量 / CPU 增量 |
|---|---:|---:|---:|---:|---:|
| 普通 | 25 / 5 | 6,777 / 32 | 55 | 48 / 74 | 0.00 ms / −3.64% |
| 竞态 | 25 / 5 | 6,764 / 45 | 68 | 48 / 74 | 0.00 ms / +2.52% |

**数据库专项复验。** 6 个新库的双实例测试均通过。其中 4 次是在线建索引一方收到 40P01 并记录降级警告。关停后重新打开同一批库，直接查 `pg_index` 和 `pg_class`，每库的 `idx_usage_logs_account_generation_created_at`、`idx_usage_logs_request_id` 和 `idx_usage_logs_upstream_request_id` 都同时满足 `indisvalid` 与 `indisready`，共 18/18。首批迁移重试仅处理启动方被回滚的情况，不能消除所有 DDL 锁竞争。保留原在线索引机制和监控警告。

全仓两条命令均返回 0，同批单独运行的两条 PostgreSQL 触发器专项仍因旧的事件名断言返回 1。之后只改 `database/scheduler_outbox_antigravity_test.go`，通过 SHA-256 清单核实没有其他被测文件变化。双库专项使用 `go test -mod=readonly -count=1 -timeout 6m -p 1 -v -run '^TestSchedulerOutbox_TriggersOnQuotaAndEpochChange$' ./database`，另加 `-race` 重跑。两种模式的 SQLite 与 PostgreSQL 子项全部通过，无跳过。随后分别以 `go test -mod=readonly -count=1 -timeout 15m -p 1 -v ./database` 及加入 `-race` 复跑受影响的完整包，两次均为 549 个顶层通过、18 个顶层跳过，含子项均为 40 条跳过记录。最后一次虚拟机批次退出码为 0。全仓复跑清单摘要为 `ba7abaa41d786c6b1e84baef00ef370e854585e7a3d5857f69556c478431302c`，最后测试清单摘要为 `977fc6be0758fb37211504049ded3f0897e626ab1255760093b4390ef0d2bcfa`。清单仅覆盖传入虚拟机的 1,833 份文件，已与收尾时的业务工作树复核一致，项目文档等文件不计入摘要。

**B1–B2 交接。** 用户已确认本轮独立复核。真实上游协议、账号权益、价格、实际账单及生产性能仍未验证。第三阶段见下节。

<a id="stage-3"></a>

## 2026-12-27 · 3.1–3.6 双窗口准入与共享账本

**范围。** 在原业务工作树继续开发，沿用 `c5f0b27` 和既有未提交改动。只实现 C1–C5。保持原始默认调度，未开启真实付费或个人推理，未修改本机 Codex 配置、提交、部署或推送。配置约束、证据要求和恢复行为见[项目上下文](PROJECT_CONTEXT.md#quota-paced)。

| 工作包 | 代码与行为 | 对应验证 |
|---|---|---|
| C1 · 3.1、3.6 | `proxy/quota_{demand,admission,attempt,selection}.go` 将授权与诊断分开。先分配物理 ID，预留、Begin、最终写入与结算共用同一 ID。逻辑 ID 服务器生成，跨安全重试复用 | `TestQuotaAdmissionHTTPBoundary`、`ConsumeFence`、`NativeSelection`。无观察器、队列已关闭或已满仍校验。20 个并发调用含许可副本至多消费一次。撤权、取消、失效、断流、307、故障账本不产生违规发送 |
| C2 · 3.1、3.2、3.6 | `database/quota_{math,budget,budget_types,budget_auth,budget_observe,permit}.go`、两库迁移、`api_key_model_request_limits.go`、`auth/quota_admission.go`、`main.go`。独立正式表在事务内复核各窗、账单、共享上限、Key 权限及逻辑周计次，带到期扫描和活动隔离 | `TestQuotaFormal*` 覆盖最后一份竞争、重复 Begin/结算/中止、周计次、释放、跨代风险、迟到覆盖、撤权、故障和影子隔离。下游模型规则同时匹配别名和实际模型，重叠规则只计一次 |
| C3 · 3.3–3.6 | `auth/quota_{budget,pacer,selection}.go` 及 store、fast_scheduler、scheduler_wait_queue、external_dispatch。接入 Responses、Chat、Compact、Messages、图片、渠道与个人模拟出口、WS 两类连接和 steer。未接入的管理推理由 `admin/quota_inference.go` 及各任务入口拦截 | 三种引擎、四个旧模式、大小池、严格续链、占位复用、固定目标、信用不足、取消与排队。WebSocket 最终写入 ID 与获准、模拟上游收帧、结算记录相符。原生图片生成和编辑另测 9 种情形。10 个管理手动入口及相关后台任务验证未许可推理不发送 |
| C4 · 3.5、3.6 | `proxy/retry_exclusions.go`、`codex_auth_retry.go`、`handler*.go`、`images*.go`、`ws_transport_fallback.go`、`provider_*.go`、`personal_responses.go` 和 `proxy/wsrelay/`。明确拒绝、确定未发、未知写入、下游提交和工具风险分开处理 | 同身份过期恢复保留原门槛。未承诺免扣的 401、429 不自动退款。已提交、断流、1009、工具执行后无图片等场景不透明重放。独立搜索及 Messages 内部搜索在新模式提前拒绝 |
| C5 · 3.3–3.6 | `auth/provider_route.go`、`auth/quota_decisions.go`、`proxy/quota_{provider,ledger,usage}.go`。共用只读筛选和有界决策记录。按账号、模型、钱包、订阅、应用区分限流 | `TestProviderRouteReplay/quota_preview` 对比实际排序、付费回退关闭原因与跨 Key 隔离。无权限资源不出现在明细。验证报价过期、阶梯非单调、上限溢出、实际支出进位、过期权限缓存和探测不误核销 |

### C1–C5 本地验证

- 固定同层权重 5∶12∶18，3,500 次分配得到 500、1,200、1,800。20 秒任务并发 1/1/1，300 秒任务 1/2/2。5/h、并发 1 时校验逐分钟累计上界。193 个候选跨 4 段验证轮转，5,000 个账号进出及交错提案验证历史清理。
- 临时 PostgreSQL 19 与 SQLite 分别使用两个独立连接池，每轮各 50 个请求同时争最后一份 5h、长窗及 RPM，100 轮各 1 个成功，其余没有半扣。个人授权、手动及自动付费各加一轮 2×50。代理固定目标另做单进程 100 并发竞争。SQLite 不作为分布式部署依据。双库测试使用本地隔离数据，临时 PostgreSQL 已停止并清理。
- `go test -mod=readonly -count=1 -p 1 -run '^TestQuotaFormal' ./database` 系列双库用例普通构建及分组 `-race` 均通过。Windows ThreadSanitizer 在长测有地址恢复内部错误，保留每轮 100 个并发，将 SQLite 的 100 轮按轮号拆成 10 组并重跑异常组，PostgreSQL 100 轮单进程通过。授权竞争按库拆进程。既有 PostgreSQL 在线建索引遇到一次 40P01，后续初始化成功。另复测原模型周计次。
- Windows、Go 1.26.12，按 CI 在缺失的 `frontend/dist` 添加临时占位以满足 Go embed。首次无排除 `go test -mod=readonly -p 1 -count=1 -timeout 16m ./...` 未全绿。受限环境下个人 IPC 文件 ACL、SSH 及管理通道测试失败，普通用户权限重跑 `./admin ./internal/personalipc ./cmd/personal_oauth` 均通过。原有 `TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates` 在 Windows 报 CPU 计时不可用，未修改测试或降低阈值。
- 普通用户环境 `go test -mod=readonly -v -p 1 -count=1 -timeout 15m -skip '^TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates$' ./...` 返回 0。25 个含测试的包通过，6,818 个顶层 PASS。另有 35 个顶层和 31 个子测试按条件跳过，涉及平台计时、隔离 Redis/PostgreSQL、外部语料和真实上游等。显式排除的 CPU 门禁不计入通过或自动跳过。
- 全仓测试开始后，进一步收紧 `proxy/quota_ledger.go` 的临发身份、权限与付费载荷一致性检查，在 `proxy/quota_admission.go` 消费许可时复查模式，增加真实 SQLite 私有会话与模拟出口联测。最终文件以相同排除项和 `-timeout 12m` 重跑完整 `./proxy ./proxy/wsrelay`，两个包退出 0，3,485 个顶层 PASS、7 个跳过，不与上条累加。即使模拟凭据源仍交回原会话，数据库撤权后也无第二次写入。已有 10,000 请求开关对照保持一致，计次 9,000、拒绝 1,000，发送尝试 10,000。
- 定向 `go test -mod=readonly -count=1 -p 1 -race` 通过调度、路由预览、管理端及两条 WS 路径。最终代理组合重跑曾遇 Windows ThreadSanitizer 地址恢复错误。用 `go test -mod=readonly -race -c -o <临时程序> ./proxy` 编译一次，按 `TestQuotaAdmission*` 四组、`TestNativeImage*` 和 `TestQuotaWS*` 各一组独立运行，共 22 个顶层用例全部通过且无跳过。另以 `-race -run '^Test(QuotaAdmission|QuotaWS|NativeImage)'` 验证 `./proxy/wsrelay`。未将定向竞态记录为全仓竞态。
- 最终 `go vet -mod=readonly -p 1 ./...` 和 `go -C tools/protocolcheck test -mod=readonly -count=1 ./...` 均返回 0。测试后移除了本轮占位文件、空目录及专用测试程序。Git 基线和暂存区保持不变。
- 本轮三个独立 Node 模拟命令均退出 0，固定版本和结果见[下方离线回放](#stage-3-sim)。主夹具双窗 129 次超时，滚动预测 0 次，2,016 个观测点一致。未移植滚动预测或修改方案库。

**首次实施时的交接限制，后续见[独立审查](#stage-3-review)。** 未运行第三阶段 Linux 全仓回归、生产故障演练、真实账号与账单验证、前端构建或官方客户端验收。尚无真实付费价卡和逐笔核销集成。没有覆盖证据的 P 会继续占用预算，保守少发。独立审查应重点核查模式切换与在途请求、权限定版、长流隔离与恢复、最终写入许可、跨代风险及多实例负载。未经新授权不进入第四阶段。

<a id="stage-3-review"></a>

## 2026-12-27 · 第三阶段 C1–C5 独立审查

以业务仓库 `main` 的 `c5f0b27` 和未提交工作树为准。按授权、账本、选号、发送和结算逐层核查，分别复核 HTTP、WS 两条路径、个人及渠道模拟出口、管理任务和旧调度。仅处理 3.1–3.6。保持 `round_robin` 默认值，未启用真实出口、开启第四阶段、修改本机 Codex 配置、提交、部署或推送。

### 发现与修复

| 工作包 | 发现与影响 | 修复位置与回归证据 |
|---|---|---|
| C1 · 发送许可 | 模式切走又切回后，先前的许可仍能消费。没有观察器的旧请求还可能跨入强制模式。自定义头可以使令牌或工作区与预留不符。重复 JSON 键可能导致读取的模型与实际请求不同 | `auth/store.go` 发布调度代次。请求入口、预留及消费见 `proxy/quota_{demand,admission,attempt}.go`、`proxy/executor.go`、`proxy/upstream_trace.go`。核对实际令牌和唯一工作区头，拒绝歧义 JSON，排队前检查即将释放的明文。未交给传输层的请求关闭正文。见 `TestQuotaReviewWriteBoundary` |
| C2 · 双窗和共享维度 | 同一主体的身份可能错误消耗其他身份才有的窗口。外部消耗刚好抵消速率时，浮点残差可误放。等待至信用恢复时，另一窗口可能已经失效 | `database/quota_{math,budget,budget_types,permit}.go`、`auth/quota_admission.go` 和 `proxy/quota_ledger.go`。先精确扣除外耗，再转浮点权重。报价、锁定、预留、临发和主动探测按绑定筛窗，保留共享硬上限。见 `TestQuotaPacedExternalRateCancellationAndJointExpiry`、`TestQuotaPacedProbeCannotRefreshUnboundWindow`、`TestQuotaFormalReview` |
| C2 · 凭据、计次与恢复 | 仅有 AT 的账号更换令牌可能未升代。旧许可可能跨过周计次边界，或在名单变更后继续生效。跨多代的迟到确认、单条故障阻断整批回收也可能影响后续可用量 | `database/{codex_refresh,api_key_model_request_limits,quota_budget_auth,quota_budget_observe,quota_permit}.go`。复核凭据、到期和授权，约束计次租期并兼容旧模式。按代确认，逐条回收。见 `TestQuotaFormalReview`、`DelayedCoverage`、`RecoveryFault`、`WeeklyDeadline` |
| C2 · 付费与 TPM | 非付费 TPM 报价可能低于硬上界。单项费率为零时，费用可核算但估算用量不足以减少 TPM 预留 | `auth/quota_pricing.go`、`proxy/quota_ledger.go`、`database/quota_budget_auth.go`。报价时核对协议、产品、币种、版本及阶梯。TPM 调减要求输入和输出都有本协议的精确证据。见 `TestQuotaAdmissionTariffAndCaps` |
| C3 · 选号兼容 | 严格绑定等待或预留中被替换可能改派。重载的同 ID 账号可误用旧占位，最后一个可用派发名额也可能被本次占位反向阻断 | `auth/quota_selection.go`、`auth/quota_pacer.go` 和 `auth/{dispatch_count_limit,external_dispatch,fast_scheduler,store}.go` 复核绑定、账号实例、模式及调度历史，`auth/provider_route.go` 同步约束路由预览。见 `auth/quota_pacer_review_test.go`。三引擎各 3,500 次按 5∶12∶18 分配，均为 500、1,200、1,800 |
| C3、C4 · WebSocket | 握手头与账号不符、静默连接关闭后读租约残留、排队超时、迟到取消、后续 steer 首帧用量归属错误，以及禁止重放时吞掉错误 | `proxy/{openai_responses_ws,responses_ws,responses_ws_interrupt,responses_ws_steer}.go`、`proxy/wsrelay/{executor,read_pump}.go`。复核握手、回合与原截止时间，清理等待者和读租约。两包共 10 个 `TestQuotaWSReview*` |
| C4 · 重试与反馈 | 退避可能耗尽剩余等待时间。续租或写入确认失败后不应再授权重试。迟到的响应、WS 帧和主动探测可能覆盖新身份的状态 | `proxy/{handler,quota_admission,quota_usage,codex_usage_frames,usage_wham}.go`。共用准入截止，失败后禁止透明重试。拒绝已知身份不匹配的反馈。见 `TestQuotaReviewRetryDeadline`、`TestQuotaReviewWriteBoundary` 和 `TestQuotaWSReviewIdleFeedbackGeneration` |
| C5 · 配置与审计 | 非法模式或保存失败可能导致内存先退出强制模式。独立审核供应商的分析请求还有单独的发送入口。部分决策缺失可查的策略版本 | `admin/{handler,quota_inference,prompt_intelligence_ai}.go` 在保存成功后切换，阻断未准入的分析请求和模式切换后的重定向。见 `TestQuotaModeSettingsCommitFence` 和 `TestQuotaModeBlocksReviewAnalysisAndStaleRedirect`。`proxy/quota_selection.go` 对有报价的事件补入策略版本 |

### 本地定向验证

- 修复前 `go test -mod=readonly -count=1 -timeout 4m -p 1 -run '^TestQuotaReview' ./proxy` 中两个跨模式许可、异令牌、重复工作区头、转义重复模型键和迟到反馈共 6 个子例失败。修复后均通过，未发路径无活动或预留残留。补测旧探测不可改写套餐、重试等待和未知状态。
- Windows 复跑 `go test -mod=readonly -count=1 -timeout 6m -p 1 -run '^Test(QuotaReview|QuotaAdmission|QuotaWS|QuotaPooled|NativeImage|Provider|WaitBeforeRetry)' ./proxy ./proxy/wsrelay` 通过。并行编辑阶段的跨包编译与 vet 曾读到新旧不一致的符号，未计为通过。冻结后 `go vet -mod=readonly -p 1 ./auth ./database ./proxy ./proxy/wsrelay ./admin` 退出 0。
- Windows 另跑 auth 全包、选号定向竞态、管理端开关、SQLite 正式账本及旧 Key 计次、WS 两种连接定向回归。独立方案库未修改，重新执行[三份模拟](#stage-3-sim)，均退出 0。10,080 次合成请求中原配速超时 129 次，滚动模拟 0 次，仅作实验对照。

### Linux 全量与竞态验证

本地临时 QEMU/WHPX 虚拟机只启用回环网络。使用 Linux amd64、Go 1.26.12、CGO、GCC 12.2、PostgreSQL 15.18 和 Redis 7.0.15，以非特权用户执行。输入为 1,861 份 Go 源码、模块及离线测试所需文件，清单 SHA-256 为 `0ed34d3d8224059ee3d7fe5a9fbf6bb3b984b0d0df197073d34b8818bfa40db7`。仅在来宾临时目录加入前端嵌入占位，不包含前端构建验收。预编译使用空匹配，仅用于预热缓存。

- 在根模块运行 `go test -mod=readonly -count=1 -timeout 15m -p 1 -v ./...`，再加入 `-race`。两种模式均无 `-skip`、`-short` 或测试名过滤。使用 `QUOTA_TEST_POSTGRES`、`PERSONAL_TEST_POSTGRES` 和 `PERSONAL_TEST_REDIS` 连接来宾内的临时服务。
- 独立模块执行 `go -C tools/protocolcheck test -mod=readonly -count=1 -timeout 12m -p 1 -v ./...`，另加 `-race` 复测。模块内的协议对照工具按自身配置调用本地探针。
- 取[前轮隔离清单](#protocol-b12-review)中 47 个相关测试名。分别对 `./cache`、`./database`、`./proxy` 执行 `go test -mod=readonly -p 1 [-race] -c`。从包目录逐个执行 `-test.count=1 -test.timeout=18m -test.v -test.run '^名称$'`。每次使用单独的数据库和 Redis 进程，通过 `CODEX2API_TEST_POSTGRES_DSN` 和 `CODEX2API_TEST_REDIS_ADDR` 提供地址。按测试名核实通过与跳过，子项和补测不重复加到主套件通过数。

**首轮发现。** 普通回归 6,849 个顶层通过、32 个顶层跳过、2 项失败。竞态回归 6,835 个顶层通过、45 个顶层跳过、3 项失败。两轮均为 23 个测试包通过、2 个测试包失败、5 个包无测试。均未报告数据竞态。两次各有 147 个 `TestQuota*` 顶层通过。两库的 `TestQuotaFormalLastUnit` 每种构建分别完成 100 轮，合计 400 轮，40,000 次申请，每轮 1 个获准。以下为原始失败及复核方式。

- 两种构建均复现 `TestResponseBindingsReleasedAfterRealDownstreamCancellation` 超时。关闭先于读协程回报失败时，本轮修改的 `markConnBroken` 在已关闭分支漏记异常。现于锁内先记录异常，对已关闭响应跳过再次移除，保护下一回合的连接。新增 `TestQuotaWSReviewLateReadFailure` 固定两种交错次序。Windows 原取消、迟到回调和静默对端合跑 10 轮通过。
- 普通构建场景 25 的快照 CPU 倍率在 1 MiB 至 2 MiB 之间为 2.52，高于 2.50。扫描和事件投影未超限。该用例直接测输出防护，不经过额度准入。保持基准、输入、统计口径与门槛不变。
- 竞态构建 `TestSchedulerWaitHeartbeatPreservesOneAdmission` 只写 1 次心跳，排队、选号均为 1，退出等待人数为 0。35 ms 的真实时间受进程调度影响。改用 `testing/synctest` 驱动原定时器，保留 5 ms 间隔、35 ms 截止、至少两次心跳与全部队列断言。Windows 竞态复测 20 轮通过。
- 竞态构建旧模式 `TestMessagesCatchAllDiscardsExplicitErrorEventAfterPartialOutput` 的本地模拟服务器收到 3 次调用，期望 2 次。首轮日志显示一次显式重试，无法仅凭该日志判定额外调用的来源。保留原用例、次数和输出隔离断言。Windows 单独 `-race -count=15` 通过。

**隔离服务补测。** 首轮普通、竞态各 47 次进程调用均退出 0，各有 46 个顶层通过、1 个顶层跳过。顶层 `TestIntelligenceCheckNewAccountConcurrentSettings` 使用 SQLite，按设计跳过。同一逻辑在 `TestIntelligenceCheckPostgres/concurrent_defaults` 两轮通过。周计次中 SQLite 跳过的亚秒精度与 PostgreSQL 时区子项在数据库专项运行，另核对 `TestProviderResourceMigrations/postgres`。两轮 `TestCodexHTTPRefreshCluster` 各 600 个子项通过。该补测只覆盖首轮快照，不与根模块总数累加。

**修复后复测。** 第二份清单仍为 1,861 个文件，SHA-256 为 `249cb2cd4b57490c3a6a30032ba1d0ee1af6ac3ed85316cd429de89bbe812f42`。相对首轮仅 `proxy/wsrelay/executor.go`、`proxy/wsrelay/quota_review_test.go` 和 `proxy/scheduler_queue_error_test.go` 有变化。首次复测启动因临时汇总脚本语法错误终止于测试开始之前，不计为测试结果。修正脚本后通过 Bash 语法检查，按相同清单重启。Windows 五包 vet 再次通过，`admin/handler.go` 的 gofmt 差异仅为换行符，未整份改写。

| 专项 | Linux 命令及结果 |
|---|---|
| CPU 线性门槛 | `go test -mod=readonly -count=5 -timeout 6m -p 1 -v -run '^TestAcceptanceScenario25_LinearScalingRatiosDetailed$' ./proxy`，5 次通过。快照 1 至 2 MiB 的倍率依次为 2.00、2.42、1.94、2.20、2.11 |
| 旧模式重试和排队 | `go test -mod=readonly -count=20 -timeout 8m -p 1 -v -run '^Test(MessagesCatchAllDiscardsExplicitErrorEventAfterPartialOutput\|SchedulerWaitHeartbeatPreservesOneAdmission)$' ./proxy`，另加 `-race`，各 40 次顶层通过 |
| 取消与迟到回调 | `go test -mod=readonly -count=10 -timeout 8m -p 1 -v -run '^Test(ResponseBindingsReleasedAfterRealDownstreamCancellation\|QuotaWSReview.*)$' ./proxy/wsrelay`，另加 `-race`，各 50 次顶层通过 |

### 最终全仓结果与交接

沿用上述未过滤命令，根模块两轮均返回 0。下表只统计修复后最终快照，跳过项不计通过，含子项跳过记录已包含顶层跳过。两次均未出现 `WARNING: DATA RACE`。

| Linux 构建 | 通过包 / 无测试包 | 顶层通过 / 跳过 | 含子项跳过记录 | TestQuota / TestProvider 顶层通过 | 最后一份竞争 SQLite / PostgreSQL |
|---|---:|---:|---:|---:|---:|
| 普通 | 25 / 5 | 6,852 / 32 | 55 | 148 / 48 | 100 / 100 轮 |
| 竞态 | 25 / 5 | 6,839 / 45 | 68 | 148 / 48 | 100 / 100 轮 |

- 两种构建各验证双库两个连接池每轮各 50 个并发申请，400 轮每轮只有 1 次获准，未发现部分扣减、重复获准或负活动数。此处只计最终快照，未与首轮相加。没有跳过 `TestQuota*`。独立协议模块两轮各 4 个顶层通过、0 跳过，检查 44 个本地用例，契约违规均为 0。
- 场景 24 普通与竞态的首包 P95 增量均为 0.00 ms，CPU 增量分别为 −2.22% 和 +6.40%。场景 25 快照 1 至 2 MiB 与 2 至 4 MiB 倍率分别为 2.13、2.05 和 2.17、2.10，均在 2.50 门槛内。虚拟机计时仍有波动。初次的 Messages 额外调用未在专项、最终普通或竞态全仓复现，根因尚未定位，不能声称已消除。
- 跳过主要涉及另配隔离库或 Redis 的测试、真实上游、在线价格与外部语料，以及竞态模式中受限的部分输出扫描用例。详见本节隔离服务补测。未接触真实账号、上游或生产数据。数据库并发测试验证两个独立连接池，不覆盖多机网络分区、在线切换或真实费用对账。
- 关机前后核对最终输入清单与工作树一致，宿主机已清理本轮临时虚拟机目录和虚拟磁盘。业务仓库未提交，暂存区为空，独立方案库未修改。未构建前端、修改本机 Codex 配置、部署或推送。

**后续。** 本阶段审查已确认。生产强制准入和付费回退仍保持关闭。模式代次限当前进程，跨实例配置传播、真实价卡及逐笔覆盖、生产故障演练仍须后续验证。

<a id="stage-4"></a>

## 2026-12-27 · 第四阶段 4.1–4.5 需求预测与滚动调度

用户已确认 C1–C5 的审查结果。本轮仅开发 D1。基线 `main` 的 `c5f0b27` 加前期未提交工作树，方案版本 `f7d2ec3`。未进入第五阶段，未修改本机 Codex 配置，未连接真实账号、部署、提交或推送。试点开关保持关闭。详见[运行条件和假设](PROJECT_CONTEXT.md#rolling-plan)。

### 代码与约束

| 任务 | 实现和自动化覆盖 |
|---|---|
| 4.1 | `database/quota_demand_bucket.go` 保存按 UTC 到达小时归组的去重贡献。`proxy/quota_{demand,demand_bucket,selection,admission,attempt}.go` 以及 HTTP、Messages、图像、个人和渠道模拟出口、WS 和 steer 入口区分回合、实发、未发、未知、取消与结束。`auth/quota_selection.go` 传递严格归属与实际可复用偏好。覆盖乱序、重发、续链和缓存证据。 |
| 4.2 | `auth/quota_forecast.go` 和 `quota_plan_routes.go` 读取完整历史和已知批次，按授权、模型、成本、协议及绑定拆分。`database/quota_plan_inputs.go` 在只读快照上筛选个人选择、账号与模型计次。禁止读取未来实测，缺报价不计付费容量。 |
| 4.3 | `auth/quota_simulator.go` 复制预算、在途、重置、轮询与序号状态，按事件推进，30 秒截止可取等号。先保护绑定需求。账单和应用共享维度只保留一份，重发重复消耗物理预算但同一规则的逻辑计次只扣一次。长期推演依赖新一代额度会按期出现的假设，不能预支到真实账本。 |
| 4.4 | `auth/quota_planner.go`、`quota_reference.go`、`quota_channel.go` 对比七个 k 值和四个情景。按常态缺口、三类压力缺口之和、较小 k 依序选择。渠道从 `ExplainRoute` 的合法候选中排序，保留手动和续链归属。按平台输出流量和原币估价，不足额单列。 |
| 4.5 | `database/quota_plan.go`、`postgres.go`、`sqlite.go` 负责迁移、租约、版本、分段、序号、实际选择比例和到达误差。`auth/quota_plan_store.go`、`store.go`、`quota_{observation,observer,admission,decisions}.go`、`codex_refresh_wait.go` 和 `main.go` 启停、合并失效事件并限制读取和计算时间。旧计划、无历史、版本不符或读取超时仍执行实时预算检查。 |

**实施中修正。** 复查时发现已知批次会被提早到小时开头、模型剩余次数可能被多个目标重复使用、等待重试重复取号、同分渠道回放顺序和实际顺序不同、软偏好在预留冲突后漏记。现按实际时间、共享规则、逻辑回合和首次可复用偏好处理。代理回归还暴露了缺少上游归属的旧 WS 续链空指针，已给 `responses_ws.go` 增加空值检查。Windows 周额度测试的纳秒时间戳偶尔重复，`database/api_key_weekly_reset_test.go` 改用唯一夹具 ID，不改变业务计次。计次重试测试的报价有效期和成本样本主键也已纠正。

### 回放与性能证据

- `TestQuotaDemandBuckets` 验证 100 次到达、90 次首次写入、95 次总写入。倍率 95/90，实发比 95/100。亲和 6/10，可信缓存输入 800/1,000，缺分母保持未知。无对照价卡时不推算费用节省。
- 在独立方案仓库复跑 `node simulations/affinity.cjs`、`node simulations/dual-window.cjs`、`node simulations/rolling.cjs --verify`，均通过。`TestQuotaReference*` 核对三组各 2,016 点的整序列摘要、201 次短窗和 6 次周窗换代、每次发送的信用与用量边界。14 天 10,080 次请求中，平滑加权、周重置优先、滚动超时分别为 129、0、0。滚动前 48 小时 A/B/C 为 16/703/721，前 12 轮选 15，随后为 0。低估、压力、峰谷和五档预测时长均按计划单独对照。峰谷交替时滚动有 266 次超时，多于固定周优先的 247 次。不可据此承诺真实服务表现。
- `TestQuotaReplayIsolatedChannelsAndPersonal` 每个情景重复 100 次。缺口、余额未知、Kilo 到期、禁付费、别名、移交、切换、当前选择、未知 429、无短窗均一致。`TestQuotaPlanRoutes*` 在隔离库内验证权限、共享计次、能力、禁付费、授权过期和旧版回退。`TestQuotaPlanArrivalErrors` 以实际到达减预测，仅读取已完整的相对小时。
- `go test -mod=readonly -p 1 -count=1 -v -run '^TestQuota(Plan|Demand)' ./database` 连接仅监听回环的临时 PostgreSQL 19 和隔离 SQLite，10 组各跑两种数据库，全部通过。100 轮交替接管、100 轮同时竞争、撤权、提交前过期、64 路并发取号与回报去重通过。跨沙箱连接首次失败，改为同一环境启动、验证、关闭。既有 `usage_logs` 在线索引与建表并行时出现 40P01 日志，自动重试后测试通过。未注入真实生产故障。
- Windows amd64、Go 1.26.12、`GOMAXPROCS=2`。`go test -c -mod=readonly -o <临时程序> ./auth` 后每个进程用 `-test.run=^$ -test.bench=^BenchmarkQuotaPlan100$ -test.benchtime=1x`。100 个主体、168 小时、每小时 30 次、七档四场景。首次 61.32 秒未达标。对无外部消耗且可精确判定的候选优化排序，保留获选完整复核和一致性断言。最终独立进程 20 次，最近秩 P95 为 9.06 秒，最大 10.85 秒，小于 60 秒。按 150 毫秒间隔采样，单进程累计 CPU 时间最高约 11.89 秒，峰值工作集最高约 44.77 MiB。仅度量 `Build`，不含采样、数据库及网络。初步结果可能受并行测试负载影响。

### 回归与交接

- 常用回归命令为 `go test -mod=readonly -p 1 -count=1 -timeout 12m ./auth ./proxy ./proxy/wsrelay ./database ./admin`。中途构建曾读取并行编辑中的旧类型，重新编译后解决。首次完整运行还触发了上述夹具、WS 空指针、Windows CPU 计时及管理端私有 IPC 限制。分包复测结果如下。

| 最终检查 | 结果 |
|---|---|
| `./auth`、`./database`、`./admin` | 分别通过，耗时 69.778、48.735、96.177 秒。沙箱中五项个人通道测试无法创建私有 IPC，管理包改以普通用户权限复测。安装依赖和个人配置未改动。 |
| `go test -mod=readonly -p 1 -count=1 -timeout 14m -skip '^TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates$' ./proxy ./proxy/wsrelay` | 131.463、12.303 秒，通过。原 CPU 计时用例在 Windows 报 `process CPU timer unavailable`。未修改门槛，不计为通过。需外部服务或其他平台的默认跳过项同样不计。 |
| `go test -race -mod=readonly -p 1 -c` 和按名称分进程复测 | 对 `auth`、`proxy`、`database` 匹配 `^TestQuota(Plan\|Forecast\|Demand\|Channel\|Reference\|Replay)` 的 21、8、10 项分别执行。SQLite 竞态的租约用例曾遇 Windows ThreadSanitizer 地址恢复错误，设进程级 `GORACE=history_size=4 halt_on_error=1` 独立重跑全部 100 轮通过。PostgreSQL 运行了常规测试，未运行竞态。 |
| 竞态复验 | 并行执行时有两次观测超出 100 毫秒读计划时限，按设计回退。将发号并发测试与计时分开，另测已取消的读取不发号，生产时限不变。`go test -race -mod=readonly -p 1 -count=1` 在 `./auth` 覆盖 Plan、Replay、Forecast、Channel，在 `./proxy` 覆盖 QuotaDemand、ResponsesWSMultiplex，在 `./proxy/wsrelay` 覆盖 QuotaWS、QuotaPooled，分别通过。最后的定向运行未报告数据竞争。 |
| 静态检查 | `go test -mod=readonly -p 1 -run '^$' .` 编译根包，`go vet -mod=readonly -p 1 ./...` 及最终五包复验通过。仅为 Go embed 临时创建空前端目录中的占位文件，已清理。`git diff --check` 和暂存差异检查通过。未跟踪新增文件另行检查。 |

**开发轮次交接。** 当时尚未进行 Linux 全仓回归和全仓竞态。后续审查和实测见下节。

<a id="stage-4-review"></a>

## 2026-12-27 · 第四阶段 D1 独立审查与修复

以 `main` 的 `c5f0b27` 及原有未提交工作树为基线。分别审查需求采集、授权与容量、滚动求解、发布和真实选号，交叉复查排队与多实例时序。未改生产开关、管理界面或本机 Codex 配置，未使用真实凭据、部署、提交或推送。保留第三阶段实时预留、发送许可和旧调度路径。

### 本次发现及修复

| 影响 | 修复及证据 |
|---|---|
| 4.1 错误归因或样本残缺会污染到达量、尝试倍率和缓存分母 | `proxy/{handler,images_native_forward,provider_dispatch,responses_ws,responses_ws_steer,quota_demand_bucket}.go` 与 `database/quota_demand_bucket.go` 按回合归属处理超时、取消、流内失败、图片重绑定及 steer 移交。缺写入证据保留未知，冲突缓存样本不进入可信分母。两包 `quota_demand_bucket_test.go` 覆盖乱序和终态。 |
| 4.2 非整点偏移、拆批取整及稀疏组会放大压力需求 | `auth/quota_forecast.go` 按相对小时与 UTC 已完成同期桶的重叠加权，普通到达和已知批次共用累计倍率。`auth/quota_planner.go` 在池内累计增加 10% 尝试。见 `TestQuotaForecastBatchRoundingAndRelativeHour`、`TestQuotaPlanSparseStress`。 |
| 4.2–4.4 将受限账号或不兼容渠道算作可用，别名下的模拟顺序与实际不一致 | `auth/quota_{plan_routes,channel}.go` 和 `database/quota_plan_inputs.go` 补齐套餐、实际模型与别名、协议、私有范围、凭据有效性、共享冷却和付费上限判断。报价不完整或不同成本组排序不兼容时沿用授权路由顺序。扩展来源摘要，配套三份测试文件验证撤权、并发限制和配置漂移。 |
| 4.3 串行重试可能凭空派发、跨小时延长等待或错误占用其他代次 | `auth/quota_simulator.go` 让后一次尝试依赖上一次派发与完成，共用原始 30 秒和逻辑计次，按实发重复扣物理预算。随等待、冷却及实际服务时间移动固定流量保护，检查中间重置边界。共享主体在途按主体去重，未知占用不提前释放。近端保留分钟边界，远端每次尝试仍推进真实代次。见 `quota_simulator_test.go`、`quota_planner_test.go`。 |
| 4.5 本机时钟偏差、旧任期回写或过期清理可能影响新计划 | `auth/{store,quota_plan_store}.go` 和 `database/quota_plan.go` 用进程代次立即停用旧计划，异步撤下共享计划并在失败后重试。发布事务内复核来源摘要，不发布无候选或无分段结果。同策略编号仍核对排序和汇率。超时只清理匹配的未发布租约，保留历史和递增版本。其他实例在同池有效周期内复用胜出计划。 |
| 4.5 排队反复取号、预留冲突后沿用旧排序、停止时并发重启 | `auth/quota_selection.go` 和上述 Store 文件为直接等待调用保留回合序号，冲突后在原 100 毫秒内重查，失效即回退，不上报旧选择。合并失效唤醒，关闭后禁止残留任务。新增 `auth/quota_plan_review_test.go` 与 `database/quota_plan_review_test.go` 验证竞争接管、迟到清理、跨连接撤下、回滚、等待重选和启停。 |

### 本地验证

- Windows amd64，Go 1.26.12，CGO。运行 `go test -mod=readonly -p 1 -count=1 -timeout 12m -run '^TestQuota(Plan|Replay|Forecast|Channel|Demand|Reference)' ./auth ./database ./proxy`，三包通过。另将发布、失效、等待和启停定向用例连跑 3 次，并用 `-race` 复跑 1 次。五包 `go vet -mod=readonly -p 1 ./auth ./proxy ./proxy/wsrelay ./database ./admin` 通过。Windows 跳过的 PostgreSQL 项单列在 Linux 下核实。
- `TestQuotaShadowSelection10000` 对照原路径和影子采集，两侧各 10,000 次到达、9,000 次计费、1,000 次拒绝、1,000 次重试、10,000 次物理发送。100 主体 `BenchmarkQuotaPlan100` 单次约 7.69 秒，仅作本轮性能抽查，未重测 P95。
- 在方案库 `f7d2ec3` 复跑 `node simulations/affinity.cjs`、`node simulations/dual-window.cjs` 和 `node simulations/rolling.cjs --verify`，均退出 0。Go 的 `TestQuotaReference*` 继续核对固定轨迹。14 天合成 10,080 次到达，双窗平滑加权、固定周优先和滚动分别超时 129、0、0 次。峰谷交替时滚动 266 次，固定周优先 247 次。离线对照不能证明真实需求预测误差或服务水平。

### Linux 虚拟机验证

本机 QEMU/WHPX，Linux amd64，Go 1.26.12，GCC 12.2，CGO，PostgreSQL 15.18 和 Redis 7.0.15。来宾仅有回环网络，以普通用户运行。白名单打包 Go 文件、模块与离线夹具，来宾内临时加入 Go embed 所需首页占位，未做前端验收。测试按顶层统计，跳过不计入通过。独立模块和隔离服务补测不并入根模块数字。

**首轮。** 1,885 个输入文件的清单 SHA-256 为 `da6b347505841ef7628a8ecfd23573da3f285492d0e095da8fa8a587827ffe05`。启动时设置来宾内的 `QUOTA_TEST_POSTGRES`、`PERSONAL_TEST_POSTGRES`、`PERSONAL_TEST_REDIS`。用 `GOMAXPROCS=4`、`go test -mod=readonly -count=1 -p 1 -timeout 20m -v ./...` 及加 `-race` 的同一命令。独立模块另用 `go -C tools/protocolcheck test -mod=readonly -count=1 -p 1 -timeout 15m -v ./...` 和竞态版本。未使用 `-skip`。

- 根模块普通 6,904 通过、32 跳过、0 失败。竞态 6,890 通过、45 跳过、1 失败，无数据竞争报告。两轮各有 52 个 D1 顶层测试通过，独立模块各 4 项通过。
- 唯一失败为旧模式 `TestChatCompletionsCatchAllDiscardsOutputFromFailedAttempt`，模拟服务器计数 3，预期 2。首轮日志显示遥测解析测试在 02:49:26、该 Chat 用例在 02:50:26 开始，间隔与全局指标定时器相符。没有第三次请求的路径，无法断定该次额外调用来自遥测。
- 在 `proxy/handler_loose_ttft_retry_test.go` 新增交错请求验证。修复前两个模拟服务器均把 2 次推理和 2 次遥测计为 4 次推理。现在仅将两条确切的遥测 POST 路径与推理分开。`proxy/codex_telemetry_test.go` 为三个终态测试使用本地内存队列并验证每次汇总一批指标，防止后台任务串入其他用例。保留原有 2 次推理和失败输出隔离断言，生产重试与遥测逻辑不变。Windows 下交错请求、三项遥测及 Chat、Messages 重试共 6 项各跑 10 轮通过。
- 另将 47 个依赖隔离服务或含相关子项的顶层测试逐一按包启动独立测试进程，使用 `go test -mod=readonly -p 1 -c` 和竞态版本，每次创建独立库并清空来宾测试 Redis。设置 `CODEX2API_TEST_POSTGRES_DSN`、`CODEX2API_TEST_REDIS_ADDR`。普通、竞态各 46 个顶层通过、1 个跳过，含子项各有 3 条跳过。`TestIntelligenceCheckNewAccountConcurrentSettings` 在 SQLite 按设计跳过，PostgreSQL 的 `concurrent_defaults` 两次通过。`TestCodexHTTPRefreshCluster` 各 600 个子项通过。此补测只对应首轮。

**修复后整仓复跑。** 纳入等待重选、超时清理、同池复用、发布后数据库取时的超时保护、关闭时的丢样计数及测试隔离改动。两次来宾启动使用相同的 1,885 个输入文件，清单 SHA-256 均为 `c3695ecae89930cd118ec354af3113c54545ac06fe40d4d8460df781c375c727`。普通回归设置 `GOMAXPROCS=2`，根模块用 `-p 3`。同样配置的竞态轮中，8 GiB 来宾内存不足，内核终止了 `security/promptfilter` 进程。24 包通过、1 包失败，这一轮不计为通过。随后用 `GOMAXPROCS=4`、`go test -mod=readonly -count=1 -p 1 -timeout 20m -v -race ./...` 串行重跑整仓，独立协议模块也重跑竞态。未更改测试门槛或排除用例。

| 最终 Linux 根模块 | 通过包 / 无测试包 | 顶层通过 / 跳过 / 失败 | 含子项跳过记录 | TestQuota / 其中 D1 / TestProvider 通过 |
|---|---|---|---|---|
| 普通 | 25 / 5 | 6,906 / 32 / 0 | 55 | 201 / 53 / 48 |
| 竞态 | 25 / 5 | 6,893 / 45 / 0 | 68 | 201 / 53 / 48 |

- 无数据竞争报告。独立模块 `tools/protocolcheck` 普通、竞态各 4 项通过。另以 `go test -race -mod=readonly -p 1 -count=10 -timeout 8m -v -run '^Test(AttemptSequenceIsolatesResinTelemetry|CodexTelemetry(TimingProbeRecordsParse|ParsesWebsocketSSE|BodyCloseRacesRead)|ChatCompletionsCatchAllDiscardsOutputFromFailedAttempt|MessagesCatchAllDiscardsExplicitErrorEventAfterPartialOutput) ./proxy` 复核遥测和失败重试，最终 60 次通过。全仓两轮的场景 24、25 和万次影子对照均通过。
- D1 按顶层名称前缀 `TestQuota(Plan|Replay|Forecast|Channel|Demand|Reference)` 统计。两轮均无 `TestQuota*` 跳过记录。SQLite、PostgreSQL 各执行 11 组需求和计划专项，包含各 100 轮交替接管与同时竞争、64 路取号、撤销与超时隔离。两库的最后一份预算竞争在两种构建各执行 100 轮，共 400 轮、40,000 次申请，每轮恰好一份获准。
- 跳过项涉及独立服务环境、真实上游、在线价格、外部语料和竞态模式下受限的扫描测试，未计入通过。上面的独立服务补测和重试专项未与根模块相加。
- 收尾检查覆盖 `git diff --check`、暂存差异、未跟踪文件、28 个本轮 Go 文件的 `gofmt -l` 及三份文档和所改 Go 文件的尾部空白。业务仓库仍有前期未提交工作，暂存区为空。方案仓库无改动。 ./proxy` 复核遥测和失败重试，最终 60 次通过。全仓两轮的场景 24、25 和万次影子对照均通过。
- D1 按顶层名称前缀 `TestQuota(Plan|Replay|Forecast|Channel|Demand|Reference)` 统计。两轮均无 `TestQuota*` 跳过记录。SQLite、PostgreSQL 各执行 11 组需求和计划专项，包含各 100 轮交替接管与同时竞争、64 路取号、撤销与超时隔离。两库的最后一份预算竞争在两种构建各执行 100 轮，共 400 轮、40,000 次申请，每轮恰好一份获准。
- 跳过项涉及独立服务环境、真实上游、在线价格、外部语料和竞态模式下受限的扫描测试，未计入通过。上面的独立服务补测和重试专项未与根模块相加。
- 收尾检查覆盖 `git diff --check`、暂存差异、未跟踪文件、28 个本轮 Go 文件的 `gofmt -l` 及三份文档和所改 Go 文件的尾部空白。业务仓库仍有前期未提交工作，暂存区为空。方案仓库无改动。

**尚需验证。** 队列丢样、外部消耗和真实成本变化可能造成偏差。共享计划异步撤下有传播时间，数据库不可用时仍按实时账本限制发送。未做生产规模授权摘要开销、跨主机分区与恢复、真实订阅或付费校验。第五阶段未开始，停留在 D1 等待用户确认。

<a id="stage-5"></a>

## 2026-12-27 · 第五阶段 5.1–5.6 与 E1–E5

**范围。** 用户确认第四阶段审查后从 5.1 开始。工作树基于 `main` 的 `c5f0b27` 及前四阶段未提交改动。独立方案库 `f7d2ec3`。没有启用真实策略或接入真实账号，没有进入第六阶段、修改本机 Codex 配置、部署、提交或推送。测试用本机临时 SQLite、回环 PostgreSQL 19、合成请求与浏览器模拟服务。

### 实现索引

| 工作项 | 源码与行为 |
|---|---|
| 5.1–5.3 配置 | `main.go`、`admin/handler.go`、`admin/quota_settings.go`、`database/quota_policy.go`、PostgreSQL / SQLite 设置迁移、`scheduler_outbox.go` 及 `auth/quota_policy.go`、`scheduler_outbox_consumer.go`。完整策略与模式一起提交，检查版本、范围、冲突与存活实例，事务后发布不可变快照。旧写入口保留保护，漏事件由独立心跳补拉。 |
| 5.4、5.6 监控 | `admin/account_live.go`、`quota_live.go`、`quota_plan.go`、`database/quota_dashboard.go`、`auth/store.go`、`quota_dashboard.go`、`quota_decisions.go`、`quota_planner.go`、`codex_refresh_wait.go`、`token.go`。按页读取映射、账本、影子值、年龄、债务、速率和并发。预测仅展示有效计划的可发尝试、缺口和重置点。决策按有限原因、阶段和动作投影，区分上游冷却与权限拒绝，隐藏个人记录和内部标识。 |
| E1–E4 六渠道 | `admin/provider_routes.go`、各层 `provider_dashboard.go`、`database/provider_prices.go`、`quota_shadow.go`、`proxy/quota_provider.go`。新增资源与审计、静态模型历史、逐项差异确认、按原币或 credits 的版本价卡、日月上限及只读预览。路由版本、权限快照和有效价卡需重新核验。 |
| 5.5 后台 | `frontend/src/pages/{Settings,Accounts,APIKeys,ModelPricing,SchedulerBoard,Operations}.tsx`、`components/Quota*.tsx`、`ResourceDashboard.tsx`、`provider-admin/`、`api.ts`、`types.ts`、实时状态钩子、合并函数和四语词表。对话框开启时才请求额度扩展，按版本和采样时刻合并。设置提交冲突重读并要求重新确认，额度按百分数输入。 |
| 所有者隔离 | `cmd/personal_oauth/{main.go,dashboard.go,dashboard.html}`、`internal/personalipc/channel.go`、`admin/personal_oauth.go`。普通后台只显示说明。本人从同机终端启动[独立窗口](PERSONAL_OAUTH.md#owner-window)，使用一次性配对、限时会话、单飞和序号，私有操作仍经原双向 TLS。受限权限按白名单展示，跨主机继续走原 SSH 移交。 |

### 自动化与交互验证

- `go test -mod=readonly -count=1 -p 1` 配合 `-run '^TestQuotaPolicy|^TestQuotaModeSettings|^TestQuotaPacedMode'` 分组复测管理接口、观察模式、双库栅栏与实例同步。另跑 `-race`。管理端同版本并发提交只有一次成功。3 个 Store 经 SQLite 及 PostgreSQL 三个独立连接池各 100 次真实事件同步。竞态构建 P95 分别为 254.53 ms、256.25 ms，最大 262.63 ms、273.12 ms，丢事件补拉 14.99 s、15.00 s。旧版本预留成功 0 次。实例为同机模拟，未验证跨主机故障。
- `go test -mod=readonly -count=1 -p 1 -run '^TestProvider(Dashboard|Admin)'` 及 `-race -run '^Test(QuotaOwner|ProviderDashboard)'` 在 `./auth ./database ./admin ./proxy` 分包运行。六渠道授权过滤、同快照预览 100 次、模型审批、价卡锁定、版本冲突和日月上限通过。PostgreSQL 覆盖资源和存储专项，后加的近期尝试排序索引与健康断言只在 SQLite 跑过。`database/quota_owner_test.go` 同一所有者两个会话竞争切换 100 轮，每轮一成功一旧版本拒绝，其他所有者列表 0、按 ID 直读拒绝。`cmd/personal_oauth/dashboard_test.go` 的配对、同源、重复步骤、未知字段和投影隔离普通及竞态通过。
- 前端在 `frontend/` 使用锁定依赖。首次安装禁用脚本，按仓库 `pnpm run postinstall` 补上 picomatch 修补。修复新表单的共享选择器使用和 `settingsTabs.test.mjs` 对 Windows 换行的读取。`pnpm run typecheck`、`pnpm test`（589 通过、0 跳过）、`pnpm run build` 均成功。Vite 提示 Accounts 分包约 1,088 kB，gzip 约 241 kB。
- `node --experimental-strip-types --test tests/quotaPacing.browser.test.mjs tests/providerAdmin.browser.test.mjs tests/personalDashboard.browser.test.mjs` 使用本机临时浏览器上下文，23 通过、0 跳过。检查简中、繁中、英、日文，375 与 1440 像素，含时区、未知值、负余额、阈值、168 小时明细、403、409、过期回退、密钥清除、移交与个人窗口不使用持久存储。测试加载真实组件并模拟接口，没有真实登录。
- 方案仓库 `node simulations/affinity.cjs`、`node simulations/dual-window.cjs`、`node simulations/rolling.cjs --verify` 均退出 0。固定主夹具 10,080 次，平滑加权 129 次超时，周优先和滚动均为 0。仅为[离线对照](#stage-3-sim)。

### 第五阶段回归与剩余验证

- Windows、Go 1.26.12、CGO、仓库外工具和测试库。`go vet -mod=readonly -p 1 ./...` 通过。`go test -mod=readonly -count=1 -p 1 -timeout 15m ./auth ./database ./admin ./proxy ./proxy/wsrelay ./cmd/personal_oauth` 首轮 auth、database、wsrelay、个人客户端通过，admin 的旧设置写入保护和 proxy 的 CPU 计时用例失败。
- 修复旧设置入口及数据库写入保护后，`TestQuotaModeSettingsCommitFence` 普通和独立竞态通过。增加真实 Go 规划器与临时 SQLite 联调，初版夹具令授权在 24 小时过期却断言 168 小时后的重置仍展示。改用授权期内 3 小时重置并验证精确时刻。`TestQuotaDashboardPublishedForecast` 连续 3 次和独立 `-race` 均通过，含 168 小时、压力结果、敏感字段检查和撤下回退。最终 `go test -mod=readonly -count=1 -v -p 1 -timeout 12m ./admin` 用时 97.773 秒，顶层 1,214 项通过、0 跳过。
- `TestQuotaDashboardLiveReadOnly` 预热后用 100 个账号、每页 50 行、10 并发、1,000 次查询，逐账号比较前后账本，无变化。普通构建初测 P95 33.67 ms，最终整包 P95 126.37 ms。Windows 组合竞态一度报 `ThreadSanitizer: failed to restore address`。以 `go test -race -mod=readonly -p 1 -c ./admin` 编译后独立进程复测，相同查询数和 500 ms 门槛，`GOMAXPROCS=2` 与其他回归并行时 P95 683.30 ms，超标。`GOMAXPROCS=6` 分进程复跑 P95 216.41 ms，通过。资源竞争时延仍需复核。
- 另有 Windows 组合竞态在 auth、database 和 admin 遇到相同地址恢复错误。按用例拆进程，`TestQuotaPlanWorkerSelectionAndInvalidation`、`TestSchedulerOutboxTriggersExcludeAccountUsageSnapshots`、第五阶段的环形保留、权限、窗口、上游拒绝原因、策略和实例同步专项已复测通过。仅属定向竞态验证。
- 原有 `TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates` 报 `process CPU timer unavailable`，保留原门槛。`go test -mod=readonly -p 1 -count=1 -timeout 15m -skip '^TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates$' ./proxy` 通过，112.736 秒。本阶段未在 Linux 执行该项或全仓普通和竞态回归。`git diff --check` 通过，暂存区为空。

**交接边界。** 实际开关、计量分母及多实例声明见[项目上下文](PROJECT_CONTEXT.md#admin-runtime)。后续审查结果见[独立复核记录](#stage-5-review)。真实价卡、支付、外部授权资格、旧二进制隔离、跨主机网络故障与生产负载未验。未开始 F1–F2。

<a id="stage-5-review"></a>

## 2026-12-27 至 2026-12-28 · 第五阶段独立审查与修复

**工作范围。** 以 `main` 的 `c5f0b27` 和全部未提交工作树为准，复核 5.1–5.6（E1–E5）、所有者窗口、旧设置入口及调度、计费、计划发布的关联调用链。使用本机临时库、离线合成上游与浏览器模拟接口。保留原有默认关闭及观察路由返回 409 的约束。未接入真实账号或付费渠道。

### 发现与修复

| 范围 | 影响及处理 | 主要文件与复核用例 |
|---|---|---|
| 5.1–5.3 权限和配置 | 拒绝同名重复鉴权头，鉴权失败也禁止缓存。阻断大小写重复、歧义确认、旧设置覆盖和不一致的策略载荷。启动先应用策略。未纳管计划 v1 与首个受管策略 v1 分开校验，过期发布者不能续用或撤下新计划。 | `admin/{handler,quota_settings}.go`、`main.go`、`database/{quota_policy,quota_plan}.go`、`auth/{store,quota_policy,scheduler_outbox_consumer,quota_plan_store,quota_planner,quota_simulator}.go`、`database/{postgres,scheduler_outbox}.go`。覆盖 `TestQuotaPolicyAdminCAS`、`TestQuotaModeSettingsCommitFence`、`TestQuotaPolicyFirstPlannerFence` 和三实例收敛。 |
| E1–E2 资源和模型 | 软删除或过期授权不能继续参与管理与路由。别名、能力、实际计费模型和资源版本逐项复核，模型变更不能用资源编辑覆盖。拒绝重复或非 ASCII 字段混淆审批。 | `admin/provider_dashboard.go`、`auth/provider.go`、`database/{provider_dashboard,provider_resources,quota_plan_inputs}.go`。覆盖 `TestProviderDashboardAdmin` 和存储、审批竞争。 |
| E3 价卡和钱包 | 统一价卡精度、阶梯、时间区间和版本核验，价卡变更令旧计划失效。Kilo 预留与结算按可信钱包自己的单位向上取整。价卡精度变化不改变等值消费，拒绝无单位、跨批次和共享单位冲突。旧 JSON 可读，缺少单位时按[运行条件](PROJECT_CONTEXT.md#admin-runtime)处理。 | `database/provider_prices.go`、`quota_budget*.go`、`quota_math.go`、`proxy/quota_ledger.go`。覆盖 `TestQuotaWalletScaleFence`、`TestProviderWalletUnitsAcrossTariffs` 和 `TestProviderDashboardSettlementVersion`。 |
| E4 只读预览 | 模型冷却、出站、凭据有效性、派发上限、跨平台及付费权限、Kilo 权益和预算都影响候选。显式推理档强制核对推理能力。快照或版本变化返回冲突，预算未知不显示零等待。 | `auth/{provider_dashboard,quota_plan_routes}.go`、`admin/provider_dashboard.go`。`TestProviderDashboardSixChannels` 在同一快照重复 100 次并核对业务状态，另测无推理能力模型被排除。 |
| 5.4、5.6 与 E5 | 同一实例仅合并重叠且身份和版本一致的页面读取、指标计算及响应编码，独立响应取消，后台查询最多 2 秒。修复跨代未决混算、陈旧速度、结余分母及版本错标。预测读取不再触发重算，返回前核验计划头，过滤个人专属重置时间。专用渠道账号不进入旧池，决策改为一次批量核验当前可见资源。区分受限维度、集群策略版、主体预算版、路由版和上游冷却。 | `admin/{account_live,quota_live,quota_plan}.go`、`auth/{quota_dashboard,quota_decisions}.go`、`database/quota_dashboard.go`、`proxy/{quota_selection,quota_provider}.go`。覆盖 `TestQuotaDashboardGenerationAndIdentity`、`TestQuotaDashboardAttribution`、`TestQuotaDashboardPublishedForecast` 与实时只读压力测试。 |
| 5.5 及所有者窗口 | 管理请求禁止重定向，按白名单构造载荷。遇权限丢失、样本过期、版本回退或迟到响应时清除或拒绝旧值。所有者窗口拒绝重复安全头，结果未知时服务端阻止重复授权，只有匹配的终态回执可以解除限制。 | `frontend/src/api.ts`、`components/Quota*.tsx`、`provider-admin/`、实时合并、词表与测试，`cmd/personal_oauth/dashboard.{go,html}` 和 `dashboard_test.go`。覆盖 `TestPersonalDashboardUnconfirmedTransfer`、403、409、超时和乱序响应。 |

### 本机验证

- Windows 使用 Go 1.26.12 与 CGO。编辑并行期间的首轮定向编译看到了不同步的依赖和钱包字段，未计入通过。完成实时页优化后再次运行 `go vet -mod=readonly -p 1 ./...` 通过。`go test -mod=readonly -p 1 -run '^Test(QuotaDashboard|PersonalDashboard|AdminAuth|QuotaAdmission|QuotaPlanWorker|ProviderDashboard|QuotaPolicy|QuotaModeSettings|ProviderWallet|QuotaWallet|QuotaLive|ProviderPrice|QuotaPlanRoute)' -v -timeout 15m -count=1 ./admin ./auth ./cmd/personal_oauth ./database ./proxy` 顶层通过 58、跳过 1，含子项共 6 条 PostgreSQL 跳过。SQLite 三实例 100 次 P95 254.01 ms，最大 270.71 ms，丢事件补拉 15.00 秒。实时页普通版 P95 从 43.40 ms 降至 17.94 ms。补入 Claude 传输、用量和 PostgreSQL 空表用例后扩展 `-run` 再测，顶层通过 60、跳过 2，含子项 7 条 PostgreSQL 跳过。最终 `go vet` 也通过。
- `frontend/` 下 `pnpm run typecheck`、`pnpm test`（590 通过、0 跳过）、`pnpm run build` 通过。Accounts 包 1,088.48 kB，gzip 241.16 kB，Vite 仍有体积提示。
- `node --experimental-strip-types --test tests/quotaPacing.browser.test.mjs tests/providerAdmin.browser.test.mjs tests/personalDashboard.browser.test.mjs` 通过 31、跳过 0。简中、繁中、英文、日文，375 与 1440 像素共 48 张模拟界面截图，抽查时区、未知值、长标签、授权动作和移动端布局。
- 方案仓库 `f7d2ec3` 无修改。`node simulations/affinity.cjs`、`node simulations/dual-window.cjs`、`node simulations/rolling.cjs --verify` 均退出 0。14 天共 10,080 次，原配速 129 次超时，周优先和滚动各 0。仅为合成对照，不推断真实负载能力。

### Linux 回归与实时查询专项

- QEMU/WHPX 本地临时机，6 vCPU、8 GiB、无外部网卡，来宾只启用回环，非特权测试用户。Linux amd64 6.1.0-50-cloud-amd64、Go 1.26.12、CGO=1、GCC 12.2、PostgreSQL 15.18、Redis 7.0.15。Go 离线依赖及源码白名单，含个人窗口、词表和协议夹具，主程序嵌入使用占位首页，真实前端另行构建和测试。预热 `-run '^$'` 不计测试。
- 首轮输入 1,910 项，SHA-256 `b422a672faa3d4104f49f6e14f349eb731178241b43709c2752bc9007dc2218d`。`QUOTA_TEST_POSTGRES`、`PERSONAL_TEST_POSTGRES`、`PERSONAL_TEST_REDIS` 指向机内服务。普通轮 `GOMAXPROCS=2 go test -mod=readonly -count=1 -p 3 -timeout 20m -v ./...`，竞态轮 `GOMAXPROCS=4 go test -mod=readonly -count=1 -p 1 -timeout 20m -v -race ./...`。协议模块另用 `go -C tools/protocolcheck test -mod=readonly -count=1 -p 1 -timeout 15m -v ./...` 和对应的 `-race`。
- `TestQuotaDashboardLiveReadOnly` 的门槛保持不变。100 个账号，每页 50 行，预热后 10 并发查询 1,000 次，P95 不超过 500 ms，响应不串页且逐账号核对账本无变化。首轮竞态该项失败。通过 `go test -race -run '^TestQuotaDashboardLiveReadOnly$' -cpuprofile <临时文件> ./admin` 和 `go tool pprof -top -cum` 检查重复读取与序列化。优化只改 `admin/account_live.go`、`admin/quota_live.go` 和 `admin/quota_plan_test.go`。窗口推演使用独立副本，不再重复推进。同页合并覆盖响应编码，键包括无映射和仅状态行。每次返回前复核引用、凭据及策略版本，取消单个请求不影响其他读者。Windows `GOMAXPROCS=4` 定向竞态 P95 从 185.00 ms 降至 51.62 ms，优化后 `-run '^Test(QuotaDashboard|AccountLive|GetAccountLive)'` 10 项全通过。

- 首轮普通根模块 25 包通过、5 包无测试，顶层通过 6,940、跳过 32、失败 0。竞态 23 包通过、2 包失败，顶层通过 6,924、跳过 45、失败 3。未发现 `WARNING: DATA RACE`。实时页 P95 分别为 64.69 和 604.66 ms，失败断言为 `read latency gate`。场景 24 的 CPU 增量分别为 13.02% 和 38.51%，保留上限 20%。独立协议模块两轮各 4 项通过。另跑 47 项隔离服务专项，普通 46 通过、1 跳过，竞态 45 通过、1 跳过、1 失败。
- `TestClaudeAPIKeyMessagesHandlerAndUsage/stream=true` 返回 503，模拟传输 0 次，日志显示临时机对示例域名的解析被拒，未对外发出请求。`proxy/claude_identity_boundary_test.go` 的模拟传输安装时缺少初始使用时刻，首次取用前可能被清理。新增 `TestClaudeBoundaryTransportSurvivesFirstSweep` 强制清理，修复前稳定复现，补上 `touch()` 后和原用例一起在 Windows 各通过 10 次。无法仅凭首次日志证明清理发生的确切时点。
- `TestSalvageDropsPoisonRowAgainstPostgres` 失败在添加测试约束，SQLSTATE 40P01。临时 PostgreSQL 首轮服务日志共 21 次死锁，其中 20 次涉及另一实例迁移。`database/postgres.go` 在已持有迁移表锁时，只对尚无数据页的普通表建好三项日志索引。已有数据的表继续由原后台 `CREATE INDEX CONCURRENTLY` 处理。`database/quota_dashboard_test.go` 新增 `TestQuotaDashboardPostgresEmptyHeapIndexes` 逐次核验空表、非空表和幂等性，Linux 单测先行通过。临时验证脚本有一次引号拼接错误，来宾未执行测试，修正后重新启动。
- 第二轮重新打包 1,910 项，SHA-256 `f2399459158e6725869d688984abc49cc3ba92706361889b57181056fe1a8edb`。沿用相同整仓、协议及独立服务命令，无 `-skip`，无 `-short`。每个独立服务用例使用单独的临时 PostgreSQL 库并重置机内 Redis。两组各 47 项与主回归有重合，不累加计数。
- 第二轮根模块普通 6,941 通过、32 跳过、1 失败，竞态 6,928 通过、45 跳过、1 失败。实时页普通和竞态 P95 分别 8.99 ms、275.15 ms。第二轮协议模块仍各 4 项通过。三实例 100 次配置同步，竞态下 SQLite、PostgreSQL 的 P95 为 252.65、254.47 ms，最大 254.78、256.26 ms，漏事件恢复 15.00、15.00 秒。各 47 项隔离专项均有 46 个顶层通过、1 个顶层跳过、0 失败，含子项各 3 条跳过记录。PostgreSQL 日志检出死锁 0 次。`TestProviderResourceMigrations/postgres` 隔离执行通过。`TestIntelligenceCheckNewAccountConcurrentSettings` 独立运行固定走 SQLite 因此跳过，`TestIntelligenceCheckPostgres/concurrent_defaults` 覆盖了其 PostgreSQL 路径。周额度重置的两项 SQLite 子例仍按自身条件跳过。此后只调整输出重复扫描及其测试。
- 第二轮普通版场景 24 的 CPU 增量 20.66%，竞态版为 6.17%。竞态另有 `TestMainFirstStartPersistsWebSocketRetentionDefaults` 健康检查成功后 5 秒内未退出，未出现默认值断言失败。用同一输入 `go test -mod=readonly -count=3 -p 1 -race -run '^TestMainFirstStartPersistsWebSocketRetentionDefaults$' .` 独立重测 3 次通过，未发现子进程竞态报告，首次关闭慢的原因未确定。Claude 两用例在 Linux `-race -count=10` 共 20 次通过。
- 场景 24 用 `go test -mod=readonly -p 1 -count=3 -timeout 8m -v -run '^TestAcceptanceScenario24_RealPipelineTTFTAndCPUGates$' ./proxy` 和对应的 `-race` 隔离复测。优化前普通 3 次通过，竞态 2 次通过、1 次 CPU 增量 22.12%。保留 20% 和 10 ms 两项门槛、负载及计时方法。`security/outputguard/repetition.go` 在复制 8 KiB 窗口前先排除不可能重复的情况。若周期 p 不超过 256，任一连续 260 字节的开头四字节必在偏移 p 处重复。可能命中时仍用原 KMP 全窗验证。`repetition_test.go` 以直接逐周期比对为基准，覆盖 1–257 字节、7 个环形位置、尾字节变化和仅前缀碰巧相同。Windows 输出保护 `-race` 43 项通过。优化后 Linux 同样两组各 3 次全通过，CPU 增量最高 4.47%，首字延迟 P95 增量最高 1.76 ms。虚拟机测量存在波动，这些值仅代表本轮。
- 最终整仓输入 1,910 项，清单 SHA-256 `2a9917c10297d6a59df60d1319fe8b42cf5039b0896a7a5d8afe1448df8c1375`，与工作树逐文件核对。普通和竞态分别使用 `GOMAXPROCS=2` 和 `4`，其余沿用上述命令，普通也改为 `-p 1` 降低同机计时干扰。

### 最终结果与边界

| Linux 根模块 | 通过包 / 无测试包 | 顶层通过 / 跳过 / 失败 | 含子项跳过记录 | 实时页 P95 | SQLite / PostgreSQL 三实例同步 P95 |
|---|---|---|---|---|---|
| 普通 | 25 / 5 | 6,943 / 32 / 0 | 55 | 47.27 ms | 252.03 / 253.63 ms |
| 竞态 | 25 / 5 | 6,930 / 45 / 0 | 68 | 118.67 ms | 252.70 / 254.29 ms |

- 两轮分别有 222 个 `TestQuota` 和 59 个 `TestProvider` 前缀的顶层通过。两种数据库各模拟 3 个 Store、100 次更新，漏事件补拉均约 15 秒。实时查询逐账号核对预算，变化 0 次。场景 24 首字延迟 P95 增量均为 0 ms，CPU 增量分别为 −7.51% 和 0.22%，负值受测量波动影响。首次启动、Claude、隔离账号、价卡、只读预览与预测测试通过。最终竞态日志数据竞争报告 0，PostgreSQL 死锁 0，两个独立协议模块测试轮次各通过 4 项。
- 根模块仍按测试条件跳过独立服务、真实上游、联网价格、外部语料以及仅在竞态下受限的扫描测试。隔离服务补测时为 `database`、`cache`、`proxy` 分别运行 `go test -mod=readonly -p 1 -c` 及 `-race` 构建，用机内 `CODEX2API_TEST_POSTGRES_DSN` 与 `CODEX2API_TEST_REDIS_ADDR` 逐项执行 `-test.run`、`-test.count=1`。没有把跳过或重复执行计入通过。未启用可选的 10 分钟长稳开关。
- 检查 `git status --short --branch`、`git diff --stat`、`git diff --cached --stat`、`git diff --check` 及全部未跟踪文件。复核涉及的 52 个 Go 文件均满足 `gofmt`。工作树保留前期改动，暂存区为空。本轮只在本机进行。未修改本机 Codex 配置，未改变生产开关，未部署、提交或推送。

**仍需注意。** 同机测试不覆盖混合旧二进制、真实跨主机网络分区、生产大表升级时的锁等待及真实负载。首次关闭慢未稳定复现，后续可在受控环境采集各关闭步骤耗时。订阅资格、真实价卡、外部登录和扣费对账均未验证。此处为第五阶段复核时的历史结果，用户已确认，后续见[第六阶段](#stage-6)。

<a id="stage-6"></a>
## 第六阶段 6.1–6.6 · F1–F2 本地实施

**2026-12-28。** 用户已确认 E1–E5 的审查结果并授权第六阶段。业务基线 `c5f0b276429130f336ab5c5765594893a8ef94ba` 加完整前五阶段工作树，方案仓库 `f7d2ec3811ac9695d7662e9361d7f8c9f65bf53c`。本阶段无新增业务表，无真实账号、推理、账单或外部发布。[执行步骤与回滚检查](QUOTA_ROLLOUT.md) · [六渠道验收范围](PROVIDER_ACCEPTANCE.md)

### 交付与缺陷复现

| 任务 | 文件、行为与检查 |
|---|---|
| 6.1 隔离 CI | `.github/workflows/pr-check.yml` 增加 Node 24、浏览器测试与隔离双服务任务。`.github/scripts/quota-acceptance.sh` 串行执行专项，`check-quota-tests.mjs` 及其单测按包、路径与次数核对结构化结果，跳过、漏跑、异常事件和截断均阻断 |
| 6.2 F1 | `proxy/provider_acceptance*_test.go`、`proxy/testdata/provider_acceptance/v1.json` 与六行矩阵。Windows `go test -mod=readonly -p 1 -count=1 -timeout 12m -run '^TestProviderAcceptance' -v ./proxy` 顶层 4 项，含子项 79 通过，0 跳过。六手动别名各 3 次命中、42 次拒绝、12 个无模拟传输的预览拒绝。自动测试覆盖余额未知、无价格、禁付费、授权撤销、原币预留及切回。五轮工具交替，已输出断流不重放 |
| 6.2–6.3 F2 | `proxy/quota_integration_test.go`、`proxy/wsrelay/quota_integration_test.go`。核对 HTTP、compact、池化与 steer、独立中继、渠道及个人请求。D04–D08 的模拟链路验证了首字前取消、接收后断开、固定号 429、完整历史换 B、缺上下文 409/503、工作区不符、5×3 独立任务与 5 旧/1 换发/4 新。显式 0 重试与重启默认 2 分开断言 |
| 6.2–6.4 账本 | `database/quota_recovery_test.go`、`quota_recovery_cluster_test.go`、`quota_rollout_test.go`。按 SQL 提交边界丢弃调用方状态，reserved、sending、已写和已结算丢回执，跨代乱序核销，双连接争抢。配置走真实版本事务。三组连接与三个 Store 的测试均为同进程，不覆盖跨主机断电 |
| 6.4 新旧版互读 | `tools/quota-migration/drill.sh` 与 `testdata/{probe,current}.go`。从固定旧源码编译数据库探针，读写合成旧账号和原配置，重复迁移，在独立恢复副本核对新旧版互读。旧服务不参与流量 |
| 6.5–6.6 | `auth/quota_benchmark_test.go`、`proxy/quota_performance_test.go`、`cmd/quota_rollout` 与[手册](QUOTA_ROLLOUT.md)。包含 15 组调度组合、过载、微基准、三模式性能工具、完整写者清单、主体分批、长短窗、退化暂停和 D01–D11 证据检查。命令离线只读，模板原样不能通过，不自动改配置或执行回滚 |

**实际修复。** D08 初次重复时 20 轮中 17 轮出现重放受限。除夹具明确等待足够突发信用外，发现预览取时早于并发账本更新。用临时 Go overlay 恢复旧取时可确定复现 `observation_stale`。`proxy/quota_ledger.go` 仅在调用 `PreviewBudget` 前重新读取本机时间，不使用未来观测替代时钟，不改变数据库的原子复核。修复后快照和 D08 连续 20 轮通过。另将主动中断后的池释放改为有界等待。Windows `go test -mod=readonly -p 1 -vet=off -ldflags="-s -w" -count=20 -v -timeout 12m -run '^TestQuotaEndToEnd' ./proxy ./proxy/wsrelay` 分别 45.112 s 和 7.312 s。之后补入切换 sending 时数据库触发器报错，单独和错误工作区各注入 20 次，实际写与未释放占用均为 0。

### 已执行的验证

- Windows Go 1.26.12。SQLite 与 PostgreSQL 19 各 20 轮重启通过。隔离 Redis 8.12.2 的 `TestQuotaRecoveryCluster` 用时 212.32 s。Windows 定向竞态首轮遇到 TSan 地址恢复失败，另一轮 SQLite 迁移截止，后续 `GORACE=history_size=2` 的 SQLite 恢复与集群烟测竞态通过，132.017 s。以 Linux 竞态结果单独判定。
- Windows Node 24.22.3，当前环境无 npm，使用现有锁定依赖和 pnpm 11.25.0。`pnpm run typecheck`、`pnpm test`（590 通过，0 跳过）、`pnpm run build` 通过。Accounts 1,088.48 kB 大块警告仍在。按手册执行三个浏览器套件，首轮 en/1440、ja/375 超时，停下并行虚拟机后同一命令重跑 31/31 通过，未放宽断言。
- 三条方案脚本全部退出 0，见[原参数对照](#stage-3-sim)。固定样本首次分配 5001/2499/2500 与 3387/3317/3296。14 天 10,080 个请求的超时 129/0/0。与真实可用性及计费无直接换算关系。
- 本机临时 Linux amd64，QEMU/WHPX，禁外网，6 vCPU、8 GiB，UTC，Go 1.26.12、GCC 12.2.0、PostgreSQL 15.18（连接上限 180）、Redis 7.0.15、临时 SQLite、Node 24.14.0。`QUOTA_TEST_POSTGRES`、`PERSONAL_TEST_POSTGRES`、`PERSONAL_TEST_REDIS` 指向机内隔离服务。`CODEX2API_TEST_POSTGRES_DSN` 和 `CODEX2API_TEST_REDIS_ADDR` 分专项注入。测试使用模拟传输，前端嵌入目录为占位文件。
- Linux `TestQuotaRecoveryCluster` 普通专项 60.73 s。3 组实例对象、100 并发、25 主体、逻辑 10,000、重试 1,000、模拟写及结算各 11,000、逐窗覆盖 22,000。模拟逻辑完成率 100%，尝试倍率 1.10，周计次、活动槽与余额一致。独立 Redis 见证仅记录模拟接收。`TestQuotaRolloutRollback` 事务和心跳检查在 SQLite、PostgreSQL 分别用时 2.76、23.59 ms，不能据此认定完成五分钟生产隔离。
- 双库 `bash tools/quota-migration/drill.sh --isolated` 验证旧账号、原配置、升级、重复打开、状态关闭及备份恢复。保留 sending 和 unknown 各 1，活动 1，两窗 P 分别为 10、16，策略版本 3。旧版只在副本读取，当前探针复查债务仍在。
- `go test -run '^TestQuotaRollout' -bench '^BenchmarkQuotaPreview$' -benchmem ./auth` 通过。单主体 12,020 ns/op，100 主体 1,198,071 ns/op。各引擎 × 模式通过。30 分钟虚拟 FIFO 按 0.5、1、1.5 倍到达分别为 9,000、18,000、27,000，发送 9,000、18,000、18,300。只有 1.5 倍出现超时 1,160 与拒绝 7,540，峰值 320，最长等待 30 秒。此处是双窗预览和测试队列，生产排队需另测。
- Windows `QUOTA_TEST_PERFORMANCE=smoke` 快速检查共 3,485 个请求，三模式每秒成功约 993.66、992.38、200.44。强制准入 P95 266.81 ms，前两组低于计时粒度。短测不能据此放行。
- Linux 本地执行 `node --test .github/scripts/check-quota-tests.test.mjs` 和 `bash .github/scripts/quota-acceptance.sh` 退出 0。普通、竞态分别通过主专项 19 个顶层/162 个子项，个人授权三轮 144/258，独立协议模块 4/10，双服务 2/600，集群一致性 1/0。故障组 20 轮共 140/360。新增 sending 触发器在该快照之后单独验证。短测三模式每秒约 990.77、988.83、209.77，强制吞吐下降约 78.83%。模拟乱序种子 621，数据库 PCG 种子为 61 加轮次参数。CI 为本机离线重放，未触发远端工作流。

### 完整回归与放行结论

**本轮结论为暂停灰度。** 账本一致性专项通过。SQLite 长测中两个启用模式均出现观测丢数，强制模式的准入开销还明显超过目标。不得设置 `PerformanceVerified=true`。本轮没有放宽原门槛、扩大队列或关闭计量。

**Linux 回归。** `go test -mod=readonly -count=1 -p 1 -timeout 20m -v ./...` 与同参数 `-race` 分别使用 `GOMAXPROCS=2/4`。普通顶层 6,957 通过、34 跳过。竞态首轮 6,943 通过、47 跳过、1 失败，无 Go 数据竞争报告。`tools/protocolcheck` 两轮各 4 通过。按手册重新隔离 `database`、`cache`、`proxy` 的双服务测试，普通与竞态各 47 项，46 通过、1 条独立入口跳过，已由 `TestIntelligenceCheckPostgres/concurrent_defaults` 覆盖。额外暂停本机临时 Redis 两秒的超时回退连续 20 次通过。`TestQuotaRecoveryCluster` 和性能工具另有显式开关并分别执行。其余条件跳过含外部调用、真实价格、外部语料和 race 下受限的大型扫描，不记通过。

**唯一常规回归失败的处理。** 首次竞态运行 `TestUsageHourlyRollupRebuildsAfterDeletedRows` 报 `hourly totals: mismatch`。可读性检查已通知后台重建，测试又主动修复，可能在后台重置后、回填前读到 `ready=0` 并提前返回。在 `database/usage_hourly_rollup_test.go` 改为等待原任务恢复 ready 且游标追上明细，再比较完整结果和可读状态。保留原断言，未修改汇总业务逻辑。Linux 定向普通 100/100、竞态 30/30。`go test -mod=readonly -p 1 -count=1 -timeout 25m -v ./database` 和同参数 `-race` 整包各 584 通过、19 条件跳过，数据竞争报告 0。其余包沿用首轮结果，没有把复跑次数叠加到总数。

**最终复验。** 性能测试改为保留失效模式的失败结果并继续独立试验，最后一版 Linux 短测通过。灰度工具补充丢弃与处理失败独立检查。对最终 Go 快照 `5a066f5111321ad37ed8fa9357945619bcf61a6346f9973a75655fb7b5729e47`（测试输入摘要，不是提交号）执行 `go vet -mod=readonly -p 1 ./auth ./database ./proxy ./proxy/wsrelay ./cmd/quota_rollout` 及 `go test -mod=readonly -count=1 -p 1 -timeout 15m -v -run '^Test(Rollout|QuotaEndToEnd|UsageHourlyRollupRebuildsAfterDeletedRows)' ./cmd/quota_rollout ./proxy ./proxy/wsrelay ./database` 与同参数 `-race`。两轮各 6 项顶层通过，0 跳过、0 竞态报告。保留仓库外脱敏摘要，临时虚拟机已关机清理。复核 Git 未暂存、暂存和未跟踪文件，`git diff --check`、本轮 18 个 Go 文件的 `gofmt -l` 均无异常。

<a id="stage-6-load"></a>
### 6.5 正式性能验收未通过

命令 `QUOTA_TEST_PERFORMANCE=full go test -mod=readonly -p 1 -count=1 -v -timeout 3h -run '^TestQuotaPerformance$' ./proxy`。首次执行在第二组发现影子观测缺失后中止。保留失败，修改测试让独立组继续，同时拒绝缺数模式的正式中位数。以下只统计随后完整的 9 组。Linux 单机、`GOMAXPROCS=2`、临时 SQLite、100 个独立主体、100 条固定账号闭环任务、100 ms 模拟 HTTP。按 off/observe/enforce、observe/enforce/off、enforce/off/observe 轮换，每组独立建库、预热 120 秒、稳定 900 秒。总耗时 9,224.38 秒。关闭 3/3 通过，观察 0/3，强制 0/3，程序按设计返回非零。

| 模式 | 三次稳定期每秒成功 | 三次准入 P95，毫秒 | 影子队列丢弃 / 执行失败 | 需求行 / 已完成尝试行 / 预期各自行数 |
|---|---|---|---:|---:|
| 关闭 | 992.46 / 992.67 / 992.78 | 0.0299 / 0.0289 / 0.0272 | 0 / 0 | 0 / 0 / 0 |
| 观察 | 993.52 / 994.54 / 993.52 | 0.1064 / 0.0711 / 0.0827 | 5,536,912 / 412,043 | 1,185,869 / 826,140 / 3,041,252 |
| 强制 | 151.83 / 154.93 / 154.89 | 421.9154 / 400.6556 / 403.7407 | 1,381,679 / 7,094 | 6,022 / 4,533 / 472,750 |

事件与行数包含预热和稳定期，队列单位为工作项，每请求可产生多项。模拟请求完成率 100%，物理尝试倍率 1.00，无信用等待。观察和强制的观测行数有严重缺口。单看原始时序，强制吞吐中位值约下降 84.40%，P95 增量约 403.71 ms，对应门槛为 15% 和 20 ms。该比较仅作诊断，两个启用模式均无有效放行样本。正式账本另验 472,750 笔预留及等量 unknown 结算、两窗各 472,750 未覆盖单位和活动归零，未报差异。模拟传输没有真实账单，不代表供应商权益或生产吞吐。

**下一步。** 保留强制和自动付费关闭。先定位 `auth/quota_observer.go` 的有界队列和单消费者写入开销、失败明细及 SQLite 事务等待，区分丢弃、被动超时和前序记录缺失。再分段测量 `quotaLedger.quote`、预留、写前复核、结算和后台观测的耗时。优化不得牺牲身份与逐窗原子性。用相同 9 组重新验收，另为 PostgreSQL 独立测量，不能把 SQLite 结果外推至 PostgreSQL。

**放行边界。** D01–D11 目前只有离线门槛、部分网关模拟和证据模板。未使用隔离 Windows 用户操作官方客户端，未实测工具和长任务压缩、真正多 Agent、桌面端恢复。O01–O05 为模拟回调与 SSH 夹具。真实授权、外部出站、收费对账、全长窗、跨主机故障及五分钟生产隔离均未验。未修改本机 Codex 配置，不部署、不推送，未提交且暂存区为空。

<a id="stage-3-sim"></a>

## 已执行的离线验证

以下命令已在前期文档整理期间于固定版本的独立方案仓库根目录运行，退出码均为 0。未使用任何真实订阅或网关密钥。

| 命令 | 实际结果 |
|---|---|
| `node simulations/affinity.cjs` | 输出 6 组。ID 1/2/3、10,000 个独立新键下，legacy 首选 5001/2499/2500，indexed 为 3387/3317/3296。仅统计首次选择 |
| `node simulations/dual-window.cjs` | 120 组短测、4 组 14 天场景通过。30/h 配速组发送 9,951，超时 129 |
| `node simulations/rolling.cjs --verify` | 与逐秒模拟器的 2,016 个基线观测点一致。主对照每组 201 次短窗、6 次周窗独立重置，请求守恒与逐次信用检查通过 |

### 14 天固定成本回放

三个账号合计每小时 30 次，共 10,080 次。单次执行 20 秒，最大等待 30 秒。每次短窗、周窗分别消耗 0.5、0.05 个百分点，目标已用 90%、85%。以下“超时”指本地排队超过时限，“发送”仅表示发出尝试。

| 策略 | 前 48 小时 A/B/C | 发出 | 超时 | 短窗最高已用 | 各自首个完整周末 A/B/C 已用 |
|---|---|---:|---:|---:|---|
| 双窗平滑加权 | 136/718/586 | 9,951 | 129 | 89% | 84.90% / 84.85% / 84.85% |
| 双窗周重置优先 | 1/720/719 | 10,080 | 0 | 89.5% | 84.95% / 84.95% / 84.95% |
| 双窗滚动预测 | 16/703/721 | 10,080 | 0 | 88.5% | 84.80% / 84.75% / 84.75% |

滚动策略在主夹具中三号均未提前触线。对照场景显示，持续低估为 28/h 时滚动超时 104 次，增加 2/h 压力预测后为 0 次。第 48–100 小时实际升至 31/h 时分别为 51 和 35 次。每日 24/36 峰谷交替时滚动超时 266 次，周重置优先为 247 次。固定夹具的零超时不能作为真实订阅性能保证。

## 尚未验证与记录规则

- 1.8 的官方注册资格、当前预览能力、真实账号和工作区权限、移交后撤销范围及云端独占换发尚未实测。实施时已重新核对官方规范，真实账号实测须单独授权。
- 第五阶段前端构建已通过。未运行真实网关压测、生产多实例故障演练。未验证真实用量延迟、外部占用、跨窗断流和费用对账。
- 官方桌面端已提供接入说明和 D01–D11 离线证据检查。网关模拟独立留证。尚无官方客户端实测结果，未更改用户登录或客户端设置。
- 后续每轮在本页更新当前任务、授权范围及阶段表，并保留历史证据。记录格式为“日期或提交号 · 任务号 · 修改文件 · 实际命令与结果 · 跳过或失败原因 · 剩余风险 · 下一步”。模拟、代码测试与真实验收分别记录，禁止用其中一项替代其余项。
