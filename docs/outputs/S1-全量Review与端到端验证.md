# 阶段 1 全量 Review 与端到端验证

- 日期：2026-12-18。执行：ZCode。范围：阶段 1（`S1-01`–`S1-07`）的全部代码——Go 7 个包与桌面入口、`pi-runner`、前端。
- 版本：`9b087dc` + 本次工作区变更。本次构建的 `bin/yuanjian.exe`、验收构建与 `pi-runner/dist/index.js` 的 SHA-256 见 `.workbuddy/s1-07-acceptance/version.txt`。
- 环境：Windows 11 x64（10.0.26100）、Go `1.27.3`、`CGO_ENABLED=1`、MinGW GCC `15.2.0`、Node `22.23.2`、npm `11.7.0`、Wails `v3.1.0`、WebView2 Runtime、staticcheck `v0.8.2`、govulncheck `v1.11.0`。

## 结论

1. **主路径是稳的。** 路径防逃逸、密钥零泄漏、SQLite 单写通道、熔断与“崩溃后不重发”这些红线，逐个文件读下来没有发现问题，相应的测试也都实在。
2. **短板集中在异常路径没有闭环。** 三类问题最要紧：进程被强行结束后的恢复逻辑写了、测了，但从没接到启动流程里；事件流闪断一次，界面就永久卡在“正在回答…”；工具失败的文本可能让模型那一侧的工具调用永远等不到结果。这类问题在正常操作的验收里看不出来，所以之前 44 项全过也没暴露。
3. 共确认并修正 16 个问题（下表），全部补了持久测试或写进了桌面端验收。
4. **端到端：** Go 全量回归全绿；桌面端在最终产物上 56 项里通过 55 项、失败 0、跳过 1。
5. **没完成的一件事：真实云端模型的两项验证被供应商额度拦住。** 模型接口返回 HTTP 429（“已达到 5 小时的使用上限”，额度在 2026-12-19 02:39 重置）。这不是代码问题，但意味着 `S1-07` 验收条件里的“真实云端模型”一项仍然没有实测，额度重置后需要重跑（命令见第 5 节）。

## 1. 怎么做的

- 五路并行审查，每个文件逐行读完：存储与密钥、模型代理与进程管理、工作区与应用层与入口、`pi-runner`、前端。审查人只读不改，结论由主审逐条对照源码核实后再动手。
- 主审另做了三件事：跨层契约核对（Go、`pi-runner`、前端三边的事件名、失败码、参数解析是否对得上）；静态分析（`staticcheck`）与依赖漏洞扫描（`govulncheck`）；对可疑的库行为写小实验求证（例如 Go 1.27 的 JSON v2 对非法 UTF-8、未知字段的实际处理）。
- 修正之后做了一轮简化自审，再在最终产物上重跑全部检查与桌面端验收。

## 2. 发现与处理

严重度口径：高 = 会让用户卡住、数据或钱出问题；中 = 特定条件下出错；低 = 质量、可维护性、测试缺口。

### 2.1 已修正

| 编号 | 严重度 | 位置 | 问题 | 修正 | 验证 |
| --- | --- | --- | --- | --- | --- |
| R01 | 高 | `internal/modelproxy/ledger.go`、`cmd/yuanjian/main.go` | “崩溃后未知调用恢复”有实现有测试，但生产代码从不调用。进程被强杀后，账本里的 `sending` 永久残留，还会一直占用步数预算 | 挪到代理构造函数里，启动时自动执行 | 单测“New 在构造时就把遗留的 sending 记为 unknown”；桌面 K3 |
| R02 | 高 | `internal/app/chat_service.go`、`cmd/yuanjian/main.go` | 崩溃后在途提问永远停在“进行中”：界面一直当它在回答，事件流不结束，新提问被“还有进行中的提问”挡住，重启也恢复不了 | 新增 `RecoverInterrupted`，启动时把对话任务收尾为已取消并写明原因 | 单测 `TestRecoverInterrupted`；桌面 K3–K5 |
| R03 | 高 | `frontend/src/stores/useWorkspaceStore.ts` | 回答进行中事件流闪断一次，界面永久停在“正在回答…”：没有续读，停止按钮消失，只能刷新或换项目 | 抽出 `lib/follow.ts`：先确认任务是否仍在进行，再按 1 秒到 5 秒退避续读，4 分钟仍连不上才放弃并报错 | 单测 6 项；桌面 N1–N3 |
| R04 | 高 | `internal/piworker/worker.go` | 工具失败的错误文本没有清洗非法 UTF-8，而 JSON v2 拒绝编码：这一帧发不出去且错误被吞，模型那一侧的工具调用永远等不到结果，整轮挂到两分钟超时 | 统一清洗并截断 | 单测“工具失败”子项 |
| R05 | 中 | `internal/piworker/worker.go` | 发给 runner 的帧没有大小上限：超过 4 MiB 会被整行丢弃并回一个不带轮次号的错误，那一轮再也对不上 | 超限在本地拒发并报错 | 单测 `TestPrompt_OversizedFrameIsRefusedLocally` |
| R06 | 中 | `internal/piworker/worker.go` | runner 活着却不再读输入时，管道写会永远阻塞，并连带卡住取消与关闭，只能靠外部强杀 | 每次写入带 10 秒看门狗，到点终止进程 | 单测 `TestWorker_StuckStdinWriteTerminatesRunner` |
| R07 | 中 | `internal/app/chat_service.go` | 轮数上限给 runner 7、给代理 6：预算用完时第 7 次调用被代理按限流拒掉，本该是“部分完成”的结果变成了失败 | 两边对齐为同一个数 | 单测 `TestChatStepBudgetEndsAsPartial` |
| R08 | 中 | `cmd/yuanjian` | 没有单实例保证：双开时两个进程互相覆盖密钥库和会话文件，先保存的密钥会静默丢失 | 按数据目录命名的系统互斥量；第二个实例说明后以 0 退出 | 单测 `TestLockInstanceAllowsOneProcessPerDataDir`；桌面 M1–M3 |
| R09 | 中 | `internal/modelproxy/proxy.go` | 上游请求没有响应头超时；请求体、非流式响应体、SSE 单行都没有大小上限 | 响应头 90 秒超时；64 MiB 与 16 MiB 上限 | 单测 `TestProxy_OversizedUpstreamLineIsCutOff` |
| R10 | 中 | `internal/app/chat_service.go`、`internal/workspace/scanner.go` | 工具拒绝原因靠错误文字匹配：读目录拿到的是笼统的“工作区不可用”，界面靠英文子串猜原因 | 一张表同时给出“发给模型的稳定文字”和“给界面的稳定代码”；新增“不是文件” | 单测里的拒绝断言；桌面 F4 |
| R11 | 中 | `pi-runner/src/index.ts` | HTTP 429 靠在错误文案里找 “rate limit” 判定。测试能过只是因为假上游的响应体里写了这个词：503 说 rate limit 会被误报，429 换个措辞会漏报 | 按状态码识别 | `pi-runner` 测试第 8 项（429、503、不带措辞的 429、OpenAI 协议下的 429） |
| R12 | 低 | `frontend/src` | 已结束的一轮里没等到结果的读取显示成“已读 0 B”，看起来像成功；结束原因直接露内部词（`max_turns`）；发送被拒的原因是英文；供应商名带首尾空格就对不上密钥；换项目后文件树的折叠与筛选状态被带过去 | 新增“未返回结果”状态、中文映射表、保存前去空格、文件树按项目重建 | 前端单测；桌面 F4、K4 |
| R13 | 低 | `pi-runner` | 三个已实现的边界没有测试：未知帧类型、工具调用挂起时取消、CRLF 行尾。SDK 版本号在常量、依赖、测试三处各写一遍 | 补测试；测试改为对照实际安装的版本 | `pi-runner` 测试 |
| R14 | 低 | `cmd/yuanjian/main.go` | 日志只追加、无上限 | 启动时超过 8 MiB 轮转为 `.log.1` | 单测 `TestRotateLog` |
| R15 | 低 | `internal/secrets/dpapi_windows.go` | DPAPI 输出缓冲释放前没有擦除；注释把附加熵说成“防他程序解密”，高估了这道防线 | 释放前清零；注释如实 | `internal/secrets` 测试 |
| R16 | 低 | 测试与工具 | `staticcheck` 报两个未使用函数；真实模型的配置读取只存在于 `piworker` 的测试文件里，别的包用不了 | 删除；抽成共用的 `internal/realmodel` | `staticcheck` 输出为空 |

### 2.2 核实后不成立或已归并的审查意见

- “启动超时分支丢了回收错误”：不成立。代码里已经用 `errors.Join` 把回收错误并进了返回值。
- “取消时 `send` 仍可能阻塞”：属实，但它和 R06 是同一个缺口，已并入 R06；修正后最坏情况从“无限等”变成“10 秒”。

### 2.3 已知但本次没有处理

这些都是审查中看到、评估后决定不在这一轮动的问题，记在这里免得丢失：

| 位置 | 问题 | 为什么先不动 |
| --- | --- | --- |
| `internal/store/artifacts.go` | 写入原件没有大小上限；核验时整份读进内存 | 阶段 1 的数据量很小，属于规模上来后的性能问题，随大扫除一并处理 |
| `internal/store/projects_repo.go` | 几个列表查询没有条数上限；`ListHistory` 是 1+N 次查询（最多 51 条） | 本机 SQLite 下耗时可忽略 |
| `internal/store/artifacts.go`、`internal/secrets` | 写临时文件与改名之间崩溃会留下 `.tmp-*` | 只是磁盘垃圾，没有安全问题；等清理机制落地时一起收 |
| `internal/workspace/scanner.go` | 先解析路径再打开文件，中间有理论上的替换窗口 | 需要同权限的本地进程精确竞速，而它本来就能直接读文件 |
| `internal/workspace/git.go` | `.git` 指针文件可以把读取引到根目录之外 | 链接工作树必须如此；输出已严格白名单化，只用于界面展示 |
| `internal/modelproxy/proxy.go` | 成本估算没算 Anthropic 的缓存写入；并发在途调用可能短暂越过成本上限 | 桌面端目前没有启用成本上限（只靠步数） |
| `internal/app/chat_service.go` | 收尾那一次写库失败时只记日志，任务停在“进行中”直到下次启动被收尾 | 只剩磁盘错误或库损坏这类重试也救不了的原因 |
| `frontend/src/App.tsx` | 关窗瞬间的草稿保存是尽力而为 | 关窗时 IPC 不保证送达；400 毫秒防抖之外的窗口极小 |
| `cmd/yuanjian/instance_windows.go` | 单实例互斥量按登录会话命名：同一用户在两个 Windows 会话里同时打开同一份数据不在保护范围内 | 改成全局命名会让别的低权限账户有机会抢占这个名字、让应用起不来；这种用法极少见 |
| 工具链 | `govulncheck` 报 6 个 Go 1.27.3 标准库漏洞，1.27.5 已修复 | 升级工具链是需要你来定的事，见第 5 节 |

## 3. 端到端测试

### 3.1 Go 全量回归

最终代码上的结果：

| 命令 | 退出码 | 观察结果 |
| --- | --- | --- |
| `gofmt -l cmd internal` | `0` | 输出为空 |
| `go vet -tags "sqlite_fts5 sqlite_json" ./...` | `0` | 无诊断输出 |
| `go vet -tags "real_llm sqlite_fts5 sqlite_json" ./...` | `0` | 无诊断输出 |
| `go vet -tags "acceptance sqlite_fts5 sqlite_json" ./...` | `0` | 无诊断输出 |
| `go test -count=1 -race -tags "sqlite_fts5 sqlite_json" ./...` | `0` | 8 个包通过（78 项顶层测试），无数据竞争报告 |
| `go test -count=1 -race -tags "real_llm sqlite_fts5 sqlite_json" -skip TestRealModel ./...` | `0` | 同上，确认真实模型标签下的测试文件不影响其余测试 |
| `go run honnef.co/go/tools/cmd/staticcheck@latest -tags "real_llm sqlite_fts5 sqlite_json" ./...` | `0` | 输出为空（修正前有 2 条未使用函数） |
| `Push-Location frontend; npm test; npm run build; Pop-Location` | `0` | 25 项测试通过；构建成功 |
| `Push-Location pi-runner; npm test; Pop-Location` | `0` | 10 项测试通过 |

这一轮新增或加强的持久测试：进程管理 4 项（工具失败含非法字节、超限帧本地拒发、runner 吐出超限帧、输入卡住看门狗）；模型代理 2 项（启动恢复、超长 SSE 行）；应用层 4 项（崩溃恢复、步数预算、同一会话并发提问被拒、带在途提问关闭），并把三处重复的测试环境搭建抽成了 `newChatRig`；入口 2 项（单实例、日志轮转）；前端续读策略 6 项、文案映射 3 项、未返回结果的读取 1 项；`pi-runner` 2 项（按状态码识别 429、工具挂起时取消）。

### 3.2 真实云端模型：未完成

两个签收测试都跑了，都停在供应商的额度限制上，没有到达工具调用那一步：

- `go test -tags "real_llm sqlite_fts5 sqlite_json" -run TestRealModel ./internal/piworker/ ./internal/app/`
- 模型接口返回 HTTP 429：`{"code":"1308","message":"已达到 5 小时的使用上限。您的限额将在 2026-12-19 02:39:22 重置。"}}`（智谱 `glm-5.3-flash`）。

这一跑也不是白跑，有两条实证：真实的 429 被正确识别为 `MODEL_HTTP_429`，任务落为失败并带稳定的错误码；账本把它记为一次已结算的零用量调用，占用一次步数预算，和设计一致。新写的应用层真实模型测试（`internal/app/chat_real_llm_test.go`）走的是桌面界面用的同一条路径，报错信息可读，等额度恢复即可直接重跑。

### 3.3 桌面端验收

驱动真实窗口，在最终产物上跑。原来的 44 项全部保留，新增三个场景和一个默认不启用的真实模型步骤：

| 场景 | 实测结果 |
| --- | --- |
| K 进程被强行结束后的恢复 | 在途回答时只结束主进程：没有残留的 pi-runner；崩溃现场提问停在“进行中”、在途的模型调用停在“发送中”。重启后在途调用记为未知（上游请求数不变，没有重发），被打断的提问收尾为已取消；界面显示“应用上次退出时这个问题还没答完”并保留了已输出的部分；同一个会话接着提问并正常完成 |
| M 同一份数据不能双开 | 第二个实例弹出说明、以 `0` 退出、没有被记成启动失败；第一个实例不受影响 |
| N 回答进行中事件流闪断一次 | 在页面的网络层注入故障：回答进行中，第一个事件流连接读到第一段数据后被切断。界面提示“事件流中断，正在重新连接…”，随后自己接上，回答以“已完成”收尾；续读后的回答与阅档记录完整，没有丢字也没有重复；上游请求数恰好是正常一轮的 3 次，事后没有留下错误提示 |
| R 真实云端模型走桌面界面 | 默认不启用（会产生真实调用）。启用后实测：设置页能配下真实供应商的协议、HTTPS 基址与模型，密钥保存后只在系统加密的密钥库里；模型接口返回 429，这一轮在界面上显示为“失败：模型供应商限流（HTTP 429）”。R2–R4（读文件、拒绝 `.env`、调用结算）因额度用尽没有通过，待额度恢复后重跑 |

最终一轮：56 项，通过 55，失败 0，跳过 1（R）。

## 4. 修正过程中被测试拦下的错误

产品代码两处：

- 前端：把“已取消”的结束原因写死成 `cancelled`，盖掉了实际记录的原因。新加的单测直接失败，改成读实际记录的值。
- `pi-runner`：429 改成按状态码识别后，真正的 429 反而没被认出来——这才暴露出原来的正则匹配的是假上游响应体里的措辞。读了 SDK 源码才找到两种协议下各自固定的写法。

验收脚本自己三处（只影响证据准不准，不涉及产品代码；都在最终一轮之前改掉，上面的结果对应脚本的最终版本）：

- 脚本化模型拿整个请求体找 `SLOW` 关键词，而会话历史里带着以前的提问，于是之后的每一轮都被当成“慢回答”，凭空多等 20 秒、多出一句无关的话。
- 核对“阅档记录”时取的是第一轮的记录，而不是刚问的那一轮。真实模型那一轮里它造成过一次假通过（R3），已作废，并给这条断言加上了“这一轮必须已完成”的前提。
- 上一步停在设置页时编码面板是隐藏的，脚本把“已有几轮”数成了 0。

教训是同一条：**断言要对准刚才那个对象**。取错对象时断言要么假通过，要么无故失败，两种都不会有报错提示。

## 5. 命令和证据

| 命令 | 退出码 | 说明 |
| --- | --- | --- |
| `go run github.com/go-task/task/v3/cmd/task@latest build` | `0` | 生成绑定、前端构建、`go build`，产出 `bin/yuanjian.exe` |
| `go build -tags "production sqlite_fts5 sqlite_json acceptance" … -o bin/yuanjian-acceptance.exe ./cmd/yuanjian` | `0` | 验收构建 |
| `node .workbuddy/s1-07-acceptance/drive.mjs` | `0` | 56 项：通过 55，失败 0，跳过 1 |
| `YUANJIAN_ACCEPT_REAL=1 node .workbuddy/s1-07-acceptance/drive.mjs` | `1` | 60 项：通过 57，失败 3。失败的 3 项（R2–R4）全部因为供应商额度用尽，属于预期；**需要在额度恢复之后重跑** |

真实云端模型的两条重跑命令（额度恢复后）：

```powershell
$env:CGO_ENABLED="1"
go test -count=1 -race -tags "real_llm sqlite_fts5 sqlite_json" -run TestRealModel -v ./internal/piworker/ ./internal/app/
$env:YUANJIAN_ACCEPT_REAL="1"; node .workbuddy/s1-07-acceptance/drive.mjs; Remove-Item Env:YUANJIAN_ACCEPT_REAL
```

原始证据位于仓库的 Git 忽略目录：

- `.workbuddy/s1-review/`：`static.log`（`staticcheck` 与 `govulncheck` 原始输出）、`final-checks.log`（最终代码的全部检查输出）、`task-build-final.log`。
- `.workbuddy/s1-07-acceptance/`：`drive.mjs` 与 `upstream.mjs`（验收脚本与脚本化模型，本次新增 K、M、N、R 四个步骤）、`final-drive.log` 与 `results.json`（最终一轮，R 未启用）、`real-attempt-drive.log` 与 `results-real-attempt.json`（启用 R 的那一轮）、`shots/`（截图，来自启用 R 的那一轮）、`version.txt`（产物哈希）。带 `run1`、`run2`、`run3` 后缀的日志是脚本校正过程中的中间轮次，不作为证据。

## 6. 缺项与遗留

- **真实云端模型未验证**（供应商额度，见 3.2）。这是 `S1-07` 验收条件里唯一还没有实测的一条。→ 已于 2026-12-19 重跑通过，见[真实模型验收](S1-07-真实模型验收.md)。
- `pi-runner` 启动偶发超时的原因仍未定位（见 [S1-07 开发验证](S1-07-开发验证.md)）。本轮 9 次完整验收里没有再出现。→ 2026-12-19 再次出现并取得对照数据，见同一份[真实模型验收](S1-07-真实模型验收.md)。
- Go 标准库漏洞：`govulncheck` 命中 6 个（`GO-2026-7052`、`7051`、`7049`、`7038`、`7037`、`6859`），全部在 Go 1.27.3 自带的标准库里，`go1.27.5` 已修复；第三方依赖没有命中。实际暴露面很小（监听的都是带令牌的本机回环端口），建议把工具链升到 1.27.5 或更高。→ 2026-12-19 决定暂不升级，作为已知风险保留。
- 系统目录选择框仍未由脚本验证；可执行文件还没有应用图标（`S5-03`）。
