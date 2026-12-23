# Yuanjian 验收状态

本文件仅记录 Yuanjian 自身代码与候选安装包的真实执行与验收结果。参考仓库（`openCode/`）的源码或测试不计入本仓库验收状态。

状态取值：`待实现` · `开发中` · `待验收` · `受阻` · `需修正` · `通过`

## 原子任务签收记录（SDD 5 阶段体系）

| 任务编号 | 名称 | 对应阶段 | 当前状态 | 签收日期 / 关键实测证据 |
| --- | --- | --- | --- | --- |
| `S1-01` + `S1-02`（原 [SPEC-001](sdd/SPEC-001.md)） | Go 骨架、SQLite 18 表单写通道与 SHA-256 Artifact 仓 | 阶段 1（D01） | **通过** | 2026-12-17；环境 `go1.27.3` + MinGW GCC 15.2.0；`go.mod` 配置 `ignore openCode`；`gofmt -l internal/` 空、`go vet -tags "sqlite_fts5 sqlite_json" ./...` 退出码 `0`、`go test -count=1 -race -tags "sqlite_fts5 sqlite_json" ./...` 退出码 `0`（`3.906s`，20 项用例全绿，含 16×50=800 并发写 `SQLITE_BUSY=0` 及 `busy_timeout=0` 对照、DDL 与规格 04 逐字 100% 匹配、1 字节篡改/路径穿越拦截、FTS5 中英文重建）。非阻塞备注：`unicode61` 连续中文不分词留待 `S3-03` 评估 |
| `S1-03`（[S1-03](sdd/S1-03.md)） | Windows DPAPI 密钥托管与本机回环 `ModelProxy` 轻量账本 | 阶段 1（D01） | **通过** | 2026-12-17；经一轮低熵精简自审（生产 764 行：DPAPI 214 + ledger 145 + proxy 405；测试 624 行）；`gofmt -l internal/` 空、`go vet -tags "sqlite_fts5 sqlite_json" ./...` 退出码 `0`、`go test -count=1 -race -tags "sqlite_fts5 sqlite_json" ./...` 退出码 `0`（`secrets` 1.838s、`modelproxy` 4.779s、`store` 2.992s）；实证 DPAPI 无明文落盘与损坏 fail-closed、OpenAI/Anthropic SSE 实时透传与强类型 usage 解析、MaxSteps 并发原子 429 熔断、MaxCost/MaxDuration 熔断、上游断连记 `unknown` 零重发、发前失败记 `released`、`RecoverUnknownCalls` 幂等恢复与密钥零泄漏。注：本项为协议与故障层，真实模型端到端验收由 `S1-05` 承担 |
| `S1-04`（[S1-04](sdd/S1-04.md)） | `pi-runner` 薄壳（Pi SDK 1.10.0、禁用内置工具与 JSONL 桥接） | 阶段 1（D01） | **通过** | 2026-12-17 签收（评审意见收口后复验通过，按用户指示签收）。版本：基线 `1244512` + 未提交的 `pi-runner/` 改动；环境 Node `v22.23.2`、npm `11.7.0`。命令与退出码：`npm ci` `0`；`npm run build` `0`（产出 `dist/index.js`）；`tsc --noEmit -p tsconfig.test.json` `0`（源码与测试严格类型检查）；`npm test` `0`（9/9，`20.9s`，含构建与类型检查）。规模：生产 570 行（`protocol.ts` 164 + `bridge-tools.ts` 78 + `index.ts` 328），测试 613 行（全部为有类型 `.ts`，Node 22 原生运行，无 `any`/`as`/`!`）。持久测试实证（`pi-runner/test/smoke.test.ts`，均为真实 `node dist/index.js` + 本地脚本化模型）：① 首帧 `ready`（`sdk_version:"1.10.0"`），stdout 零杂音，`shutdown` 1 秒内退出码 `0`；② 模型请求工具集严格等于 `allowed_tools`，`allowed_tools` 含内置名（`bash`）被拒 `TOOL_NOT_ALLOWED`；③ `tool_call → tool_result` 往返、`turn_end` 用量汇总、会话文件持久化与跨进程恢复；④ 协议由 `init.api` 决定（模型名 `gpt-4o` 不带 `api` 仍走 Anthropic），`proxy_url` 原样作 BaseURL（GLM 式 `/api/paas/v4` 路径原样透传），仅发送 `yj-placeholder`，环境变量里的伪真实 Key 不泄漏；⑤ stdin EOF 在空闲、尾帧不带换行、推流中三种情况下均 1 秒内退出码 `0`，且尾帧先被处理；⑥ 畸形 JSON、非法字段、恰好 4 MiB、超 4 MiB 分别得到 `INVALID_JSON`、`INVALID_FRAME`、正常解析、`FRAME_TOO_LARGE`，进程保持存活；⑦ `cancel` 真正中止在途模型请求并输出 `cancelled`，之后可继续服务；⑧ `max_turns=1`：仅 1 次模型请求、`stop_reason:"max_turns"`、超限的工具调用不下发 Go；⑨ HTTP 429 只报 1 次 `MODEL_HTTP_429`，等待 2.6s 无自动重发；⑩ 未捕获异常退出码 `1`。SDK 隐式模型调用策略：自动重试关闭、缓存保温关闭（SDK 默认 `idle` 会发无人请求的付费调用）、上下文压缩保持 Pi 原生默认开启。子进程仅凭 `PATH`/`SYSTEMROOT`/`YUANJIAN_SESSION_DIR` 三个环境变量即可工作。评审核对结论：`settleCredentialWrites()` 对本壳为空操作（只有 `setRuntimeApiKey`/`removeRuntimeApiKey`/`login`/`logout` 入队，`registerProvider` 不写凭据，`auth.json` 落盘内容为 `{}`），故未加；`dispose()` 已内含 `agent.abort()`。遗留：`npm audit` 报 3 项（1 低 2 中，均为锁定 SDK 的传递依赖 `semver`、`minimatch`），修复需把 SDK 降到 1.7.0，属上游问题；"退出过程中再出错则非零码胜出"的竞态分支没有独立测试；Go `piworker`、真实模型端到端与跨模块验收留给 `S1-05`，本项未修改任何 Go 代码 |
| `S1-05`（[S1-05](sdd/S1-05.md)） | Go `piworker` 进程管理、工具路由与真实模型端到端验收 | 阶段 1（D01） | **通过** | 2026-12-17，`13da6bc` + `piworker` 本地变更。智谱 `glm-5.3-flash` 完成真实文件读取和工具结果往返，调用 2/6 次，`model_calls` 为 `[settled settled]`，测试和 runner 退出码均为 `0`。当前候选的全仓 `-race` 也已通过。详见 [S1-05 独立验收](outputs/S1-05-独立验收.md)与 [S1-06 全仓验证](outputs/S1-06-开发验证.md)。 |
| `S1-06`（[S1-06](sdd/S1-06.md)） | 工作区路径约束、Go 应用服务及回环 SSE | 阶段 1（D01） | **通过** | 2026-12-18，复验 `6c8ec24` + 本地变更。根路径不一致时拒绝扫描与读取，模型只收到稳定的工具拒绝原因，运行失败按阶段记录。全仓 `-race` 62 项顶层测试通过；独立后端测试连续通过 3 次，双模式历史独立，SSE 重连不增加模型调用。详见 [S1-06 独立验收](outputs/S1-06-独立验收.md)。 |
| `S1-07`（[S1-07](sdd/S1-07.md)） | Wails v3 桌面壳与 React 19 双模式界面 | 阶段 1（D01） | **通过** | 2026-12-19，`a251b0f` + 审查修正。全仓 Go `-race` 78 项顶层测试、前端 40/40、runner 10/10、正式构建及双模式关窗恢复通过。修正后的正式桌面构建使用智谱真实模型完成工具往返，2/6 次均为 `settled`；同一任务重连未重复提交或计费，正式桌面程序以 `0` 退出。[审查修正验证](outputs/S1-审查修正验证.md) · [修正后真实模型复验](outputs/S1-07-修正后真实模型复验.md)。 |
| `S2-01`（[S2-01](sdd/S2-01.md)） | C/C++/Python 符号、入口和废弃声明提取 | 阶段 2（D02） | **通过** | 2026-12-20，`a251b0f` + 工作区改动。SQLite 逐项核对 36 个符号；语法残缺标记通过；修改 1 个文件后未修改文件缓存命中 2/2；连续解析 500 个文件，提取 60,000 个符号，无崩溃。`go vet`、专项 `-race`、全仓 `-race`（83 项顶层测试）和 `staticcheck` 均以 `0` 退出。见[开发与验收](outputs/S2-01-开发与验收.md)。 |
| `S2-02`（[S2-02](sdd/S2-02.md)） | C、C++、Python、Java、Go 跨文件调用图及五档可达性 | 阶段 2（D02） | **通过** | 2026-12-20，`a251b0f` + 工作区改动。五档状态、1,101 个符号的循环图、跨版本隔离通过；全仓 Go `-race` 90 项顶层测试通过，退出码 `0`。Pi 三项工具完成本地协议往返，4 次本地请求均结算为 `settled`。见[开发与验收](outputs/S2-02-开发与验收.md)。 |
| `S2-03`（[S2-03](sdd/S2-03.md)） | 内嵌 MinGit、普通目录影子裸仓、`worktree_leases` 写锁与草案暂存（Shelve） | 阶段 2（D02） | **通过** | 2026-12-21，`ee4affb` + 工作区改动（用户验收通过）。`internal/gitws`（`mingit.go`、`shadow.go`、`lease.go`）+ `workspace.Scope.Allows`；`gofmt`、`go vet`、`staticcheck` 均以 `0` 退出；`internal/gitws` `-race` 8/8 通过（`8.378s`）。全仓 `-p 2 -race` 100 项顶层测试中 99 项通过，唯一失败项 `internal/app/TestChatEventStream` 为历史跟踪的 `piworker` 20s 启动超时（单测诊断复测 `4.53s` 通过）。见[开发与验收](outputs/S2-03-开发与验收.md)。 |
| `S2-04a`（[S2-04](sdd/S2-04.md)） | 分组 Diff 解析（`feature/cleanup`）、`selection_hash` 与防冲突原子落盘 | 阶段 2（D02） | **通过** | 2026-12-21，`ee4affb` + 工作区改动（用户验收通过）。`internal/gitws/hunks.go` + `hunks_test.go`；`gofmt`、`go vet`、`staticcheck` 均以 `0` 退出；`internal/gitws` `-race` 12/12 通过（`9.620s`）。见[开发与验收](outputs/S2-04a-开发与验收.md)。 |
| `S2-04b`（[S2-04](sdd/S2-04.md)） | `EditService`、编码模式受控 Worktree 写工具与 Wails 绑定 | 阶段 2（D02） | **通过** | 2026-12-21，`ee4affb` + 工作区改动（用户验收通过）。`edit_service.go`、`edit_tools.go`、`bridge-tools.ts`、`main.go` 接线及 `sse.go` 修复。`pi-runner` 10/10、`gofmt`、`go vet`、`staticcheck`、`internal/app` 13/13（`-race`）、`cmd/yuanjian` 4/4（`-race`）及 Wails 绑定生成均以 `0` 退出。见[开发与验收](outputs/S2-04b-开发与验收.md)。 |
| `S2-04c`（[S2-04](sdd/S2-04.md)） | 前端本地 Monaco 分栏审批面板与真实桌面 E2E | 阶段 2（D02） | **通过** | 2026-12-21，`ee4affb` + 工作区改动（用户验收通过，已清理未用的 `@monaco-editor/react`）。`DiffApprovalPanel.tsx`（直调 `monaco-editor`）、`monaco.ts` 同源 worker、`diffSelection.ts` 与懒加载接入 `WorkPane.tsx`。`npm.cmd test` 51/51、`vite build`（零 CDN 字符串）及真实 WebView2 6 步 E2E 冒烟通过（`exit.code=0`、`fatalErrors=[]`）。见[开发与验收](outputs/S2-04c-开发与验收.md)。 |
| `S2-05`（[S2-05](sdd/S2-05.md)） | Windows Docker/Podman 五重隔离执行器与无容器降级 | 阶段 2（D02） | **通过** | 2026-12-21，`9e1e8bd` + 工作区改动（用户验收通过）。`internal/sandbox`（`runtime.go`、`runner.go`、`sandbox_test.go`）；`gofmt`、`go vet`、`staticcheck` 均以 `0` 退出；Docker Desktop Server `29.3.0` + `alpine:3.20` 实测 `sandbox` `-race` 4/4 通过（`8.564s`）。见[开发与验收](outputs/S2-05-开发与验收.md)。 |
| `S2-06a`（[S2-06](sdd/S2-06.md)） | 容器化 Semgrep 旁路、容器 stdio MCP 透传、`SKILL.md` 只读校验与 `SandboxService` | 阶段 2（D02） | **通过** | 2026-12-21，`9e1e8bd` + 工作区改动（用户验收通过）。`semgrep.go`、`mcp_bridge.go`、`sandbox_service.go`、`main.go` 接线及 `forceRemoveContainer` 幂等修复。`gofmt`、`go vet`、`staticcheck`、`sandbox` `-race` 9/9（`7.382s`，含 `RevokeMCP` `102.8ms` 销毁）、`cmd/yuanjian` 4/4 及 Wails 绑定生成均以 `0` 退出。见[开发与验收](outputs/S2-06a-开发与验收.md)。 |
| `S2-06b`（[S2-06](sdd/S2-06.md)） | 前端 `@xterm/xterm` 终端抽屉与真实容器状态徽章 | 阶段 2（D02） | **通过** | 2026-12-21，`9e1e8bd` + 工作区改动（用户指示提交签收）。新增 `@xterm/xterm`、`@xterm/addon-fit`、`TerminalDrawer.tsx`、`sandbox.ts` 与 `sandbox.test.ts`，接入顶部真实容器状态徽章、状态栏按钮与 ``Ctrl+` `` 快捷键。`npm.cmd test` 53/53、`vite build`（懒加载 `TerminalDrawer` `336.09 kB`）、独立验收构建与真实 WebView2 E2E 冒烟（Docker `alpine:3.20` ANSI 日志回放、`defaultCollapsed=true`、`terminalLoaded=true`、`fatalErrors=[]`、`exit.code=0`）均以 `0` 退出。缺项备注：当前为历史日志 Artifact 回放与刷新，尚未接实时执行中 SSE 输出流；`semgrep/semgrep` 镜像未安装。见[开发与验收](outputs/S2-06b-开发与验收.md)。 |
| `S2-07`（[S2-07](sdd/S2-07.md)） | 开发基准集 `eval/dev-bench/` 搭建与平台内 G0 基线留档 | 阶段 2（D02） | **通过** | 2026-12-21，`c2748b4` + 阶段 2 签收提交（用户验收通过）。补齐 `--evidence-dir` 原始账本（`ledger.sqlite`）与 SHA-256 `artifacts/` 留档（零 `secrets.bin`）并独立重读核验：`eval/dev-bench/baseline-g0.json` 一次通过 4/4、人工无冗余 3/4（`DEV-LEG-02` 复制 `quote_order_total` 3 行计算逻辑如实记 `no_redundancy: false`）、联合合格 3/4、总 Token `74,541`（平均 `18,635`）、平均墙钟 `34,753 ms`、**28/28 `settled`（`all_model_calls_settled: true`）**、**4/4 `artifacts_verified: true`**。见[开发与验收](outputs/S2-07-开发与验收.md)、[缺口补齐与实测](outputs/S2-剩余缺口补齐与实测.md)与[留档复核](outputs/S2-桌面入口与G0留档复核.md)。 |
| `S3-01`（[S3-01](sdd/S3-01.md)） | 内部 Feature Flag、五档可达性排序降权、覆盖率加权与上下文状态条 | 阶段 3（D03） | **通过** | 2026-12-22，`648c4e7` + 审查修正（用户确认签收）。`DefaultFlags()` 暂定 G0 全关且与 `G3` 分离；接入 `EnsureCallGraph`、覆盖率入口及知识预算上限；WebView2 冒烟通过导入/清除；开发集 `G2 vs G0` Δ=0、Token `+1.8%`、未满足保留条件。见[审查修正与验证](outputs/S3-审查修正与验证.md)。 |
| `S3-02`（[S3-02](sdd/S3-02.md)） | 写前复用召回、增量伴随清理与开发集 `G2 / G2R` 对照 | 阶段 3（D03） | **通过** | 2026-12-22，`648c4e7` + 审查修正（用户确认签收）。`find_reusable_symbols` 真实调用成功率升至 **`8/8 (100%, 0 bad_arguments)`**；伴随清理已接入 Worktree 审批流；开发集 `G2R vs G2` Δ=0（`G2R DEV-LEG-02` 漏写函数体），未满足保留条件。见[审查修正与验证](outputs/S3-审查修正与验证.md)。 |
| `S3-03`（[S3-03](sdd/S3-03.md)） | L2–L4 Markdown 知识库、FTS5 离线重建、自动失效与批量待办 UI | 阶段 3（D03） | **通过** | 2026-12-22，`648c4e7` + 审查修正（用户确认签收）。`go.yaml.in/yaml/v3` 解析、发现/新建/编辑/失效重绑与跨项目隔离已通过 WebView2 冒烟；开发集 `G1 vs G0` 与 `G3-R vs G2R` Δ=0，未满足保留条件。见[审查修正与验证](outputs/S3-审查修正与验证.md)。 |
| `S3-04`（[S3-04](sdd/S3-04.md)） | Highest-Tier-Wins 分级评审引擎（Tier 3/2/1 短路与独立会话） | 阶段 3（D03） | **通过** | 2026-12-22，`648c4e7` + 审查修正（用户确认签收）。WebView2 验证 `TIER3` 评审卡/转安全审计；真实重跑捕获并修复 `spawnIndependentReviewer` 传入主 `TaskID` 致 429/403 Bug（新增直连 `ModelProxy` 回归测试通过）；`G3` 真实评审 `3/0`（0 错误），未触发返工。见[审查修正与验证](outputs/S3-审查修正与验证.md)。 |
| `S3-05`（[S3-05](sdd/S3-05.md)） | 代码库大扫除与 Git 交付三档轻量门禁 | 阶段 3（D03） | **通过** | 2026-12-22，`648c4e7` + 审查修正（用户确认签收）。WebView2 实测 Stage→无本地身份 Commit→PR 面板展示及无写锁 `S3-ProjC` 勾选 `orphan.go` 创建隔离清理任务（原目录未删）；豁免一次一用、门禁范围判定与 PR REST API 回归通过。见[审查修正与验证](outputs/S3-审查修正与验证.md)。 |
| `S3-06`（[S3-06](sdd/S3-06.md)） | 开发基准集 6 组对照实测与净收益裁决 | 阶段 3（D03） | **通过** | 2026-12-22，`glm-5.3-flash` 六组重跑完成（用户确认签收）：24 份 `ledger.sqlite` 全部 `settled`、0 Token 差额、79 份 Artifact SHA-256 核验通过、`find_reusable_symbols` `8/8 (100%)`、评审 `3/0`；严格联合合格六组均为 `3/4`，全部对照均「未满足保留条件」，维持 `DefaultFlags()` 为 `G0`。见[dev-summary.md](../eval/dev-bench/dev-summary.md)与[审查修正与验证](outputs/S3-审查修正与验证.md)。 |
| `S4-01`（[S4-01](sdd/S4-01.md)） | 阶段 0 补全：正则/AST 危险 Sink 与 C/C++/Python 过程内污点分析 | 阶段 4（D04） | **通过** | 2026-12-22，用户确认签收（基线 `88c35f1` + 本次提交）。入口可达性与缓存隔离通过复核；`internal/analyzer` `-race` 全绿（`14.522s`）。见[审查修正与验证](outputs/S4-审查修正与验证.md)。 |
| `S4-02`（[S4-02](sdd/S4-02.md)） | 阶段 1 风险打分、A/B/C 切片（大文件按入口再切）与六阶段看板 | 阶段 4（D04） | **通过** | 2026-12-22，用户确认签收（基线 `88c35f1` + 本次提交）。`SceneChange` 目录目标展开为实际匹配文件使目录与文件覆盖率一致（`1/1`）；`internal/audit` `-race` 全绿（`27.578s`）。见[审查修正与验证](outputs/S4-审查修正与验证.md)。 |
| `S4-03`（[S4-03](sdd/S4-03.md)） | ScanFlow 默认 8 并发只读调度池、熔断与崩溃断点续跑 | 阶段 4（D04） | **通过** | 2026-12-22，用户确认签收（基线 `88c35f1` + 本次提交）。`CompleteTask` 不覆盖 `paused`，`RecoverOnStartup` 隔离 `sending`/`unknown` 防重发，`Close()` 优雅暂停；`scanflow` `-race` 全绿（`4.564s`）。见[审查修正与验证](outputs/S4-审查修正与验证.md)。 |
| `S4-04`（[S4-04](sdd/S4-04.md)） | 阶段 2 ReAct Hunter（`E0→E1`）与阶段 3 对抗独立盲复核（`E2`） | 阶段 4（D04） | **通过** | 2026-12-22，用户确认签收（基线 `88c35f1` + 本次提交）。接入 `LoadActiveL4Memories` 喂入本项目 `active` L4 记忆；`AuditView` 新增异构盲复核模型下拉并复用 `modelPresets.ts`，`audit_pipeline.go` 持久化 `verifier_model`；`modelproxy`/`audit`/`app` `-race` 全绿。见[审查修正与验证](outputs/S4-审查修正与验证.md)。 |
| `S4-05`（[S4-05](sdd/S4-05.md)） | 阶段 4 容器 PoC 触发（`E3`）与最小防御补丁判据（`E4`） | 阶段 4（D04） | **通过** | 2026-12-22，用户确认签收（基线 `88c35f1` + 本次提交）。覆盖 `E2+E3` 补跑、PoC 覆盖拦截与持久化 `run_patch_proof`/`poc_image`；`PatchProofPanel` 加 `key`、`splitShellArgs` 支持引号、toast 区分成功/警告；Docker 真实容器联调通过、零残余容器。见[审查修正与验证](outputs/S4-审查修正与验证.md)。 |
| `S4-06`（[S4-06](sdd/S4-06.md)） | 阶段 5 机制记忆、3 轮变体循环、7 状态机与修复单交 Coding 闭环 | 阶段 4（D04） | **通过** | 2026-12-22，用户确认签收（基线 `88c35f1` + 本次提交）。补齐 `MarkUncheckedOnRevision` 并经 `syncAfterNewRevision` 统一联动新版本刷新/应用/Semgrep；接入 `ResolveUnknownCall` 方案 A、CI 测试门禁、三栏分界线拖动修复与 `TestChatEventStream` 冷启动超时对齐。`audit` `27.578s`、`app` `60.897s`（`-race`）、前端 `58/58`、Wails 绑定 `0` 警告（93/75）、正式包 SHA-256 `560A91C0...D148`。见[审查修正与验证](outputs/S4-审查修正与验证.md)。 |
| `S5-01`（[S5-01](sdd/S5-01.md)） | 不可变三区冻结报告发布、脱敏预览与四格式双视图导出 | 阶段 5（D05） | **待验收** | 2026-12-22，基线 `5350579` + 工作区改动。`internal/reports` `-race` 4/4（及批查补丁优化后重跑 `6.722s`）；冻结不可变、零正式免责声明、四格式一致性、脱敏零泄露、失败隔离与防篡改全过，全程 `model_calls=0`。见[开发与验收](outputs/S5-开发与验收.md)。 |
| `S5-02`（[S5-02](sdd/S5-02.md)） | 报告导出与脱敏预览弹窗 + 后端 WebView2 PDF | 阶段 5（D05） | **待验收** | 2026-12-22，按用户指示主推 MD/HTML/JSON/SARIF 导出、暂不以 PDF 作验收卡点；后端 `pdf_webview.go` 真机实测 `273,700 bytes, 15 pages, 2.15s` 通过（零新增第三方依赖），`ReportService` 绑定 0 警告，`ReportExportModal.tsx` 已接入 `AuditView.tsx`，前端 `58/58` 与构建全过。见[开发与验收](outputs/S5-开发与验收.md)。 |
| `S5-03`（[S5-03](sdd/S5-03.md)） | Windows 11 x64 候选安装包打包与检包脚本 | 阶段 5（D05） | **待验收** | 2026-12-22，`build/windows/{package.ps1,verify-bundle.ps1,THIRD_PARTY_LICENSES.txt}` 实跑通过（含前端 99/99 接口补齐）：`.workbuddy/s5-pkg/yuanjian-0.1.0-rc1-windows-amd64.zip`（SHA-256 `4a8bb44b...732d5a`）、`yuanjian.exe`（`390264c1...7477682`）、`13` DLL（0 MinGW 依赖）、Pi SDK `1.10.0`、零 `openCode`/`heldout`/`secrets.bin`；缺项：离线便携 Node/MinGit 未打入、干净 VM 中文空格路径未手工验证。见[开发与验收](outputs/S5-开发与验收.md)。 |
| `S5-04`（[S5-04](sdd/S5-04.md)） | 离线评测器 `cmd/yuanjian-eval` 与独立验收集 M01–M06 实测 | 阶段 5（D05） | **受阻** | 2026-12-22，离线评测器与四表 `eval.db` 已就绪，`cmd/yuanjian-eval` `-race` 3/3 全过（含 11/12 交集 10/12 拦截、分母为 0 判 `EVIDENCE_INSUFFICIENT`），空库 CLI 返回 `EXIT=1`。**阻塞项**：本机不存在冻结的 `eval_data/heldout/` 独立验收集，未运行 M01–M06 正式评测。见[开发与验收](outputs/S5-开发与验收.md)。 |

**阶段 2 剩余四项验收缺口补齐（2026-12-21，用户已签收）：** `c2748b4` 加阶段 2 签收提交。真实 WebView2 完成手工分组和仅应用功能选区；用终端运行本地 Semgrep，收到 5 个实时日志帧和 1 条扫描结果；真实容器日志保留无换行尾部。独立重读 G0 的 4 份 SQLite 账本，确认 28 次模型调用、4 条执行记录及 12 份原件。见[桌面入口与 G0 留档复核](outputs/S2-桌面入口与G0留档复核.md)。

**同项目多会话支持与长思考超时修复（2026-12-21，用户已签收）：** 新增迁移 `004_session_title.sql`（`title`/`archived`）与 `ChatService` 多会话接口（创建、列表、自动/自定义标题、重命名、空会话物理删、历史会话归档留账本）；前端 `useWorkspaceStore` 按 `sessionID` 管理并发流与草稿（切会话不中断后台流），新增 `SessionBar.tsx` 并接入 `ChatPanel` 与侧栏；另修复 `Makefile` `make run` 在 Windows GNU Make 3.81 下的引号报错（`exec "./$(EXE)"`），将单轮提问超时常量统一从 `2m` 放宽为 `chatRunTimeout = 10m` 并为 `text_delta`/`thinking_delta` 增加 `100ms` 固定合批落库（20 条突发分片合并为 1 行）。见[同项目多会话开发与验收](outputs/S2-同项目多会话-开发与验收.md)。

**阶段 2 六项 P1 修正（2026-12-21，开发回归通过）：** `34ccdb2` 加当前工作区。审批预览绑定、写锁收尾、新版本登记、审批失败恢复、Git 路径校验、MCP 启动期间撤销均有回归。全仓 Go `-race` 125 项顶层测试通过；真实 Docker 启动期间撤销耗时约 `146 ms`，无残留容器。Windows 文件符号链接用例因权限跳过，NTFS 目录联接用例通过。本记录不改变阶段签收状态，其他缺项维持原状态。见[修正与回归](outputs/S2-P1-修正与回归.md)。

**阶段 2 架构与代码规范复核（2026-12-21，开发回归通过）：** `34ccdb2` 加当前工作区。完成审批中断恢复、MCP 响应编号配对、Unified Diff 库解析、共享文件替换与 MinGit 清理错误报告。全仓 Go `-race` 131 项顶层测试通过，前端 53/53，桌面构建通过。真实进程中断和 Docker 配对回归通过；未模拟断电，也未改变其他验收状态。见[实际验证记录](outputs/S2-架构与代码规范修正.md)。

**首次导入按需读取（2026-12-21，A02 专项通过）：** 打开文件夹不扫描或分析；文件树和预览按需读取，手动锁定或首次发送对话才生成快照。桌面实测验证导入和预览后均无快照、会话或模型调用，路径检查专项 6/6 通过。见[开发与验收](outputs/首次导入按需读取-开发与验收.md)。

**单次对话轮数上限（2026-12-21，A10 专项通过）：** `a251b0f` + 工作区改动，`maxChatSteps = 40`，保留 2 分钟超时。Go 应用、Pi 和本地 HTTP 端点的集成验收确认：请求恰好 40 次，`model_calls` 40 条均为 `settled`，任务以 `partial / max_turns` 结束；从 SQLite 读回全部 40 段输出和 39 条已完成的工具结果记录。未调用云端模型。

- `go test -count=1 -v -race -tags "sqlite_fts5 sqlite_json" -run '^TestChatStepBudgetEndsAsPartial$' ./internal/app` 退出码 `0`；日志为 `.workbuddy/chat-step-limit-40/focused-race-retest.log`。启动超时的单次记录为 `focused-race-final.log`，该次没有发出模型请求。
- `go vet -p 2 -tags "sqlite_fts5 sqlite_json" ./...` 与 `go test -p 2 -count=1 -v -race -tags "sqlite_fts5 sqlite_json" ./...` 退出码均为 `0`；全仓 92 项顶层测试通过，无数据竞争报告。已有 Windows 文件符号链接子项因权限跳过。日志为 `.workbuddy/chat-step-limit-40/go-vet-final.log` 和 `repository-race.log`。

**`S2-01` Java / Go 扩展（2026-12-20）：通过。** 新增两种语言的符号、入口和废弃声明提取；SQLite 逐项核对 35 个符号，两种语言的局部语法错误验证通过。修改一个文件后未修改文件缓存命中 2/2。专项 7/7、全仓 Go `-race` 86 项顶层测试通过。见[Java 与 Go 扩展验收](outputs/S2-01-开发与验收.md#java-与-go-扩展2026-12-20)。

**`S2-01` 优化与独立构建（2026-12-20）：** 语法解析、分析流程和 SQLite 读写分别维护；同一版本重复分析保留已有可达性字段。专项 5/5、全仓 Go `-race` 84 项顶层测试通过。Windows x64 EXE 已从前端文件快照独立构建，见[优化与构建记录](outputs/S2-01-开发与验收.md#后端结构优化与桌面构建2026-12-20)。

**前端完成版构建与桌面核验（2026-12-20）：** `a251b0f` + 当前工作区，`wails3 build` 和 `npm.cmd --prefix frontend test` 均以 `0` 退出，前端测试 46/46。正式产物 `bin/yuanjian.exe` 的 SHA-256 为 `da5c841c030ddae3d23a13d07a894e8ce35b04bb25d510188f82d74fc358cc5c`。核对 EXE 内的 `index.html`、`index-B7spfgbQ.js` 和 `index-DDwSHEtj.css` 与本次构建产物逐字节一致。旧版、当前版各启动一次：新版显示实时状态栏（后端已连接），设置页可查看外观主题，点击后能打开全局命令面板；旧版未显示状态栏和命令面板。两个程序正常退出，退出码均为 `0`。验证使用专用数据目录，项目数和模型调用数均为 `0`。旧版备份和原始日志位于 `.workbuddy/frontend-final/run-20261220-170953610/`。

**阶段 1（`S1-01` 至 `S1-07`）独立验收：通过（2026-12-19）。** [独立审查](outputs/S1-独立验收与代码审查.md)发现的五项已修正，[本地和桌面回归](outputs/S1-审查修正验证.md)与[修正后真实模型复验](outputs/S1-07-修正后真实模型复验.md)通过。偶发的 Pi runner 启动超时继续跟踪。

**阶段 1 全量 review（2026-12-18）**：对 `S1-01`–`S1-07` 的全部代码做了一轮 review，确认并修正 16 个问题，最要紧的三个是：进程被强行结束后的恢复逻辑写了但从没接到启动流程里；回答进行中事件流闪断一次，界面就永久卡住；工具失败的文本可能让模型那一侧的工具调用永远等不到结果。Go 全量回归、`staticcheck`、前端与 `pi-runner` 测试全绿，桌面端验收扩充到 56 项。未完成的一项：真实云端模型的两项验证被供应商额度拦住（HTTP 429，额度 2026-12-19 02:39 重置），需要重跑。已知未处理的问题与工具链建议一并列在[阶段 1 全量 Review 与端到端验证](outputs/S1-全量Review与端到端验证.md)。

**界面改版（2026-12-18）**：桌面界面整体对齐 ZCode Desktop 的设计与 DSH（DeepSeek Harness）的细节——没有系统标题栏的窗口与自绘窗口按钮、左侧项目栏、中间限宽的对话列、右侧带文件树与只读预览的工作区，配色换成中性灰底与近白色主按钮；提问改为靠右的气泡，回答按 Markdown 渲染，阅档记录一行一条并可点开预览。新增后端只读接口 `ProjectService.ReadFile`，走和模型读文件相同的范围校验与版本核对。全量检查与单元测试全绿，桌面端验收 61 项通过 60 项（1 项真实云端模型跳过）。没有由自动化覆盖的交互（拖动窗口、双击标题行最大化、最小化、链接打开、拖动调宽）与其它遗留见[界面改版验证](outputs/S1-07-界面改版验证.md)。

**后端精简（2026-12-18）**：读完阶段 1 的全部后端生产代码后做了一轮只调整组织方式、不改行为的精简，共 5 个提交（`992b7c3`、`b85c7fb`、`d19a53b`、`f71ffec`、`09544ef`）。`chat_service.go`、`projects_repo.go`、`scanner.go`、`proxy.go` 四个各混着多种职责的大文件按职责拆开，500 行以上的生产文件从 4 个降到 1 个；`execute` 里三段闭包收成 `toolJournal` 并补了单测。4 个纯搬移的提交用工具逐个顶层声明核对过。全量检查与单元测试全绿（顶层测试 77 项），桌面端验收 61 项通过 60 项（1 项真实云端模型跳过），与精简前一致。总行数没有减少（5,401 → 5,583），换来的是每个 review 单元只讲一件事。数字、过程、待拍板事项与按顺序读后端的导读见[后端精简](outputs/S1-后端精简.md)。

**真实云端模型实测与合入 `main`（2026-12-19）**：供应商额度恢复后补上了 `S1-07` 验收条件里唯一缺实测的一条。Go 层两个真实模型端到端测试通过，桌面端启用真实模型 65 项全部通过。过程中再次观察到 pi-runner 启动偶发超时（已取得对照数据，根因未确证），并发现 runner 给模型的工具没有参数说明，两项都记为待拍板。同时落实的决定：`s1-07` 快进合入 `main` 并推送；`.gitignore` 补上本地运行数据等防御性规则；不升级 Go 工具链；验收脚本不收入仓库；自动提交规则不写进 `AGENTS.md`；预留接口不删。详见[真实模型验收](outputs/S1-07-真实模型验收.md)。

## 第三阶段复查修正（2026-12-22）

基线 `648c4e7` 加本地工作区，Windows x64、Go 1.27.3、Node.js 22.23.2、Wails 3.1.0。以下为开发回归，第三阶段仍为待验收。证据保存在本机 `.workbuddy/s3-repair/`。

1. **同一任务返工**：读取与编辑继续使用该任务的隔离工作目录；其他任务仍受写锁限制。`TestReworkReadsAndEditsPendingWorktree` 检查实际文件；`TestDesktopReviewLoopReworksTwiceAndStopsForHuman` 检查三轮评审收到的不同内容。
2. **PR 令牌发送地址**：Wails 的 `CreatePRInput` 不接收平台或 API 地址。Go 根据选定的 Git 远端读取对应主机的凭据，创建前复核远端地址。
3. **PR 源分支和目标分支**：以远端公布的提交编号复核两个分支，目标分支的提交编号纳入审批摘要。未推送源分支、目标分支变化均会拦截。`TestParseRemoteRepoAndRESTPRWithGate` 使用本地裸仓库和回环 HTTP 协议测试。
4. **风险确认**：Commit、Push、PR 单独检查。需要确认时，用户必须明确勾选；Go 在使用一次性豁免之前检查确认结果。已验证未确认时提交和 PR 被拒绝，确认后原豁免仍可使用一次。
5. **清理任务**：用当前版本重新核验所选线索和文件摘要。只在隔离目录生成文件或符号删除差异，有差异才进入审批；失败释放写锁。`TestCleanupSelectedSymbolProducesReviewableDiff` 检查原目录、清理分组、无效选择及源码变化。
6. **知识失效**：接受前检查 Markdown 原件与最新版本的绑定摘要。过期条目及保存后仍使用旧摘要的候选均不能进入检索。
7. **首次通过率**：返工前保存首次候选，首次与最终候选分别执行同一套容器测试并记录执行编号和日志。无返工时共用一次结果。缺少首次独立证据的返工任务不能用于收益裁决。`TestIndependentCandidateScores` 实测首次失败、最终通过。
8. **知识原件更名和删除**：相同 ID 和摘要的原件更名时更新路径，删除后归档。`TestKnowledgeSearchRebuildInvalidateAndPromote` 检查重建索引与检索结果。
9. **项目切换**：知识、清理、Git 面板按项目重新创建，清除上一项目的编辑内容、选择、令牌输入与确认状态。已验证严格类型检查与构建，未进行桌面点击验收。
10. **功能修改与伴随清理**：同一个 Git 差异块内的完整符号删除可以独立审批。仅成为未引用状态的符号保留为提示。`TestAttachCompanionCleanupTagsOrphanHunk` 实际应用功能选区，验证旧函数仍在。
11. **高风险文件覆盖**：按当前版本、相对路径和文件摘要核对检查证据。Semgrep 记录实际扫描文件，审计只认可已完成的整文件任务项。缺少文件范围的普通命令成功记录不能证明高风险文件已经检查。`TestSemgrepRealContainerScan` 使用 `semgrep/semgrep:1.144.0` 验证局部扫描和内容变化。

### 验证命令与产物

- `wails3 generate bindings -d frontend/bindings -ts -i -f '-tags "sqlite_fts5 sqlite_json"' ./cmd/yuanjian`：退出码 0，见 `bindings.log`。
- `gofmt -l internal cmd eval/dev-bench/runner eval/dev-bench/compare` 未列出文件；`go vet -tags "sqlite_fts5 sqlite_json" ./...` 退出码 0，见 `format-final.log`、`vet-final.log`。
- `go test -p 1 -count=1 -race -tags "sqlite_fts5 sqlite_json" -v ./...`：首轮退出码 0，见 `race.log`。Windows 缺少创建文件符号链接的权限，跳过一项顶层测试和一项子测试。
- `npm.cmd --prefix frontend test`（含 `tsc --noEmit`）54/54、`npm.cmd --prefix frontend run build`、`npm.cmd --prefix pi-runner test`（含构建和类型检查）11/11，退出码均为 0，见 `frontend-final.log`、`build-final.log`、`pi.log`。Vite 提示部分构建文件超过 500 kB。
- `go build -tags "production acceptance sqlite_fts5 sqlite_json" -trimpath -buildvcs=false -ldflags "-w -s -H windowsgui" -o .workbuddy/s3-repair/yuanjian-acceptance.exe ./cmd/yuanjian`：退出码 0，见 `desktop-build.log`。文件 SHA-256：`84B0348DB4F3DA28F746AFCA5C0CFB063C9F562E4541653CA91AEDF7FA3D100B`。
- `original.csv` 记录修改前的 SHA-256，`changes.csv` 和 `changes.diff` 记录本轮差异。恢复时按清单逐项核对当前摘要，从 `before/` 的同名副本手工恢复源文件；Wails 绑定按上述命令重新生成。有后续编辑时请保留后续变更。

未调用付费模型，未重跑六组对照，未访问独立验收集，未操作真实托管平台。保留 `coding.DefaultFlags() == coding.FeatureFlags{}`（G0），等待授权后再进行六组对照及人工核对。

## P1 功能验收总表（A01–A12）

| 编号 | 验收项 | 对应阶段 | 当前状态 | 证据位置 |
| --- | --- | --- | --- | --- |
| A01 | 安装、启动与退出（含本地 SQLite 底座） | 阶段 1 / 阶段 5 | 开发中 | `S1-01/S1-02` 已通过；独立复测通过正式桌面构建、启动、原生目录选择与空闲退出，安装包由阶段 5 验收 |
| A02 | 工作区、影子基线与禁读保护 | 阶段 1 / 阶段 2 | 开发中 | 已验收根目录授权、禁读保护、[首次导入按需读取](outputs/首次导入按需读取-开发与验收.md)和 `S2-03` 影子裸仓与 Git Worktree 隔离，见[开发与验收](outputs/S2-03-开发与验收.md)。 |
| A03 | 双模式独立会话与 Pi 接管 | 阶段 1 | 通过 | 双模式历史与草稿隔离、退出恢复、事件流续读通过；修正后的正式构建通过真实模型工具往返与 SSE 重连核验，见[修正后真实模型复验](outputs/S1-07-修正后真实模型复验.md)。 |
| A04 | 高质量 Coding 闭环 | 阶段 3 | 待验收 | `S3-01`、`S3-02`、`S3-04` 已实现并通过单测/全仓 `-race` 与前端构建；`G2R` 达 `4/4` 联合合格。桌面 UI 点击联调与 `G3` 评审复测待收口。 |
| A05 | 代码大扫除与 L1–L4 知识库 | 阶段 3 | 待验收 | `S3-03`（Markdown 原件 + 混合中文 FTS5 + 自动失效 + 全局脱敏提升 + 待办 UI）与 `S3-05`（只读大扫除）已实现并通过 `-race` 与构建。 |
| A06 | 安全阶段 0 预处理与 A/B/C 切片 | 阶段 2 / 阶段 4 | **通过** | `S2-01`、`S2-02` 与 `S4-01`、`S4-02` 均已通过签收，见[审查修正与验证](outputs/S4-审查修正与验证.md)。 |
| A07 | 并行调度与写入串行 | 阶段 2 / 阶段 4 | **通过** | `S2-03` 与 `S4-03`（ScanFlow 共享并发上限、429 熔断、断点续跑）均已通过签收，见[审查修正与验证](outputs/S4-审查修正与验证.md)。 |
| A08 | 容器五重隔离与无容器降级 | 阶段 2 | **通过** | `S2-05` 已通过无容器 `blocked` 降级与 Docker Desktop `29.3.0` 真实容器五重隔离实证（禁读遮罩、默认断网、2s 超时强杀零残留、日志 Artifact 落库），见[开发与验收](outputs/S2-05-开发与验收.md)。 |
| A09 | 对抗盲复核、补丁判据与变体循环 | 阶段 4 | **通过** | `S4-04`、`S4-05`、`S4-06` 已完成真实模型六阶段联调与签收（含异构复核下拉、PoC 覆盖拦截、`MarkUncheckedOnRevision` 与多文件审批闭环），见[审查修正与验证](outputs/S4-审查修正与验证.md)。 |
| A10 | 轻量用量熔断与崩溃恢复 | 阶段 1 / 阶段 4 | **通过** | `S1-03`、`S4-03`、`S4-06` 均已通过签收（含 `unknown` 禁重发与方案 A 人工处置、`Close()` 优雅暂停可续跑），见[审查修正与验证](outputs/S4-审查修正与验证.md)。 |
| A11 | Git 交付与三档轻量门禁 | 阶段 3 | 待验收 | `S3-05` 已通过本地裸远端三档门禁与一次性豁免集成测试（`strict` 拦截禁豁免、改 Diff 旧豁免失效、原漏洞状态不变）。 |
| A12 | 冻结报告、六组对照与独立评测 | 阶段 5 | 受阻 | `S5-01`/`S5-02`/`S5-03` 及 `cmd/yuanjian-eval` 已实现并通过验证（见[S5 开发与验收](outputs/S5-开发与验收.md)）；独立集 `eval_data/heldout/` 缺失，M01–M06 待真实数据集实测。 |

## P1 独立质量评测总表（M01–M06）

口径详见 [05-桌面界面与质量验收标准](specs/05-桌面界面与质量验收标准.md)。

| 指标 | 门槛 | C 语言组 | C++ 语言组 | Python 语言组 |
| --- | --- | --- | --- | --- |
| M01 安全结论准确率 | ≥ 90% | 待实测 | 待实测 | 待实测 |
| M02 安全误报率 | ≤ 5% | 待实测 | 待实测 | 待实测 |
| M03 证据引用准确率 | ≥ 98% | 待实测 | 待实测 | 待实测 |
| M04 Coding 六组对照与联合合格率 | 独立验收集（≥12任务/语言：4常规+8复杂）：**联合合格率 ≥G0 且 ≥90%** + 支配优势 + Token≤+35%/端到端耗时≤+40% + 保留机制证净收益 | 待实测（独立集） | 待实测（独立集） | 待实测（独立集） |
| M05 中断恢复与防重发可靠性 | 100% | 待实测（跨语言汇总） | — | — |
| M06 隔离与补丁判据实证率 | 100% | 待实测（跨语言汇总） | — | — |

> 每次登记实测结果时，必须附带候选包或提交版本、实际命令、退出码、指标分子分母、原始证据路径及验收人。
