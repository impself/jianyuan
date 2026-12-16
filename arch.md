# Yuanjian 架构设计

## 运行边界

桌面系统只有一套运行路径。MyGo 管理窗口和本机后端；React 展示项目、会话、任务、审计与审批。Go 持有业务状态和授权决定。Pi SDK 是唯一在线 Agent 内核。ScanFlow 负责管理后台工作。SQLite 是唯一业务数据库。

```mermaid
flowchart TD
    Desktop["MyGo · React · WebView2"] -->|本机 HTTP / SSE| Go["Go 应用层"]
    Go --> Main["项目入口"]
    Main --> Coding["编码 Pi Session"]
    Main --> Audit["审计 Pi Session"]
    Go --> Flow["ScanFlow 本机调度"]
    Coding -->|任务申请| Flow
    Audit -->|任务申请| Flow
    Flow --> Worker["每项后台任务独立 Pi Session"]
    Worker -->|获准的子任务申请| Flow
    Main --> Gate["Go 权限与执行入口"]
    Worker --> Gate
    Gate --> Model["模型代理和调用账本"]
    Gate --> Files["固定版本的只读副本"]
    Gate --> Draft["独立 Git Worktree"]
    Gate --> Runtime["获准的本机容器"]
    Go --> DB[("SQLite")]
    Flow --> DB
    Gate --> DB
    DB --> Artifacts["证据与输出原件索引"]
```

## 程序分工

下列目录为 Yuanjian 的目标职责建议。费用账本、复核材料、状态恢复和报告发布的设计依据见[开源项目源码参考](docs/源码参考.md)。[openCode](openCode/README.md) 仅保存阅读资料，产品运行和构建不依赖该目录。

| 位置 | 职责 | 责任边界 |
| --- | --- | --- |
| `cmd/`、`web/` | MyGo、Go 后端入口；React、TypeScript、Vite、Ant Design 与 Ant Design X 组成界面 | 窗口管理后端生命周期。界面发出请求并呈现实际结果，不替任务判定完成 |
| `desktop/pi-runner/` | 固定版本的官方 Pi SDK，由随附 Node.js 运行 TypeScript 构建产物 | 复用对话循环、工具接口、流式事件、上下文压缩、会话分支与继续；不另写通用 Agent 内核 |
| `internal/piworker/` | 启动受控 Pi 进程、收发消息、管理超时与退出 | 进程只获得必要环境和本次会话身份；禁止从项目自动加载可执行扩展 |
| `internal/app/`、`internal/httpapi/` | 管理用例和回环接口 | 校验应用身份与外部输入一次；内部传递已确认类型。工具执行与模型发送时核对当前运行资格 |
| `internal/scanflow/` | 本机任务池、依赖、调度、暂停、恢复、取消 | 只有平台能创建和启动后台任务；模型可申请工作，平台决定是否接受 |
| `internal/store/sqlite/` | 项目、运行、证据、权限、审批、事件、用量与全文索引 | 模型和工具不直接写入业务数据库 |
| `internal/workspace/`、`internal/gitws/`、`internal/coding/` | 快照、Git、工作副本、差异及应用 | 只应用批准过的版本和选区；项目写入资格覆盖整个修改任务 |
| `internal/tools/`、`internal/hub/`、`internal/devtools/` | 文件阅读、MCP、终端、项目动作、执行记录 | 共享 Go 授权与隔离入口；工具名称、脚本来源和用户点击方式均不能绕过权限 |
| `internal/modelgate/`、`internal/modelproxy/`、`internal/secrets/` | 准入、模型转发、凭据和费用归属 | Go 保管供应商密钥；Pi 只访问获准模型。密钥不进入会话、诊断和日志 |
| `internal/knowledge/` | [四层知识与双会话](docs/specs/双模式架构与四层知识管理.md) | 临时说明、项目与全局知识分别管理；只传获准引用 |
| `internal/audit/`、`internal/coverage/` | [任务范围和覆盖记录](docs/specs/专业审计内核与多维覆盖.md) | 依据结构化检查记录计算覆盖，ScanFlow 持有调度权 |
| `internal/review/`、`internal/findings/`、`internal/reports/` | [独立意见、问题实例和报告版本](docs/specs/复核证据与隔离回归验收.md) | 业务事实与人工决定分开，历史事件只追加 |
| `internal/repair/`、`internal/verification/`、`internal/delivery/` | 结构化修复单、统一复验与[交付门禁](docs/specs/预算门禁与并发可靠性.md) | 候选版本验收在前；审批与门禁分别检查 |
| `eval/` | 通过产品入口独立评测 | Python 仅承担独立评测及必要专业程序；不负责在线会话、排队和调度 |

## Pi SDK 接入

产品直接使用官方 npm 包 `@earendil-works/pi-coding-agent`。Go 启动随应用分发的 Node.js 进程，执行 Yuanjian 自己的 `desktop/pi-runner/` TypeScript 构建产物。该入口通过 SDK 创建会话、订阅事件和转交工具请求。桌面用户无需全局安装 Pi CLI。

- **阅读与运行**：[本地 SDK 源码](openCode/pi/packages/coding-agent/src/core/sdk.ts)用于核对接口和排查行为，不作为产品的导入路径。当前阅读基准为 `1.10.0`，该版本的[包声明](openCode/pi/packages/coding-agent/package.json)要求 Node.js `>=22.19.0`。D01 通过精确依赖版本、锁文件和分发清单固定实际版本。升级时同步核对阅读副本、Node.js 要求及会话恢复行为。
- **会话**：通过 `createAgentSession` 创建主会话和后台独立会话，使用 `session.subscribe` 接收事件、`session.prompt` 提交输入。每个会话绑定相应的项目、版本和任务。Pi 会话历史与 SQLite 业务记录各自保存。
- **资源和工具**：显式提供 `resourceLoader`、工具选择及 `customTools`。仅加载平台批准的资源。涉及外部执行、读取受限文件或修改项目的操作必须转交 Go 核对。禁用未经管理的内置命令、写入和 MCP 入口；仅配置工具名称不足以证明隔离生效。
- **模型和结果**：模型请求经本机 Go 代理发送。Pi 返回的事件用于展示和记录，完成条件、实际执行结果与费用由 Go 核对。桌面集成验收要检查真实运行进程、加载的 SDK 版本、权限拒绝和账本。

## 主会话与后台任务

1. 用户选中的本地文件夹是工作区根目录。最近项目记录原路径。打开时识别 Git 状态，保留用户设定的读取范围和禁止目录。创建任务时固定所选版本，按实际内容保存文件清单与摘要。普通文件夹无需 Git；需要创建修改草案时，应用仅在自己的数据目录中建立 Git 基线和独立 Worktree，原文件夹不新增 `.git`。
2. 编码和审计的主 Pi Session 分别继续各自上下文。对话和表单调用同一任务入口。申请说明目标、输入版本、所需能力、依赖、预期结果与完成条件。跨模式只传显式引用与结构化修复单；独立复核使用专属材料包。
3. ScanFlow 核对父任务权限、依赖、预算及并行条件。获准的后台 Agent 可提交子任务申请。子任务不得超过父任务范围，拒绝时返回原因；依赖失败时标明受影响的工作。
4. 每项后台 Agent 任务建立独立 Pi Session，只有只读审计允许多 Agent 并行。主会话仍可接收消息。一个项目从准备 Worktree 到应用或关闭只能有一项修改，等待审批期间仍保留写入资格。
5. 暂停时停止授予新操作，记录已启动操作的真实结果；取消时处理依赖任务并回收所属进程。恢复时从已提交的工作项继续，结果未知的请求等待人工处理。
6. 完成时由 Go 核对交付材料，结果、终态和唯一的结束事件在一次 SQLite 事务内保存。未满足条件时明确标记部分完成、失败或等待处理。

## 通信与持久化

- **窗口与 Go**：后端使用随机回环端口，校验应用会话。HTTP 提交操作，SSE 按已保存的事件序号推送进度。刷新、重连、重复提交、读取历史及导出不得新增工作或费用。
- **Go 与 Pi**：双向 JSONL，每行一个 JSON 消息，上限 4 MiB。记录协议版本、请求编号、会话、任务与运行身份。标准输出只传协议，诊断使用标准错误。设置启动和请求时限，关闭时回收所属进程。长输出保存为原件并返回摘要和引用。
- **调用账本**：SQLite WAL，本机唯一写入口串行处理预占、发送标记、结算与事件。每次模型调用使用唯一 `call_id`。未知保留预占，外部调用在事务外进行。详见[预算与可靠性](docs/specs/预算门禁与并发可靠性.md)。
- **自动暂停**：达到项目或任务设置的费用、运行时长，或连续指定轮数没有新的有效工具结果、证据或副本变化时暂停。保留检查点、触发原因、已用额度及未知调用。
- **数据恢复**：SQLite 按 schema 版本升级，保留用户数据。Pi 会话历史负责继续交流，业务记录独立保存。备份包含数据库、相关会话和证据原件的对应版本。恢复时核对摘要和引用，缺失原件标明无法核对。

## 关键数据关系

| 记录 | 归属和用途 |
| --- | --- |
| Project、ProjectRevision | 项目及确定的文件版本。比较时同时保留基线和目标 |
| Session、Task、Run | 会话与任务关联；任务每次运行有独立编号。任务依赖与父子关系分别记录 |
| Evidence、Artifact | 证据定位到版本、路径、行范围、可用的 AST 符号路径和原件摘要；大文件另存 |
| Audit、ScopeItem、Requirement、CheckRecord、AuditSnapshot | 固定授权范围与检查要求，按原件核对覆盖，结束时保存执行事实 |
| Finding、FindingOccurrence、FindingEvent | 长期身份、版本实例及不可变历史，处置、版本变化和依据有效性分别保存 |
| RepairTicket、VerificationRecord | 编码模式处理结构化修复单；历史复查与修复回归共用验收入口 |
| Approval、ExecutionRecord | 授权绑定动作、目标和版本，实际执行记录身份、环境、退出状态与产物 |
| Report | 发布时固定条目、版本、范围、证据及当时的决定；旧报告不随问题状态变化 |

## 权限与外部执行

纯只读工作使用受控副本。文件编辑位于任务 Worktree。终端、构建、安装、测试、命令型 MCP 的连接检查及调用、Skill 脚本和自动化中的外部执行，都必须经过同一 Go 入口。Windows 11 使用本机可用的 Docker Desktop 或 Podman；缺少授权或容器能力时拒绝执行，说明原因。

授权记录与真实进程分开保存。容器须验证可访问目录、禁止目录、网络范围、子进程、CPU 与内存限制。工作目录、独立进程和 Worktree 仅管理文件或进程，不提供容器隔离证明。

## 知识、报告与修改

- Markdown 是知识原件。SQLite FTS5 只维护可重建的离线索引；语义检索需显式配置本地模型或获准的外部服务。技能版本、来源和最终选择随运行记录保存。
- 应用修改前重新核对原项目版本、差异选区与授权摘要。发生冲突时保留用户文件和草案。提交、推送和创建 PR 均有单独的操作记录。
- 报告从固定发布版本生成 JSON、SARIF 与 Markdown；模板生成 HTML，系统 WebView2 打印同一份 HTML 生成 PDF。正式收录、修复和人工验收条件见[证据规格](docs/specs/复核证据与隔离回归验收.md)。
