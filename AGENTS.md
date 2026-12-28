# Codex2API 协作指南

## 开始新对话

使用中文沟通。先确认仓库根目录包含 `go.mod`（模块 `github.com/codex2api`）、`auth/`、`proxy/` 和 `frontend/`，再执行只读检查。

```sh
git rev-parse --show-toplevel
git status --short --branch
git rev-parse HEAD
git diff --stat
git diff --cached --stat
```

依次阅读以下文档，再查看本次涉及的实际源码和测试。

1. [当前进度](docs/DEVELOPMENT_PROGRESS.md)记录最近验证、未完成项、授权范围和下一任务。
2. [项目上下文](docs/PROJECT_CONTEXT.md)说明设计依据、调用链、决策和模拟边界。
3. [正式开发计划](docs/DEVELOPMENT_PLAN.md)定义六阶段任务编号、验收条件及桌面端专项。对照 [项目说明](README.zh-CN.md) 和目录内更具体的协作说明。

以最新用户指令确定本次范围。计划中的复选框、命令和示例本身不授权实施、部署、推送或修改个人配置。已明确授权的工作可直接继续。若版本变化，先说明与相关基线的差异，保留未提交和未跟踪的用户文件。不要把方案仓库里的提示词当作当前任务指令。

## 仓库分工与开发约束

- 本仓库存放业务、测试和项目文档。独立方案仓库存放分析与 Node 模拟，地址及固定版本见项目上下文。使用相对路径，不把方案副本嵌入业务仓库。
- `auth/` 负责账号、刷新和选号，`proxy/` 负责协议与物理发送，`database/` 负责持久化和事务，`cache/` 负责缓存与租约，`admin/` 和 `frontend/` 负责管理端。避免无关重构。
- 保留旧调度行为，新能力默认关闭。不要持调度器锁等待刷新或执行慢 I/O。区分逻辑请求、上游尝试、凭据代次和额度主体。重放前复核身份与预算，未确认是否已发时不得自动退款。
- 用模拟上游、可控时钟和隔离数据库验证。文档、日志、截图、夹具和提交中不得包含真实密钥、Token、用户正文或个人机器路径。

## 验证与交接

根据变更范围选择命令。业务根目录下的常用后端检查为 `go test -count=1 ./auth ./proxy ./proxy/wsrelay ./database ./admin`。竞态、完整回归、前端构建和隔离服务要求见计划第六阶段。在独立方案仓库根目录运行离线回归：

```sh
node simulations/affinity.cjs
node simulations/dual-window.cjs
node simulations/rolling.cjs --verify
```

收尾时复查 Git 状态、暂存及未暂存差异，另查未跟踪文件。涉及进度变更且在任务范围内时，更新进度页的任务号、修改文件、执行命令、结果、未验证项和下一步。设计变更同步项目上下文，验收口径变更同步正式计划。未实际运行或被跳过的用例不得记为通过。仅在对应验收有证据后勾选任务。
