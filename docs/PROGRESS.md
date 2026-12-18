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
| `S1-06`（[S1-06](sdd/S1-06.md)） | 工作区路径约束、Go 应用服务及回环 SSE | 阶段 1（D01） | **需修正** | 2026-12-17，独立验收 `13da6bc` + 工作区变更。全仓 `-race` 60 项顶层测试通过；独立后端测试连续通过 3 次，实证双模式历史隔离、SSE 断开重连不新增任务或模型调用。代码审查发现已登记项目的实际根目录可被重新解释为其他目录，权限边界待修正。详见 [S1-06 独立验收](outputs/S1-06-独立验收.md)。 |
| `S1-07` | Wails 双模式界面 | 阶段 1（D01） | 待实现 | — |

## P1 功能验收总表（A01–A12）

| 编号 | 验收项 | 对应阶段 | 当前状态 | 证据位置 |
| --- | --- | --- | --- | --- |
| A01 | 安装、启动与退出（含本地 SQLite 底座） | 阶段 1 / 阶段 5 | 开发中 | `S1-01/S1-02`（SQLite/Artifact/单写底座）已通过；待桌面壳与安装包验收 |
| A02 | 工作区、影子基线与禁读保护 | 阶段 1 / 阶段 2 | 开发中 | `S1-06` 的路径用例通过，已登记根目录的授权边界需修正；影子基线由阶段 2 验收 |
| A03 | 双模式独立会话与 Pi 接管 | 阶段 1 | 开发中 | `S1-04`、`S1-05` 已通过；`S1-06` 已独立复验会话隔离和事件续传，待 `S1-07` 双模式界面 |
| A04 | 高质量 Coding 闭环 | 阶段 3 | 待实现 | — |
| A05 | 代码大扫除与 L1–L4 知识库 | 阶段 3 | 待实现 | — |
| A06 | 安全阶段 0 预处理与 A/B/C 切片 | 阶段 2 / 阶段 4 | 待实现 | — |
| A07 | 并行调度与写入串行 | 阶段 2 / 阶段 4 | 待实现 | — |
| A08 | 容器五重隔离与无容器降级 | 阶段 2 | 待实现 | — |
| A09 | 对抗盲复核、补丁判据与变体循环 | 阶段 4 | 待实现 | — |
| A10 | 轻量用量熔断与崩溃恢复 | 阶段 1 / 阶段 4 | 开发中 | `S1-03` 已通过；`S1-05` 的两次真实模型调用均结算为 `settled`，待阶段 4 断点恢复 |
| A11 | Git 交付与三档轻量门禁 | 阶段 3 | 待实现 | — |
| A12 | 冻结报告、六组对照与独立评测 | 阶段 5 | 待实现 | — |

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
