# SPEC-001：Go 工程骨架、SQLite 单写底座与原件仓

- **状态**：`done`（已验收签收；对应 5 阶段微原子体系中的 `S1-01 + S1-02`）
- **里程碑**：M0 最小闭环 MVP（第 1 / 3 步）
- **前置依赖**：无（本机具备 Go 1.27+ 与 MinGW-w64 `gcc`，支持 `CGO_ENABLED=1`）
- **对应总规格**：[规格 04：数据模型与核心状态机](../specs/04-数据模型与核心状态机.md)

---

## 1. 最小闭环目标

初始化 Yuanjian Go 工程骨架，落地完整的 SQLite Schema（`migrations/001_init.sql`，18 张核心表 + FTS5 虚表）、**单写多读连接管理器**与 **本地内容寻址 Artifact 文件仓**。

做完本 Spec 后，运行 `go test ./...` 能在临时目录真实初始化 SQLite WAL 库、在 16 并发协程写入压测下做到零 `SQLITE_BUSY`、正确写入/校验 SHA-256 Artifact，并能离线重建 FTS5 索引。

## 2. 严格越界清单（本 Spec 绝对不做）

- 不引入 Wails v3 窗口、不建 `frontend/` 前端代码；
- 不写 `pi-runner`、不接模型、不做 HTTP 服务；
- 不写 Tree-sitter、MinGit 或 Docker 逻辑。

---

## 3. 精确文件与接口契约

### 3.1 新增目录与文件
```text
go.mod                                    # module yuanjian, go 1.27, github.com/mattn/go-sqlite3, ulid
internal/store/
├── db.go                                 # Open(dataDir), Close(), WriteTx(), ReadDB(), CheckIntegrity()
├── migrate.go                            # //go:embed migrations/*.sql，按 schema_migrations 顺序执行
├── migrations/001_init.sql               # 直接落地规格 04 的 18 张表 + knowledge_fts + 7 个索引
├── artifacts.go                          # PutArtifact / GetArtifact / VerifyArtifact (按 SHA-256 前2位分桶)
├── projects_repo.go                      # Project / Revision / Session / Task / TaskEvent 基础 CRUD
└── db_test.go                            # 并发写压测、外键约束、FTS5 检索、Artifact 防篡改校验测试
```

### 3.2 核心 Go 接口签名
```go
package store

type DB struct { /* writer *sql.DB (MaxOpen=1), reader *sql.DB (MaxOpen=8), mu sync.Mutex */ }

func Open(dataDir string) (*DB, error) // 自动建目录、校验 WAL & foreign_keys=ON、执行迁移
func (d *DB) Close() error
func (d *DB) WriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error
func (d *DB) ReadDB() *sql.DB

type ArtifactMeta struct {
    ArtifactID  string
    ProjectID   string
    Kind        string
    SHA256      string
    Bytes       int64
    StoragePath string
    Protected   bool
}
func (d *DB) PutArtifact(ctx context.Context, projectID, kind string, data []byte, protected bool) (*ArtifactMeta, error)
func (d *DB) ReadArtifact(ctx context.Context, artifactID string) ([]byte, *ArtifactMeta, error) // 读取时重算 SHA-256，不匹配返回 ErrArtifactCorrupted
```

---

## 4. 关键边界条件

1. **中文与空格路径**：`dataDir` 包含中文或空格（如 `C:\Users\张三\My Data\Yuanjian`）时，SQLite DSN 必须正确转义（`file:` URI 或标准路径处理），不得报错。
2. **重启幂等迁移**：同一 `dataDir` 连续 `Open()` 两次，迁移不得重复报错，已有数据 100% 保留。
3. **原件防静默篡改**：手工改动 `<DATA_DIR>/artifacts/...` 某个字节后，调用 `ReadArtifact` 必须返回明确错误 `ErrArtifactCorrupted`（绝不静默返回损坏内容）。
4. **外键强约束**：尝试插入不存在 `project_id` 的 `revisions` 记录必须被 SQLite `FOREIGN KEY constraint failed` 拦截。

---

## 5. 原子任务拆解

- **T1**：初始化 `go.mod`，确认本机 `CGO_ENABLED=1` + `-tags "sqlite_fts5 sqlite_json"` 编译环境正常。
- **T2**：将 [规格 04](../specs/04-数据模型与核心状态机.md) 的完整 DDL 落盘为 `internal/store/migrations/001_init.sql`，实现 `migrate.go` 版本管理表 `schema_migrations`。
- **T3**：实现 `db.go`（WAL/外键/超时 PRAGMA、写连接 `MaxOpenConns=1` + 读池 `MaxOpenConns=8`、`WriteTx`）。
- **T4**：实现 `artifacts.go`（原子写临时文件再 `os.Rename`、SHA-256 校验）与 `projects_repo.go` 基础仓储方法。
- **T5**：编写 `db_test.go` 覆盖全部边界条件与 16 并发写入压测。

---

## 6. 验收命令与通过条件（DoD）

```powershell
$env:CGO_ENABLED="1"
go test -v -race -tags "sqlite_fts5 sqlite_json" ./internal/store/...
```

**必须同时满足以下全部结果方可通过**：
- [ ] `go test` 退出码为 `0`，`-race` 零竞态告警；
- [ ] 测试实证 `PRAGMA journal_mode` 返回 `wal`、`PRAGMA foreign_keys` 返回 `1`；
- [ ] 16 协程同时各写 50 条 `task_events`（共 800 条），`SQLITE_BUSY` 次数为 `0`，事件总数严格等于 800；
- [ ] `knowledge_fts` 支持中英文关键词插入与 `MATCH` 查询；
- [ ] 篡改磁盘 Artifact 文件后 `ReadArtifact` 明确返回 `ErrArtifactCorrupted`。

---

## 7. 实施记录补充：文件布局（2026-12-18）

第 3 节列出的 `projects_repo.go` 原本装着五张表的增删改查，2026-12-18 按表拆成四个文件，接口签名与行为不变：`projects_repo.go`（各表共用的小工具 + projects）、`revisions_repo.go`、`sessions_repo.go`、`tasks_repo.go`（含 task_events）。`db.go`、`artifacts.go`、`migrate.go` 未动。详见[后端精简](../outputs/S1-后端精简.md)。
