# Yuanjian 验收状态

本文件仅记录 Yuanjian 自身代码与候选安装包的真实执行与验收结果。参考仓库（`openCode/`）的源码或测试不计入本仓库验收状态。

状态取值：`待实现` · `开发中` · `待验收` · `受阻` · `需修正` · `通过`

## 原子任务签收记录（SDD 5 阶段体系）

| 任务编号 | 名称 | 对应阶段 | 当前状态 | 签收日期 / 关键实测证据 |
| --- | --- | --- | --- | --- |
| `S1-01` + `S1-02`（原 [SPEC-001](sdd/SPEC-001.md)） | Go 骨架、SQLite 18 表单写通道与 SHA-256 Artifact 仓 | 阶段 1（D01） | **通过** | 2026-12-17；环境 `go1.27.3` + MinGW GCC 15.2.0；`go.mod` 配置 `ignore openCode`；`gofmt -l internal/` 空、`go vet -tags "sqlite_fts5 sqlite_json" ./...` 退出码 `0`、`go test -count=1 -race -tags "sqlite_fts5 sqlite_json" ./...` 退出码 `0`（`3.906s`，20 项用例全绿，含 16×50=800 并发写 `SQLITE_BUSY=0` 及 `busy_timeout=0` 对照、DDL 与规格 04 逐字 100% 匹配、1 字节篡改/路径穿越拦截、FTS5 中英文重建）。非阻塞备注：`unicode61` 连续中文不分词留待 `S3-03` 评估 |
| `S1-03`（[S1-03](sdd/S1-03.md)） | Windows DPAPI 密钥托管与本机回环 `ModelProxy` 轻量账本 | 阶段 1（D01） | **通过** | 2026-12-17；经一轮低熵精简自审（生产 764 行：DPAPI 214 + ledger 145 + proxy 405；测试 624 行）；`gofmt -l internal/` 空、`go vet -tags "sqlite_fts5 sqlite_json" ./...` 退出码 `0`、`go test -count=1 -race -tags "sqlite_fts5 sqlite_json" ./...` 退出码 `0`（`secrets` 1.838s、`modelproxy` 4.779s、`store` 2.992s）；实证 DPAPI 无明文落盘与损坏 fail-closed、OpenAI/Anthropic SSE 实时透传与强类型 usage 解析、MaxSteps 并发原子 429 熔断、MaxCost/MaxDuration 熔断、上游断连记 `unknown` 零重发、发前失败记 `released`、`RecoverUnknownCalls` 幂等恢复与密钥零泄漏。注：本项为协议与故障层，真实模型端到端验收由 `S1-05` 承担 |
| `S1-04`（[S1-04](sdd/S1-04.md)） | `pi-runner` 薄壳（Pi SDK 1.10.0、禁用内置工具与 JSONL 桥接） | 阶段 1（D01） | **待验收** | 2026-12-17；工作区未提交版本（基于 `f5f0c38`，`pi-runner/` 新增未跟踪）；Node `v22.23.2`、npm `11.7.0`。实际命令与退出码：`npm ci` 退出码 `0`（123 packages）；`npm run build` 退出码 `0` 产出 `dist/index.js`；`npm test` 退出码 `0`（7/7 通过，`11246ms`）。低熵自审后规模：生产 964 行（`protocol.ts` 264 + `bridge-tools.ts` 129 + `index.ts` 571），自测夹具 1797 行；临时探针已清理。实证：首帧 `ready` 含 `sdk_version:"1.10.0"` 且 stdout 零杂音；模型请求工具集严格等于 `allowed_tools`（内置工具零泄漏）；Anthropic 与 OpenAI 两种协议路径、`yj-placeholder` 占位凭据且环境变量中的伪真实 Key 不泄漏；`tool_call → tool_result` 往返及 `pi_session_file` 恢复；`shutdown` 与 `stdin` EOF 均在 ~12ms 内退出码 `0`（推流中 EOF 14ms）；畸形 JSON 与 >4 MiB 行返回 `INVALID_JSON`/`FRAME_TOO_LARGE` 且进程存活；`cancel` 中止在途模型请求并输出 `stop_reason:"cancelled"`；额外实证 `max_turns=1` 仅 1 次模型请求并返回 `max_turns`、HTTP 429 返回 `MODEL_HTTP_429` 且关闭自动重试。缺项：Go `piworker`、真实模型端到端与跨模块验收留给 `S1-05`；本项未修改任何 Go 代码。验收人：待独立验收 |
| `S1-05` ~ `S1-07` | PiWorker（含真实模型验收）、工作区/SSE、Wails 双模式壳 | 阶段 1（D01） | 待实现 | — |

## P1 功能验收总表（A01–A12）

| 编号 | 验收项 | 对应阶段 | 当前状态 | 证据位置 |
| --- | --- | --- | --- | --- |
| A01 | 安装、启动与退出（含本地 SQLite 底座） | 阶段 1 / 阶段 5 | 开发中 | `S1-01/S1-02`（SQLite/Artifact/单写底座）已通过；待桌面壳与安装包验收 |
| A02 | 工作区、影子基线与禁读保护 | 阶段 1 / 阶段 2 | 待实现 | — |
| A03 | 双模式独立会话与 Pi 接管 | 阶段 1 | 待实现 | — |
| A04 | 高质量 Coding 闭环 | 阶段 3 | 待实现 | — |
| A05 | 代码大扫除与 L1–L4 知识库 | 阶段 3 | 待实现 | — |
| A06 | 安全阶段 0 预处理与 A/B/C 切片 | 阶段 2 / 阶段 4 | 待实现 | — |
| A07 | 并行调度与写入串行 | 阶段 2 / 阶段 4 | 待实现 | — |
| A08 | 容器五重隔离与无容器降级 | 阶段 2 | 待实现 | — |
| A09 | 对抗盲复核、补丁判据与变体循环 | 阶段 4 | 待实现 | — |
| A10 | 轻量用量熔断与崩溃恢复 | 阶段 1 / 阶段 4 | 开发中 | `S1-03`（回环 `ModelProxy` 429 熔断、断连转 `unknown` 与 `RecoverUnknownCalls`）已通过；待 `S1-05` 真实模型联调与阶段 4 断点恢复 |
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
