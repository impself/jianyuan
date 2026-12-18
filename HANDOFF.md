# Yuanjian 开发交接

## 接手阅读顺序（10 分钟快速上手）

1. 在 `D:\desktop\jobs\projects\yuanjian` 根目录核对 `git rev-parse --show-toplevel` 与 `git status --short`，阅读 [AGENTS.md](AGENTS.md)。
2. 读 [prd.md](prd.md) 与 [arch.md](arch.md)，建立双核心模式（高质量 Coding + Clearwing 安全审计）与 Wails v3 / Go / Tree-sitter / SQLite / Pi SDK 整体心智。
3. **Spec 驱动开发施工入口**：打开 [SDD 总控台](docs/sdd/README.md)，按 5 阶段微原子任务（`S1-01 → S5-04`，每项约 300–550 行代码）一次只实施一张原子施工单，严格遵守每张 Spec 的越界清单与 DoD 验证命令。从 [完整开发计划](docs/outputs/完整开发计划.md) 查看阶段对照，从 [验收状态](docs/PROGRESS.md) 看实测进展。
4. 按当前任务直接打开对应工程规格编码：
   - Coding 引擎与知识库：[规格 01](docs/specs/01-高质量Coding引擎与知识净化.md)
   - 安全分析六阶段流水线：[规格 02](docs/specs/02-专业安全分析内核与审计流水线.md)
   - Pi 协议、ModelProxy、ScanFlow 与容器隔离：[规格 03](docs/specs/03-运行时协议与隔离执行.md)
   - 可执行 SQLite DDL 与状态机：[规格 04](docs/specs/04-数据模型与核心状态机.md)
   - 界面契约与独立质量评测：[规格 05](docs/specs/05-桌面界面与质量验收标准.md)

## 当前开发起点（D01）

目前仓库处于**规格定稿、零产品代码**状态。经用户授权启动 **D01** 时，按以下顺序跑通第一条真实垂直闭环：
1. 初始化 Go 模块（`CGO_ENABLED=1`，配 MinGW-w64）、Wails v3 窗口与 React 19 + Tailwind + shadcn/ui 前端壳；
2. 直接落地 `migrations/001_init.sql`（[规格 04](docs/specs/04-数据模型与核心状态机.md) 的 18 张表 + FTS5）与 Go 单写通道；
3. 编写 `pi-runner/`（锁定 `@earendil-works/pi-coding-agent@1.10.0`），打通 Go ↔ `pi-runner` 双向 JSONL、禁用内置直连工具与本机回环 `ModelProxy`；
4. 验证：冷启动打开窗口 → 发送真实对话 → 观察代理工具调用与 `model_calls` 记录 → 关闭窗口确认零残留子进程。

## 本地配置与密钥（`.env`）

需要本机配置的测试（构建标签 `real_llm`：`S1-05` 的真实模型端到端验收在 `internal/piworker`，以及阶段 1 全量 review 新增的应用层全链路测试在 `internal/app`）读取仓库根目录的 `.env`。读配置与取密钥的共用代码在 `internal/realmodel`，只服务于这些验收测试，不进产品：

1. `Copy-Item .env.example .env` 后填写。`.env` 已被 Git 忽略，绝不提交；进程环境变量里的同名变量优先。
2. **密钥不写进 `.env`**：API Key 只在当前终端会话里用 `$env:YUANJIAN_REAL_LLM_API_KEY` 临时设置一次，测试会用 DPAPI 加密存入 `%LOCALAPPDATA%\yuanjian\real-llm\`，之后不再需要。不要用 `setx` 永久化。
3. `.env` 里出现 API Key 时测试直接失败；配置不齐时测试跳过，跳过不算通过。

## 单项交付登记模板

| 字段 | 必填内容 |
| --- | --- |
| 任务 | 对应阶段（D 编号）、验收项（A/M 编号）与用户可见结果 |
| 版本 | 仓库提交 SHA、已有未提交改动、候选包或运行构建标识 |
| 变更 | 涉及的文件路径、新增/修改的模块边界与依赖变动 |
| 真实检查 | 实际执行的构建/测试/运行命令、输入、退出码与关键输出 |
| 结果与缺项 | 已证实行为、未完成部分、受阻原因与证据文件位置 |
| 独立复查 | 验收人、复查结论及遗留待拍板事项 |
