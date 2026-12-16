# SPEC-004：Tree-sitter 静态引擎（L1 符号、调用图、活跃度与可达性）

- **状态**：`draft`（M0 通过后复核签名置为 `ready`）
- **里程碑**：M1 硬核底座
- **前置依赖**：[SPEC-003](SPEC-003.md)
- **对应总规格**：[规格 01 第 2 节](../specs/01-高质量Coding引擎与知识净化.md) · [规格 02 阶段 0](../specs/02-专业安全分析内核与审计流水线.md)

---

## 1. 最小闭环目标

接入官方 **`github.com/tree-sitter/go-tree-sitter`**（C、C++、Python 语法包），在零 LLM 消耗下完成本地确定性代码静态图构建：
- 增量解析项目允许文件（按 `file_hash` 跳过未变更文件），写入 `symbols` 与 `symbol_edges`；
- 识别外部入口点（C/C++ `main`/socket/导出符号，Python 路由装饰器/CLI/RPC）；
- 沿调用图做正向 BFS 传播，一次产出 **三项纯客观静态事实**：① 五档 `symbols.reachability (entry / reachable / unreferenced / unreachable / unknown)`（精准区分零入度、循环调用孤岛与解析受限）；② `symbols.is_deprecated`（源码废弃标记）；③ 供安全审计的 `attacker_reachable` 与 `entry_distance`。
- **红线**：任何静态可达性结论都不得单独授权删除代码。

## 2. 严格越界清单

- 不实现过程内污点分析与 Semgrep 旁路（留给 `SPEC-006` / `SPEC-009`）；
- 不修改 Coding 对话上下文构造（留给 `SPEC-007`）。

---

## 3. 精确文件与接口契约

```text
internal/analyzer/
├── parser.go            # 官方 go-tree-sitter 语言路由 (C / C++ / Python) 与 C 资源 defer Close 封装
├── symbols.go           # 函数/方法/类/结构体/路由提取 + 增量缓存判断
├── callgraph.go         # 跨文件调用边解析 (exact | heuristic) + 正向 BFS 计算五档 reachability & entry_distance
├── query_c.go           # C/C++ 入口点与符号查询
├── query_py.go          # Python 路由/入口与符号查询
└── analyzer_test.go     # 基于真实 C / C++ / Python 夹具项目验证符号、调用图、死函数与可达跳数
```

```go
func IndexRevision(ctx context.Context, db *store.DB, projectID, revisionID string) (*IndexStats, error)
func GetCallers(ctx context.Context, db *store.DB, revisionID, symbolRef string, depth int) ([]SymbolEdge, error)
func GetCallees(ctx context.Context, db *store.DB, revisionID, symbolRef string, depth int) ([]SymbolEdge, error)
```

---

## 4. 关键边界条件

1. **CGO 内存零泄漏**：每次调用 `tree_sitter.NewParser()`、`Parse()`、`NewQuery()`、`NewTreeCursor()` 必须严格 `defer Close()`，大批量解析 1000 个文件不得内存飙升。
2. **语法错误容错**：源码含局部语法错误或复杂 C++ 宏时，Tree-sitter 返回 partial tree 不得 panic，跳过残缺节点继续解析其余符号。
3. **增量性能**：修改 1 个文件重新索引 500 文件项目时，仅重新解析变更文件并增量重算受影响连通分量，耗时 < 1 秒。

---

## 5. 原子任务拆解

- **T1**：引入官方 `go-tree-sitter` 与 `c`/`cpp`/`python` 语法绑定，验证 Windows MinGW CGO 编译通过。
- **T2**：实现 C、C++、Python 符号提取与入口点规则并落盘 `symbols`。
- **T3**：实现调用表达式提取与跨文件边解析（结合 `#include`/`import`），落盘 `symbol_edges`。
- **T4**：实现正向 BFS 计算五档 `reachability`（含互相调用孤岛 `unreachable` 与动态/解析受限 `unknown`）与 `is_deprecated`，新增只读 Pi 代理工具 `get_callers`/`get_callees`/`find_symbol`。
- **T5**：使用 C、C++、Python 样本夹具完成精度与增量刷新测试。

---

## 6. 验收命令与通过条件（DoD）

```powershell
$env:CGO_ENABLED="1"
go test -v -race -tags "sqlite_fts5 sqlite_json" ./internal/analyzer/...
```
- [ ] C、C++、Python 夹具项目中，入口函数标 `entry` + `entry_distance=0`，二级被调标 `reachable` + `entry_distance=2`，静态零入度函数标 `unreferenced`，互相调用但与入口断开的孤岛（`LegacyService ⇄ LegacyHelper`）准确标 `unreachable`，动态反射/函数指针表或语法残缺处标 `unknown`，带 `@deprecated` 的函数正确置 `is_deprecated=1`；
- [ ] 修改单文件重跑 `IndexRevision`，未变更文件缓存命中率 100%；
- [ ] `go test -race` 零竞态、零崩溃退出。
