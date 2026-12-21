package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/oklog/ulid/v2"
)

// ---------- 测试辅助 ----------

// newTestDB 在一个带中文和空格的临时目录里打开真实数据库。
func newTestDB(t *testing.T) *DB {
	t.Helper()
	return openTestDB(t, filepath.Join(t.TempDir(), "张三 My Data", "元鉴"))
}

// openTestDB 打开真实数据库并登记关闭。关闭会先于 TempDir 的清理执行（t.Cleanup 后进先出），
// 否则 Windows 上残留的文件句柄会让临时目录删不掉。
func openTestDB(t *testing.T, dataDir string) *DB {
	t.Helper()
	d, err := Open(dataDir)
	if err != nil {
		t.Fatalf("Open(%q): %v", dataDir, err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return d
}

// openTestDBNoWait 以 busy_timeout=0 打开：任何锁冲突都会立刻报错，不会被超时重试掩盖。
func openTestDBNoWait(t *testing.T) *DB {
	t.Helper()
	d, err := open(filepath.Join(t.TempDir(), "no-wait"), 0)
	if err != nil {
		t.Fatalf("open(busy_timeout=0): %v", err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	if got := pragmaInt(t, d.writer, "busy_timeout"); got != 0 {
		t.Fatalf("对照实验的前提不成立：busy_timeout = %d，想要 0", got)
	}
	return d
}

func mustWrite(t *testing.T, d *DB, fn func(tx *sql.Tx) error) {
	t.Helper()
	if err := d.WriteTx(context.Background(), fn); err != nil {
		t.Fatalf("WriteTx: %v", err)
	}
}

func countRows(t *testing.T, db *sql.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

func pragmaInt(t *testing.T, db *sql.DB, name string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), "PRAGMA "+name).Scan(&n); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return n
}

// countFiles 递归统计 dir 下的文件个数（不含目录）。
func countFiles(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if !entry.IsDir() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历 %s: %v", dir, err)
	}
	return n
}

// schemaObjects 返回库里全部具名对象（type:name），用来比较重启前后的结构。
func schemaObjects(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT type || ':' || name FROM sqlite_master
		WHERE name NOT LIKE 'sqlite_%' ORDER BY 1`)
	if err != nil {
		t.Fatalf("read sqlite_master: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan sqlite_master: %v", err)
		}
		out = append(out, s)
	}
	return out
}

// seedChain 建好 project → revision → task 这条外键链，很多测试都要用。
func seedChain(t *testing.T, d *DB) (p *Project, r *Revision, task *Task) {
	t.Helper()
	ctx := context.Background()
	p = &Project{RootPath: `C:\工作区\demo`, Name: "demo"}
	mustWrite(t, d, func(tx *sql.Tx) error {
		if err := d.CreateProject(ctx, tx, p); err != nil {
			return err
		}
		r = &Revision{ProjectID: p.ProjectID, ManifestHash: digestSHA256([]byte("manifest")), ManifestArtID: newID()}
		if err := d.CreateRevision(ctx, tx, r); err != nil {
			return err
		}
		task = &Task{ProjectID: p.ProjectID, RevisionID: r.RevisionID, Kind: "coding_edit"}
		return d.CreateTask(ctx, tx, task)
	})
	return p, r, task
}

// insertProjectRow 用裸 SQL 插一行 projects，供需要绕过仓储方法的测试使用。
func insertProjectRow(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO projects (project_id, root_path, name, created_at, updated_at)
		VALUES (?, ?, ?, 1, 1)`, id, `C:\`+id, id)
	return err
}

func strp(s string) *string { return &s }

// ---------- Open：连接配置 ----------

// DoD：PRAGMA journal_mode 返回 wal、PRAGMA foreign_keys 返回 1。
// 额外要求：读池的每一个物理连接都带着外键设置，而不只是第一个。
func TestOpen_WALAndForeignKeys_AreReallyApplied(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	for _, c := range []struct {
		name string
		db   *sql.DB
	}{{"writer", d.writer}, {"reader", d.reader}} {
		var journalMode string
		if err := c.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
			t.Fatalf("%s: journal_mode: %v", c.name, err)
		}
		fk := pragmaInt(t, c.db, "foreign_keys")
		busy := pragmaInt(t, c.db, "busy_timeout")
		t.Logf("%s: journal_mode=%s  foreign_keys=%d  busy_timeout=%d", c.name, journalMode, fk, busy)
		if !strings.EqualFold(journalMode, "wal") {
			t.Errorf("%s: journal_mode = %q, want wal", c.name, journalMode)
		}
		if fk != 1 {
			t.Errorf("%s: foreign_keys = %d, want 1", c.name, fk)
		}
		if busy != defaultBusyTimeoutMs {
			t.Errorf("%s: busy_timeout = %d, want %d", c.name, busy, defaultBusyTimeoutMs)
		}
	}
	if got := pragmaInt(t, d.writer, "synchronous"); got != 1 {
		t.Errorf("writer: synchronous = %d, want 1 (NORMAL)", got)
	}

	// 同时占住读池的全部 8 个连接逐个检查：连接池的每个连接都应带着外键设置。
	conns := make([]*sql.Conn, 0, readerMaxOpen)
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	for i := 0; i < readerMaxOpen; i++ {
		c, err := d.reader.Conn(ctx)
		if err != nil {
			t.Fatalf("reader.Conn #%d: %v", i, err)
		}
		conns = append(conns, c)
	}
	for i, c := range conns {
		var fk int
		if err := c.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
			t.Fatalf("reader conn #%d: %v", i, err)
		}
		if fk != 1 {
			t.Errorf("reader conn #%d: foreign_keys = %d, want 1", i, fk)
		}
	}
	if n := d.reader.Stats().OpenConnections; n != readerMaxOpen {
		t.Errorf("reader open connections = %d, want %d", n, readerMaxOpen)
	}
	t.Logf("读池 %d 个连接逐个检查：foreign_keys 全部为 1", len(conns))

	// 连接池上限与 Spec 一致。
	if got := d.writer.Stats().MaxOpenConnections; got != writerMaxOpen {
		t.Errorf("writer MaxOpenConnections = %d, want %d", got, writerMaxOpen)
	}
	if got := d.reader.Stats().MaxOpenConnections; got != readerMaxOpen {
		t.Errorf("reader MaxOpenConnections = %d, want %d", got, readerMaxOpen)
	}

	// 文件层面：WAL 模式打开期间伴随 -wal 文件，artifacts 目录已建好。
	dbPath := filepath.Join(d.dataDir, dbFileName)
	for _, p := range []string{dbPath, dbPath + "-wal", d.artifactDir} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s 不存在: %v", p, err)
		}
	}
}

// 边界条件 1：dataDir 含中文、空格以及 % # & ( ) 等 URI 保留字符时也必须正常工作。
func TestOpen_PathWithChineseAndSpecialChars(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "张三 My Data", "100% 完成 #1 & (元鉴)", "Yuanjian 数据库")
	d := openTestDB(t, dataDir)
	ctx := context.Background()
	t.Logf("dataDir = %s", dataDir)
	t.Logf("reader DSN = %s", readerDSN(filepath.Join(d.dataDir, dbFileName), defaultBusyTimeoutMs))

	p, _, task := seedChain(t, d)                             // 写通道 + 外键链
	if _, err := d.GetProject(ctx, p.ProjectID); err != nil { // 读通道（只读 URI）
		t.Fatalf("读池读回项目: %v", err)
	}
	meta, err := d.PutArtifact(ctx, p.ProjectID, "log", []byte("路径里有特殊字符"), false)
	if err != nil {
		t.Fatalf("PutArtifact: %v", err)
	}
	if _, _, err := d.ReadArtifact(ctx, meta.ArtifactID); err != nil {
		t.Fatalf("ReadArtifact: %v", err)
	}
	if task.TaskID == "" {
		t.Fatal("task 没有建出来")
	}
}

func TestOpen_RejectsInvalidDataDir(t *testing.T) {
	for _, dir := range []string{"", "   "} {
		if _, err := Open(dir); err == nil {
			t.Errorf("Open(%q) 应当报错", dir)
		}
	}
	// dataDir 位置上是一个普通文件：报错，且不能留下半开的句柄
	//（TempDir 清理若因句柄占用而失败，本测试会跟着失败）。
	notDir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(notDir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(notDir); err == nil {
		t.Errorf("Open(普通文件) 应当报错")
	}
}

// 边界条件 2：同一 dataDir 连续 Open，迁移不重复执行，已有数据 100% 保留。
func TestOpen_ReopenIsIdempotent(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "reopen")
	ctx := context.Background()

	d := openTestDB(t, dataDir)
	p, r, task := seedChain(t, d)
	const eventCount = 3
	mustWrite(t, d, func(tx *sql.Tx) error {
		for seq := 1; seq <= eventCount; seq++ {
			ev := &TaskEvent{TaskID: task.TaskID, Seq: int64(seq), Kind: "progress", PayloadJSON: json.RawMessage(`{"n":1}`)}
			if err := d.AppendTaskEvent(ctx, tx, ev); err != nil {
				return err
			}
		}
		return nil
	})
	wantArtifact := []byte("重启后必须还在的原件")
	meta, err := d.PutArtifact(ctx, p.ProjectID, "report_manifest", wantArtifact, true)
	if err != nil {
		t.Fatal(err)
	}
	before := schemaObjects(t, d.ReadDB())

	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// 最后一个连接关闭后，SQLite 会把 WAL 合并回主库并清掉伴生文件；
	// 否则用户只拷走 yuanjian.db 就会丢数据。
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(filepath.Join(dataDir, dbFileName+suffix)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("关闭后仍残留 %s 文件", suffix)
		}
	}

	// 第二次 Open：迁移必须是空操作，数据一个不少。
	d2 := openTestDB(t, dataDir)
	if after := schemaObjects(t, d2.ReadDB()); !reflect.DeepEqual(after, before) {
		t.Errorf("重开前后结构不一致\n 前: %v\n 后: %v", before, after)
	}
	var versions []int64
	rows, err := d2.ReadDB().QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		versions = append(versions, v)
	}
	rows.Close()
	if !reflect.DeepEqual(versions, []int64{1, 2, 3, 4}) {
		t.Errorf("schema_migrations = %v, want [1 2 3 4]", versions)
	}
	gotProject, err := d2.GetProject(ctx, p.ProjectID)
	if err != nil || !reflect.DeepEqual(gotProject, p) {
		t.Errorf("项目未保留: %+v, err=%v", gotProject, err)
	}
	gotRevision, err := d2.GetRevision(ctx, r.RevisionID)
	if err != nil || !reflect.DeepEqual(gotRevision, r) {
		t.Errorf("版本未保留: %+v, err=%v", gotRevision, err)
	}
	gotTask, err := d2.GetTask(ctx, task.TaskID)
	if err != nil || !reflect.DeepEqual(gotTask, task) {
		t.Errorf("任务未保留: %+v, err=%v", gotTask, err)
	}
	if n := countRows(t, d2.ReadDB(), `SELECT COUNT(*) FROM task_events`); n != eventCount {
		t.Errorf("task_events = %d, want %d", n, eventCount)
	}
	gotArtifact, _, err := d2.ReadArtifact(ctx, meta.ArtifactID)
	if err != nil || string(gotArtifact) != string(wantArtifact) {
		t.Errorf("原件未保留: %q, err=%v", gotArtifact, err)
	}
	if err := d2.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 第三次 Open：同样成立。
	d3 := openTestDB(t, dataDir)
	if after := schemaObjects(t, d3.ReadDB()); !reflect.DeepEqual(after, before) {
		t.Errorf("第三次重开后结构不一致")
	}
	if n := countRows(t, d3.ReadDB(), `SELECT COUNT(*) FROM projects`); n != 1 {
		t.Errorf("projects = %d, want 1", n)
	}
	t.Logf("连续 Open 三次：结构一致，迁移记录 %v，数据完整", versions)
}

// 落地的结构与规格 04 一致：18 张核心表 + knowledge_fts + 7 个索引（外加迁移表与 FTS5 的影表）。
func TestSchema_MatchesSpec04(t *testing.T) {
	d := newTestDB(t)
	rows, err := d.ReadDB().Query(`SELECT type, name FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tables, indexes []string
	for rows.Next() {
		var typ, name string
		if err := rows.Scan(&typ, &name); err != nil {
			t.Fatal(err)
		}
		switch typ {
		case "table":
			tables = append(tables, name)
		case "index":
			indexes = append(indexes, name)
		default:
			t.Errorf("意外的对象类型 %q: %s", typ, name)
		}
	}
	wantTables := []string{
		"approvals", "artifacts", "executions", "finding_occurrences", "finding_reviews", "findings",
		"knowledge_entries", "knowledge_fts", "knowledge_fts_config", "knowledge_fts_content",
		"knowledge_fts_data", "knowledge_fts_docsize", "knowledge_fts_idx", "model_calls", "projects",
		"reports", "revisions", "schema_migrations", "sessions", "symbol_edges", "symbols",
		"task_events", "tasks", "work_items", "worktree_leases",
	}
	wantIndexes := []string{
		"idx_edges_callee", "idx_model_calls_task", "idx_occurrences_project_rev", "idx_revisions_project",
		"idx_symbols_reachability", "idx_tasks_project_state", "idx_work_items_task_tier",
	}
	if !reflect.DeepEqual(tables, wantTables) {
		t.Errorf("表集合不符\n got %v\nwant %v", tables, wantTables)
	}
	if !reflect.DeepEqual(indexes, wantIndexes) {
		t.Errorf("索引集合不符（应为规格 04 的 7 个）\n got %v\nwant %v", indexes, wantIndexes)
	}
	t.Logf("具名表 %d 个（18 核心 + knowledge_fts + schema_migrations + 5 张 FTS5 影表），索引 %d 个",
		len(tables), len(indexes))
}

func TestMigration_RejectsModifiedOrUnknownAppliedMigration(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	migs, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}

	// 场景一：已应用的迁移文件事后被改过 → 拒绝启动。
	tampered := append([]migration(nil), migs...)
	tampered[0].checksum = digestSHA256([]byte("被人改过的内容"))
	if err := d.migrate(ctx, tampered); !errors.Is(err, ErrMigrationChecksum) {
		t.Errorf("校验和不一致时应当返回 ErrMigrationChecksum，实际: %v", err)
	}

	// 场景二：库里有本构建不认识的迁移版本（旧构建打开了新库）→ 拒绝，而不是带着缺失的结构继续写。
	mustWrite(t, d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, checksum, applied_at)
			VALUES (999, '999_from_the_future.sql', 'sha256:x', 0)`)
		return err
	})
	if err := d.migrate(ctx, migs); !errors.Is(err, ErrMigrationUnknown) {
		t.Errorf("未知版本应当返回 ErrMigrationUnknown，实际: %v", err)
	}

	// 对照：没被改过的迁移重复执行是空操作。
	mustWrite(t, d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 999`)
		return err
	})
	if err := d.migrate(ctx, migs); err != nil {
		t.Errorf("原样迁移重复执行应当成功，实际: %v", err)
	}
	if n := countRows(t, d.ReadDB(), `SELECT COUNT(*) FROM schema_migrations`); n != 4 {
		t.Errorf("schema_migrations = %d, want 4", n)
	}
}

func TestMigrationUpgradesStageOneDatabase(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	writer, err := sql.Open("sqlite3", writerDSN(filepath.Join(dir, dbFileName), defaultBusyTimeoutMs))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	old := &DB{writer: writer}
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if err := old.migrate(ctx, migrations[:1]); err != nil {
		t.Fatal(err)
	}
	p := &Project{RootPath: dir, Name: "stage-one"}
	mustWrite(t, old, func(tx *sql.Tx) error { return old.CreateProject(ctx, tx, p) })
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded := openTestDB(t, dir)
	if got, err := upgraded.GetProject(ctx, p.ProjectID); err != nil || got.Name != p.Name {
		t.Fatalf("stage-one project after migration: %+v, %v", got, err)
	}
	for _, stmt := range []string{
		`SELECT symbol_analyzer_version, symbol_files_json FROM revisions LIMIT 0`,
		`SELECT is_entry, parse_error FROM symbols LIMIT 0`,
		`SELECT approval_recovery FROM worktree_leases LIMIT 0`,
	} {
		rows, err := upgraded.ReadDB().QueryContext(ctx, stmt)
		if err != nil {
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// ---------- WriteTx ----------

func TestDurableWriteUsesFullSyncOnTheSingleWriter(t *testing.T) {
	d := openTestDB(t, t.TempDir())
	ctx := t.Context()
	if err := d.WriteDurableTx(ctx, func(tx *sql.Tx) error {
		var value int
		if err := tx.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&value); err != nil {
			return err
		}
		if value != 2 {
			t.Errorf("durable transaction synchronous = %d, want FULL", value)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := pragmaInt(t, d.writer, "synchronous"); got != 1 {
		t.Errorf("normal writer synchronous = %d, want NORMAL", got)
	}
}

func TestWriteTx_CommitRollbackPanic(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const countQuery = `SELECT COUNT(*) FROM projects`

	t.Run("返回 nil 则提交", func(t *testing.T) {
		mustWrite(t, d, func(tx *sql.Tx) error { return insertProjectRow(ctx, tx, "commit") })
		if n := countRows(t, d.ReadDB(), countQuery); n != 1 {
			t.Errorf("projects = %d, want 1", n)
		}
	})

	t.Run("返回错误则回滚并原样返回该错误", func(t *testing.T) {
		boom := errors.New("boom")
		before := countRows(t, d.ReadDB(), countQuery)
		err := d.WriteTx(ctx, func(tx *sql.Tx) error {
			if err := insertProjectRow(ctx, tx, "rollback"); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Errorf("应当原样返回 fn 的错误，实际: %v", err)
		}
		if n := countRows(t, d.ReadDB(), countQuery); n != before {
			t.Errorf("回滚后仍多出了行: %d → %d", before, n)
		}
	})

	t.Run("panic 则回滚且不泄漏写连接", func(t *testing.T) {
		before := countRows(t, d.ReadDB(), countQuery)
		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Error("fn 的 panic 应当穿透 WriteTx 继续向上抛")
				}
			}()
			_ = d.WriteTx(ctx, func(tx *sql.Tx) error {
				if err := insertProjectRow(ctx, tx, "panic"); err != nil {
					return err
				}
				panic("boom")
			})
		}()
		if n := countRows(t, d.ReadDB(), countQuery); n != before {
			t.Errorf("panic 后仍多出了行: %d → %d", before, n)
		}
		// 写连接只有一个：上一步若没把它还回连接池，这里会永久阻塞。
		done := make(chan error, 1)
		go func() {
			done <- d.WriteTx(ctx, func(tx *sql.Tx) error { return insertProjectRow(ctx, tx, "after-panic") })
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("panic 之后写通道不可用: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("panic 之后写通道永久阻塞：写连接被泄漏了")
		}
	})

	t.Run("ctx 已取消则不执行", func(t *testing.T) {
		before := countRows(t, d.ReadDB(), countQuery)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		err := d.WriteTx(cancelled, func(tx *sql.Tx) error { return insertProjectRow(ctx, tx, "cancelled") })
		if !errors.Is(err, context.Canceled) {
			t.Errorf("应当返回 context.Canceled，实际: %v", err)
		}
		if n := countRows(t, d.ReadDB(), countQuery); n != before {
			t.Errorf("已取消的事务仍然写了数据: %d → %d", before, n)
		}
	})
}

// WAL 模式下读不被未提交的写阻塞，且读不到未提交的数据（快照隔离）。
func TestWriteTx_ReaderNotBlockedByWriter(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	// 测试专用：直接在写连接上开一个事务并停在里面，模拟一个尚未提交的写。
	tx, err := d.writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := insertProjectRow(ctx, tx, "uncommitted"); err != nil {
		t.Fatal(err)
	}
	type result struct {
		n   int64
		err error
	}
	done := make(chan result, 1)
	go func() {
		var n int64
		err := d.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM projects`).Scan(&n)
		done <- result{n, err}
	}()
	select {
	case got := <-done:
		if got.err != nil || got.n != 0 {
			t.Errorf("读连接应当立刻读到 0 行（未提交的写不可见），实际 n=%d err=%v", got.n, got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("读连接被未提交的写阻塞了超过 10 秒")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, d.ReadDB(), `SELECT COUNT(*) FROM projects`); n != 1 {
		t.Errorf("提交后应当读到 1 行，实际 %d", n)
	}
}

// ---------- 外键与只读读池 ----------

// 边界条件 4：插入不存在 project_id 的 revisions 记录必须被 FOREIGN KEY constraint failed 拦截。
func TestForeignKey_Enforced(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	err := d.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO revisions
			(revision_id, project_id, manifest_hash, manifest_art_id, created_at)
			VALUES ('rev-orphan', 'project-does-not-exist', 'sha256:abc', 'art-1', 1)`)
		return err
	})
	if err == nil {
		t.Fatal("插入不存在 project_id 的 revisions 记录竟然成功了")
	}
	if !strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
		t.Errorf("错误信息应当是 FOREIGN KEY constraint failed，实际: %v", err)
	}
	if !errors.Is(err, sqlite3.ErrConstraintForeignKey) || !errors.Is(err, sqlite3.ErrConstraint) {
		t.Errorf("错误码应当是 SQLITE_CONSTRAINT_FOREIGNKEY，实际: %v", err)
	}
	if n := countRows(t, d.ReadDB(), `SELECT COUNT(*) FROM revisions`); n != 0 {
		t.Errorf("revisions = %d, want 0", n)
	}
	t.Logf("外键拦截: %v", err)
}

// 读池以 mode=ro 打开：绕过 WriteTx 经读池写入必须失败。
func TestReaderPool_IsReadOnly(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO projects (project_id, root_path, name, created_at, updated_at) VALUES ('x', 'C:\x', 'x', 1, 1)`,
		`CREATE TABLE should_not_exist (x INTEGER)`,
		`DELETE FROM projects`,
	} {
		_, err := d.ReadDB().ExecContext(ctx, q)
		if !errors.Is(err, sqlite3.ErrReadonly) {
			t.Errorf("经读池执行 %q 应当失败并返回 SQLITE_READONLY，实际: %v", q, err)
		} else {
			t.Logf("读池写入被拒绝: %v", err)
		}
	}
}

// ---------- 并发写压测 ----------

const (
	stressWorkers         = 16
	stressEventsPerWorker = 50
)

// runStress 让 workers 个协程同时各写 eventsPerWorker 条 task_events（每个协程独占一个任务）。
// 返回事件总数、SQLITE_BUSY 次数、其他失败次数；任何一条写失败都会让测试失败。
func runStress(t *testing.T, d *DB, workers, eventsPerWorker int) (total, busy, failed int64) {
	t.Helper()
	ctx := context.Background()

	taskIDs := make([]string, workers)
	mustWrite(t, d, func(tx *sql.Tx) error {
		p := &Project{RootPath: `C:\stress`, Name: "stress"}
		if err := d.CreateProject(ctx, tx, p); err != nil {
			return err
		}
		r := &Revision{ProjectID: p.ProjectID, ManifestHash: digestSHA256(nil), ManifestArtID: newID()}
		if err := d.CreateRevision(ctx, tx, r); err != nil {
			return err
		}
		for i := range taskIDs {
			task := &Task{ProjectID: p.ProjectID, RevisionID: r.RevisionID, Kind: "coding_edit"}
			if err := d.CreateTask(ctx, tx, task); err != nil {
				return err
			}
			taskIDs[i] = task.TaskID
		}
		return nil
	})

	start := make(chan struct{})
	var wg sync.WaitGroup
	var busyCount, failCount atomic.Int64
	for _, taskID := range taskIDs {
		wg.Add(1)
		go func(taskID string) {
			defer wg.Done()
			<-start // 全部就位后同时起跑，尽量制造竞争
			for seq := 1; seq <= eventsPerWorker; seq++ {
				ev := &TaskEvent{
					TaskID: taskID, Seq: int64(seq), Kind: "progress",
					PayloadJSON: json.RawMessage(fmt.Sprintf(`{"seq":%d,"task":"%s"}`, seq, taskID)),
				}
				err := d.WriteTx(ctx, func(tx *sql.Tx) error { return d.AppendTaskEvent(ctx, tx, ev) })
				if err == nil {
					continue
				}
				failCount.Add(1)
				if errors.Is(err, sqlite3.ErrBusy) {
					busyCount.Add(1)
				}
				t.Errorf("worker %s seq %d: %v", taskID, seq, err)
			}
		}(taskID)
	}
	close(start)
	wg.Wait()

	total = countRows(t, d.ReadDB(), `SELECT COUNT(*) FROM task_events`)
	// 每个任务都必须恰好是 1..N：既没有丢，也没有重复。
	for _, taskID := range taskIDs {
		var cnt, distinct, maxSeq int64
		err := d.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*), COUNT(DISTINCT seq), MAX(seq)
			FROM task_events WHERE task_id = ?`, taskID).Scan(&cnt, &distinct, &maxSeq)
		if err != nil {
			t.Fatalf("校验任务 %s: %v", taskID, err)
		}
		if cnt != int64(eventsPerWorker) || distinct != cnt || maxSeq != int64(eventsPerWorker) {
			t.Errorf("任务 %s 的事件不完整: 条数=%d 去重=%d 最大 seq=%d，都应为 %d",
				taskID, cnt, distinct, maxSeq, eventsPerWorker)
		}
	}
	return total, busyCount.Load(), failCount.Load()
}

// DoD：16 协程同时各写 50 条 task_events（共 800 条），SQLITE_BUSY 次数为 0，事件总数严格等于 800。
func TestStress_16Workersx50Events_NoSQLITEBUSY(t *testing.T) {
	d := newTestDB(t)
	start := time.Now()
	total, busy, failed := runStress(t, d, stressWorkers, stressEventsPerWorker)
	t.Logf("16 协程 × 50 条：事件总数=%d  SQLITE_BUSY=%d  其他失败=%d  用时=%v",
		total, busy, failed, time.Since(start).Round(time.Millisecond))
	if want := int64(stressWorkers * stressEventsPerWorker); total != want {
		t.Errorf("事件总数 = %d, want %d", total, want)
	}
	if busy != 0 || failed != 0 {
		t.Errorf("SQLITE_BUSY = %d, 其他失败 = %d，都应为 0", busy, failed)
	}
}

// 对照实验一：把 busy_timeout 调成 0 再压一遍。
// 如果“0 次 BUSY”是靠 5 秒超时重试吃出来的，这里就会报错；仍然是 0 才说明是单写通道在起作用。
func TestStress_Control_NoBusyTimeout(t *testing.T) {
	d := openTestDBNoWait(t)
	start := time.Now()
	total, busy, failed := runStress(t, d, stressWorkers, stressEventsPerWorker)
	t.Logf("busy_timeout=0 时 16 协程 × 50 条：事件总数=%d  SQLITE_BUSY=%d  其他失败=%d  用时=%v",
		total, busy, failed, time.Since(start).Round(time.Millisecond))
	if want := int64(stressWorkers * stressEventsPerWorker); total != want || busy != 0 || failed != 0 {
		t.Errorf("不用超时重试也应当零冲突，实际: 总数=%d（应为 %d） BUSY=%d 失败=%d", total, want, busy, failed)
	}
}

// 对照实验二：证明检测器能抓到真的 SQLITE_BUSY。
// 两个连接同时写（正是单写通道要杜绝的情形），必须立刻得到 SQLITE_BUSY；
// 否则上面的“0 次”可能只是因为检测器本身是坏的。
func TestStress_Control_DetectorSeesRealBusy(t *testing.T) {
	d := openTestDBNoWait(t)
	ctx := context.Background()

	// 连接 A：绕过 WriteTx 直接在写连接上开事务并停在里面（BEGIN IMMEDIATE 已持有写锁）。
	tx, err := d.writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := insertProjectRow(ctx, tx, "holder"); err != nil {
		t.Fatal(err)
	}
	// 连接 B：另一个独立的写连接。
	other, err := sql.Open("sqlite3", writerDSN(filepath.Join(d.dataDir, dbFileName), 0))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	const intrude = `INSERT INTO projects (project_id, root_path, name, created_at, updated_at)
		VALUES ('intruder', 'C:\intruder', 'intruder', 1, 1)`
	start := time.Now()
	_, err = other.ExecContext(ctx, intrude)
	if !errors.Is(err, sqlite3.ErrBusy) {
		t.Fatalf("两个连接同时写应当得到 SQLITE_BUSY，实际: %v", err)
	}
	t.Logf("两个连接同时写：%v（等待 %v）", err, time.Since(start).Round(time.Millisecond))

	// A 提交后 B 就能写了。
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := other.ExecContext(ctx, intrude); err != nil {
		t.Errorf("写锁释放后仍写不进去: %v", err)
	}
}

// ---------- FTS5 ----------

// DoD：knowledge_fts 支持中英文关键词插入与 MATCH 查询；索引可以随时清空并从 Markdown 原件离线重建。
func TestFTS5_ChineseEnglishMatchAndRebuild(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	type entry struct{ id, title, body string }
	entries := []entry{
		{"e1", "登录 认证 流程", "使用 token 做 认证，authentication 失败时 返回 401"},
		{"e2", "buffer overflow", "fuzzing the parser with crafted input triggers a heap buffer overflow"},
		{"e3", "SQL 注入", "拼接 SQL 语句会导致 注入 injection"},
	}
	indexEntries := func(tx *sql.Tx, list []entry) error {
		for _, e := range list {
			if _, err := tx.ExecContext(ctx, `INSERT INTO knowledge_fts (entry_id, project_id, layer, title, body)
				VALUES (?, NULL, 'L2', ?, ?)`, e.id, e.title, e.body); err != nil {
				return err
			}
		}
		return nil
	}
	match := func(query string) string {
		t.Helper()
		rows, err := d.ReadDB().QueryContext(ctx, `SELECT entry_id FROM knowledge_fts
			WHERE knowledge_fts MATCH ? ORDER BY entry_id`, query)
		if err != nil {
			t.Fatalf("MATCH %q: %v", query, err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		return strings.Join(ids, ",")
	}
	want := map[string]string{
		"认证":             "e1", // 中文关键词
		"AUTHENTICATION": "e1", // 英文关键词，大小写不敏感
		"overflow":       "e2",
		"注入":             "e3",
		"injection":      "e3",
		"认证 injection":   "", // 多个词之间是 AND
		"不存在的词":          "",
	}

	mustWrite(t, d, func(tx *sql.Tx) error { return indexEntries(tx, entries) })
	for query, wantIDs := range want {
		if got := match(query); got != wantIDs {
			t.Errorf("MATCH %q = %q, want %q", query, got, wantIDs)
		}
	}
	t.Logf("中英文 MATCH 查询 %d 组全部符合预期（经只读读池执行）", len(want))

	// 离线重建：索引随时可以清空，再从 Markdown 原件（真相源）重新灌入。
	mustWrite(t, d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM knowledge_fts`)
		return err
	})
	if got := match("认证"); got != "" {
		t.Fatalf("清空后的索引居然还能查到: %q", got)
	}
	mdDir := t.TempDir()
	paths := make(map[string]string, len(entries))
	for _, e := range entries {
		p := filepath.Join(mdDir, e.id+".md")
		if err := os.WriteFile(p, []byte(e.title+"\n\n"+e.body), 0o644); err != nil {
			t.Fatal(err)
		}
		paths[e.id] = p
	}
	mustWrite(t, d, func(tx *sql.Tx) error {
		for _, e := range entries {
			raw, err := os.ReadFile(paths[e.id])
			if err != nil {
				return err
			}
			parts := strings.SplitN(string(raw), "\n\n", 2)
			if _, err := tx.ExecContext(ctx, `INSERT INTO knowledge_fts (entry_id, project_id, layer, title, body)
				VALUES (?, NULL, 'L2', ?, ?)`, e.id, parts[0], parts[1]); err != nil {
				return err
			}
		}
		return nil
	})
	// 重建后检索结果必须与重建前一致。
	for query, wantIDs := range want {
		if got := match(query); got != wantIDs {
			t.Errorf("重建后 MATCH %q = %q, want %q", query, got, wantIDs)
		}
	}

	// 现状记录：unicode61 不做中文分词，连续的中文串是“一个词”，只能整串命中。
	// 后续做知识检索时如果换了分词器，这条会失败，提醒重新评估检索行为。
	mustWrite(t, d, func(tx *sql.Tx) error {
		return indexEntries(tx, []entry{{"e4", "支持中英文关键词插入", "支持中英文关键词插入"}})
	})
	if got := match("支持中英文关键词插入"); got != "e4" {
		t.Errorf("整串中文应当命中，实际: %q", got)
	}
	if got := match("关键词"); got != "" {
		t.Errorf("未预料的分词行为：连续中文串里的子串竟然能单独命中（分词器变了？）: %q", got)
	}
	t.Log("分词现状：unicode61 不分中文词，“支持中英文关键词插入”只能整串命中，单独查“关键词”查不到")
}

// ---------- Artifact ----------

func TestArtifact_PutGetReadVerify(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	p, _, _ := seedChain(t, d)
	data := []byte("一份需要落盘的大输出\nline 2\n")

	meta, err := d.PutArtifact(ctx, p.ProjectID, "log", data, false)
	if err != nil {
		t.Fatalf("PutArtifact: %v", err)
	}
	digest := digestSHA256(data)
	hexSum := strings.TrimPrefix(digest, digestPrefix)
	if meta.SHA256 != digest || meta.Bytes != int64(len(data)) {
		t.Errorf("摘要或长度不对: %+v", meta)
	}
	if meta.StoragePath != hexSum[:2]+"/"+hexSum {
		t.Errorf("StoragePath = %q, want %s/%s", meta.StoragePath, hexSum[:2], hexSum)
	}
	if _, err := ulid.Parse(meta.ArtifactID); err != nil {
		t.Errorf("ArtifactID 不是合法 ULID: %v", err)
	}
	if meta.ProjectID != p.ProjectID || meta.Kind != "log" || meta.Protected {
		t.Errorf("索引字段不对: %+v", meta)
	}
	// 文件确实落在 artifacts/<前 2 位>/<完整摘要>
	raw, err := os.ReadFile(filepath.Join(d.artifactDir, hexSum[:2], hexSum))
	if err != nil {
		t.Fatalf("读原件文件: %v", err)
	}
	if string(raw) != string(data) {
		t.Errorf("磁盘内容与写入的不一致")
	}
	if n := countFiles(t, d.artifactDir); n != 1 {
		t.Errorf("artifacts 目录下应当只有 1 个文件，实际 %d 个", n)
	}

	got, err := d.GetArtifact(ctx, meta.ArtifactID)
	if err != nil || !reflect.DeepEqual(got, meta) {
		t.Errorf("GetArtifact = %+v, err=%v；want %+v", got, err, meta)
	}
	body, gotMeta, err := d.ReadArtifact(ctx, meta.ArtifactID)
	if err != nil || string(body) != string(data) || !reflect.DeepEqual(gotMeta, meta) {
		t.Errorf("ReadArtifact 出错: body=%q meta=%+v err=%v", body, gotMeta, err)
	}
	if err := d.VerifyArtifact(ctx, meta.ArtifactID); err != nil {
		t.Errorf("VerifyArtifact: %v", err)
	}

	// 内容寻址：同一内容写两次，落同一个文件，各有一条索引。
	dup, err := d.PutArtifact(ctx, p.ProjectID, "diff", data, true)
	if err != nil {
		t.Fatal(err)
	}
	if dup.StoragePath != meta.StoragePath || dup.ArtifactID == meta.ArtifactID || !dup.Protected {
		t.Errorf("同内容第二次写入不符合预期: %+v", dup)
	}
	if n := countFiles(t, d.artifactDir); n != 1 {
		t.Errorf("同内容的文件应当只有 1 个，实际 %d 个", n)
	}
	if n := countRows(t, d.ReadDB(), `SELECT COUNT(*) FROM artifacts`); n != 2 {
		t.Errorf("artifacts = %d, want 2", n)
	}

	// 不属于任何项目的原件：project_id 为空 → 库中 NULL → 读回仍是空串。
	global, err := d.PutArtifact(ctx, "", "report_export", []byte("全局导出"), true)
	if err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, d.ReadDB(), `SELECT COUNT(*) FROM artifacts WHERE artifact_id = ? AND project_id IS NULL`, global.ArtifactID); n != 1 {
		t.Errorf("project_id 应当存成 NULL")
	}
	if got, err := d.GetArtifact(ctx, global.ArtifactID); err != nil || got.ProjectID != "" || !got.Protected {
		t.Errorf("全局原件读回不对: %+v, err=%v", got, err)
	}

	// 空内容也是合法原件。
	empty, err := d.PutArtifact(ctx, p.ProjectID, "log", nil, false)
	if err != nil || empty.Bytes != 0 {
		t.Errorf("空原件: %+v, err=%v", empty, err)
	}
	if body, _, err := d.ReadArtifact(ctx, empty.ArtifactID); err != nil || len(body) != 0 {
		t.Errorf("读空原件: %q, err=%v", body, err)
	}

	// 不存在的 ID。
	if _, _, err := d.ReadArtifact(ctx, "no-such-artifact"); !errors.Is(err, ErrArtifactNotFound) {
		t.Errorf("不存在的原件应当返回 ErrArtifactNotFound，实际: %v", err)
	}
}

func TestArtifact_RejectsInvalidInput(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	// kind 不在规格 04 列出的取值里：在入口拒绝，既不落文件也不写索引。
	if _, err := d.PutArtifact(ctx, "", "screenshot", []byte("x"), false); err == nil {
		t.Error("非法 kind 应当报错")
	}
	if n := countRows(t, d.ReadDB(), `SELECT COUNT(*) FROM artifacts`); n != 0 {
		t.Errorf("artifacts = %d, want 0", n)
	}
	if n := countFiles(t, d.artifactDir); n != 0 {
		t.Errorf("非法 kind 不应留下文件，实际 %d 个", n)
	}

	// project_id 指向不存在的项目：索引行被外键拦下。
	//（按“先写文件后写索引”的设计，此时会留下一个无人引用的文件，这是有意接受的代价。）
	if _, err := d.PutArtifact(ctx, "project-does-not-exist", "log", []byte("x"), false); !errors.Is(err, sqlite3.ErrConstraintForeignKey) {
		t.Errorf("不存在的项目应当被外键拦截，实际: %v", err)
	}
	if n := countRows(t, d.ReadDB(), `SELECT COUNT(*) FROM artifacts`); n != 0 {
		t.Errorf("artifacts = %d, want 0", n)
	}
}

// 边界条件 3 / DoD：手工改动磁盘上原件的某个字节后，ReadArtifact 必须明确返回 ErrArtifactCorrupted，
// 绝不静默返回损坏内容。
func TestArtifact_TamperDetected(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	data := []byte("0123456789 原件内容，篡改任何一个字节都应被发现")
	meta, err := d.PutArtifact(ctx, "", "poc", data, false)
	if err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(d.artifactDir, filepath.FromSlash(meta.StoragePath))

	// 改动一个字节
	tampered := append([]byte(nil), data...)
	tampered[len(tampered)/2] ^= 0xFF
	if err := os.WriteFile(filePath, tampered, 0o644); err != nil {
		t.Fatal(err)
	}
	body, gotMeta, err := d.ReadArtifact(ctx, meta.ArtifactID)
	if !errors.Is(err, ErrArtifactCorrupted) {
		t.Fatalf("篡改后应当返回 ErrArtifactCorrupted，实际: %v", err)
	}
	if body != nil {
		t.Errorf("核验失败时绝不应当返回内容，实际返回了 %q", body)
	}
	if gotMeta == nil || gotMeta.ArtifactID != meta.ArtifactID {
		t.Errorf("核验失败时仍应带回索引行，便于定位问题，实际: %+v", gotMeta)
	}
	if err := d.VerifyArtifact(ctx, meta.ArtifactID); !errors.Is(err, ErrArtifactCorrupted) {
		t.Errorf("VerifyArtifact 应当返回 ErrArtifactCorrupted，实际: %v", err)
	}
	t.Logf("篡改一个字节后: %v", err)

	// 截断
	if err := os.WriteFile(filePath, data[:len(data)/2], 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.ReadArtifact(ctx, meta.ArtifactID); !errors.Is(err, ErrArtifactCorrupted) {
		t.Errorf("截断后应当返回 ErrArtifactCorrupted，实际: %v", err)
	}

	// 文件丢失
	if err := os.Remove(filePath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.ReadArtifact(ctx, meta.ArtifactID); !errors.Is(err, ErrArtifactCorrupted) {
		t.Errorf("文件丢失后应当返回 ErrArtifactCorrupted，实际: %v", err)
	}

	// 内容恢复后又能读了：核验基于内容，不是基于某个“已损坏”标记。
	if err := os.WriteFile(filePath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if body, _, err := d.ReadArtifact(ctx, meta.ArtifactID); err != nil || string(body) != string(data) {
		t.Errorf("内容恢复后应当可读，实际: %q, err=%v", body, err)
	}

	// 索引里的存储路径被改成目录穿越或绝对路径：同样按损坏处理，不会去读 artifacts/ 之外的文件。
	for _, bad := range []string{"../../../../windows/win.ini", filepath.Join(d.dataDir, dbFileName)} {
		mustWrite(t, d, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE artifacts SET storage_path = ? WHERE artifact_id = ?`, bad, meta.ArtifactID)
			return err
		})
		if _, _, err := d.ReadArtifact(ctx, meta.ArtifactID); !errors.Is(err, ErrArtifactCorrupted) {
			t.Errorf("存储路径 %q 应当返回 ErrArtifactCorrupted，实际: %v", bad, err)
		}
	}
}

// 多个协程同时写同一份新内容，同时有人反复读：内容寻址让它们落到同一个文件。
// Windows 上覆盖正被读取的文件会失败（实测 Access is denied），所以必须靠“已存在且校验通过则复用”兜住。
func TestArtifact_ConcurrentSameContent(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	p, _, _ := seedChain(t, d)
	data := []byte("大家都要存的同一份内容")
	digest := digestSHA256(data)
	hexSum := strings.TrimPrefix(digest, digestPrefix)

	const writers = 16
	metas := make([]*ArtifactMeta, writers)
	errs := make([]error, writers)
	start := make(chan struct{})
	stop := make(chan struct{})

	// 读方：文件一出现就反复读它。这里真正断言：文件就位之后，任何一次读取都不应失败
	//（包括共享冲突），更不应被误判成“已损坏”。写方彼此覆盖会让读者撞上共享冲突。
	var readerWG sync.WaitGroup
	var okReads, notYet, readErrs atomic.Int64
	var firstErrMu sync.Mutex
	firstReadErr := ""
	for i := 0; i < 4; i++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			probe := &ArtifactMeta{SHA256: digest, Bytes: int64(len(data)), StoragePath: hexSum[:2] + "/" + hexSum}
			for {
				select {
				case <-stop:
					return
				default:
				}
				body, err := d.readVerified(probe)
				switch {
				case err == nil && string(body) == string(data):
					okReads.Add(1)
				case errors.Is(err, os.ErrNotExist):
					notYet.Add(1) // 文件还没就位，属于正常
				default:
					readErrs.Add(1)
					firstErrMu.Lock()
					if firstReadErr == "" {
						firstReadErr = fmt.Sprint(err)
					}
					firstErrMu.Unlock()
				}
			}
		}()
	}
	var wg sync.WaitGroup
	for i := range metas {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			metas[i], errs[i] = d.PutArtifact(ctx, p.ProjectID, "diff", data, false)
		}(i)
	}
	close(start)
	wg.Wait()
	close(stop)
	readerWG.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("writer %d: %v", i, err)
		}
	}
	t.Logf("并发读：成功 %d 次，就位前 %d 次，失败 %d 次", okReads.Load(), notYet.Load(), readErrs.Load())
	if n := readErrs.Load(); n != 0 {
		t.Errorf("文件就位后有 %d 次读取失败（成功 %d 次）。首个错误: %s",
			n, okReads.Load(), firstReadErr)
	}
	if okReads.Load() == 0 {
		t.Error("读方协程一次都没读到文件，本测试没有覆盖到并发读取")
	}
	if n := countFiles(t, filepath.Join(d.artifactDir, hexSum[:2])); n != 1 {
		t.Errorf("同内容的文件应当只有 1 个，实际 %d 个", n)
	}
	if n := countRows(t, d.ReadDB(), `SELECT COUNT(*) FROM artifacts`); n != writers {
		t.Errorf("artifacts = %d, want %d", n, writers)
	}
	for i, m := range metas {
		if m == nil {
			continue
		}
		if body, _, err := d.ReadArtifact(ctx, m.ArtifactID); err != nil || string(body) != string(data) {
			t.Errorf("artifact %d 读回不一致: %q, err=%v", i, body, err)
		}
	}
}

func TestCheckIntegrity(t *testing.T) {
	d := newTestDB(t)
	seedChain(t, d)
	if err := d.CheckIntegrity(context.Background()); err != nil {
		t.Errorf("健康的库不应当报完整性问题: %v", err)
	}
}

// ---------- 仓储 CRUD ----------

func TestProjectCRUD(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	// Create：入口补齐默认值
	p := &Project{RootPath: `C:\工作区\demo`, Name: "演示项目", IsGitRepo: true}
	mustWrite(t, d, func(tx *sql.Tx) error { return d.CreateProject(ctx, tx, p) })
	if _, err := ulid.Parse(p.ProjectID); err != nil {
		t.Errorf("ProjectID 不是合法 ULID: %v", err)
	}
	if !reflect.DeepEqual(p.AllowedPaths, []string{"."}) ||
		!reflect.DeepEqual(p.DeniedPaths, []string{".env", ".git", "secrets"}) ||
		!reflect.DeepEqual(p.ContextIgnorePaths, []string{}) ||
		p.GatePreset != "personal" || string(p.SettingsJSON) != "{}" {
		t.Errorf("默认值不符合表定义: %+v", p)
	}
	if p.CreatedAt == 0 || p.UpdatedAt < p.CreatedAt {
		t.Errorf("时间戳不对: created=%d updated=%d", p.CreatedAt, p.UpdatedAt)
	}

	// Read：读回与写入的完全一致
	got, err := d.GetProject(ctx, p.ProjectID)
	if err != nil || !reflect.DeepEqual(got, p) {
		t.Fatalf("GetProject = %+v, err=%v；want %+v", got, err, p)
	}

	// Update：整行覆盖；created_at 不变，updated_at 变新
	created := p.CreatedAt
	time.Sleep(2 * time.Millisecond)
	p.Name = "改名了"
	p.GatePreset = "team"
	p.AllowedPaths = []string{"src", "tests"}
	p.SettingsJSON = json.RawMessage(`{"model":"demo-model"}`)
	mustWrite(t, d, func(tx *sql.Tx) error { return d.UpdateProject(ctx, tx, p) })
	got, err = d.GetProject(ctx, p.ProjectID)
	if err != nil || !reflect.DeepEqual(got, p) {
		t.Fatalf("更新后 GetProject = %+v, err=%v；want %+v", got, err, p)
	}
	if got.CreatedAt != created || got.UpdatedAt <= created {
		t.Errorf("更新后时间戳不对: created %d→%d, updated=%d", created, got.CreatedAt, got.UpdatedAt)
	}

	// 入口校验：必填项与 JSON 合法性在 Go 侧拦截
	for i, bad := range []*Project{
		{Name: "缺路径"},
		{RootPath: `C:\a`},
		{RootPath: `C:\a`, Name: "a", SettingsJSON: json.RawMessage(`{不是 json`)},
	} {
		err := d.WriteTx(ctx, func(tx *sql.Tx) error { return d.CreateProject(ctx, tx, bad) })
		if err == nil {
			t.Errorf("非法项目 #%d 应当报错", i)
		}
	}
	// 枚举值交给表上的 CHECK 约束
	err = d.WriteTx(ctx, func(tx *sql.Tx) error {
		return d.CreateProject(ctx, tx, &Project{RootPath: `C:\b`, Name: "b", GatePreset: "bogus"})
	})
	if !errors.Is(err, sqlite3.ErrConstraint) {
		t.Errorf("非法 gate_preset 应当被 CHECK 约束拦截，实际: %v", err)
	}

	// Delete
	mustWrite(t, d, func(tx *sql.Tx) error { return d.DeleteProject(ctx, tx, p.ProjectID) })
	if _, err := d.GetProject(ctx, p.ProjectID); !errors.Is(err, ErrNotFound) {
		t.Errorf("删除后应当返回 ErrNotFound，实际: %v", err)
	}
	for name, fn := range map[string]func() error{
		"DeleteProject": func() error {
			return d.WriteTx(ctx, func(tx *sql.Tx) error { return d.DeleteProject(ctx, tx, p.ProjectID) })
		},
		"UpdateProject": func() error {
			return d.WriteTx(ctx, func(tx *sql.Tx) error { return d.UpdateProject(ctx, tx, p) })
		},
	} {
		if err := fn(); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s 对不存在的项目应当返回 ErrNotFound，实际: %v", name, err)
		}
	}
}

func TestRevisionCRUD(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	p := &Project{RootPath: `C:\revs`, Name: "revs"}
	mustWrite(t, d, func(tx *sql.Tx) error { return d.CreateProject(ctx, tx, p) })

	r1 := &Revision{ProjectID: p.ProjectID, ManifestHash: digestSHA256([]byte("m1")), ManifestArtID: newID(), CreatedAt: 1000}
	r2 := &Revision{ProjectID: p.ProjectID, ManifestHash: digestSHA256([]byte("m2")), ManifestArtID: newID(), CreatedAt: 2000}
	r3 := &Revision{
		ProjectID: p.ProjectID, GitBranch: strp("main"), CommitOID: strp("0badc0de"),
		ManifestHash: digestSHA256([]byte("m3")), ManifestArtID: newID(), CreatedAt: 3000,
	}
	// 版本链 r1 ← r2 ← r3：base_revision_id 是指向 revisions 的外键，必须指向真实存在的版本。
	mustWrite(t, d, func(tx *sql.Tx) error {
		if err := d.CreateRevision(ctx, tx, r1); err != nil {
			return err
		}
		r2.BaseRevisionID = strp(r1.RevisionID)
		if err := d.CreateRevision(ctx, tx, r2); err != nil {
			return err
		}
		r3.BaseRevisionID = strp(r2.RevisionID)
		return d.CreateRevision(ctx, tx, r3)
	})

	for _, r := range []*Revision{r1, r2, r3} {
		if _, err := ulid.Parse(r.RevisionID); err != nil {
			t.Errorf("RevisionID 不是合法 ULID: %v", err)
		}
		got, err := d.GetRevision(ctx, r.RevisionID)
		if err != nil || !reflect.DeepEqual(got, r) {
			t.Errorf("GetRevision = %+v, err=%v；want %+v", got, err, r)
		}
	}
	list, err := d.ListRevisions(ctx, p.ProjectID)
	if err != nil || len(list) != 3 {
		t.Fatalf("ListRevisions = %d 条, err=%v", len(list), err)
	}
	if ids := []string{list[0].RevisionID, list[1].RevisionID, list[2].RevisionID}; !reflect.DeepEqual(ids, []string{r3.RevisionID, r2.RevisionID, r1.RevisionID}) {
		t.Errorf("ListRevisions 顺序 = %v，应为从新到旧", ids)
	}

	// 必填项在 Go 侧拦截
	err = d.WriteTx(ctx, func(tx *sql.Tx) error { return d.CreateRevision(ctx, tx, &Revision{ProjectID: p.ProjectID}) })
	if err == nil {
		t.Error("缺必填项的版本应当报错")
	}

	// base_revision_id 指向不存在的版本：外键拒绝
	err = d.WriteTx(ctx, func(tx *sql.Tx) error {
		return d.CreateRevision(ctx, tx, &Revision{
			ProjectID: p.ProjectID, BaseRevisionID: strp("rev-does-not-exist"),
			ManifestHash: digestSHA256(nil), ManifestArtID: newID(),
		})
	})
	if !errors.Is(err, sqlite3.ErrConstraintForeignKey) {
		t.Errorf("指向不存在版本的 base_revision_id 应当被外键拦截，实际: %v", err)
	}

	// Delete：链尾版本没有被引用，可以删
	mustWrite(t, d, func(tx *sql.Tx) error { return d.DeleteRevision(ctx, tx, r3.RevisionID) })
	if _, err := d.GetRevision(ctx, r3.RevisionID); !errors.Is(err, ErrNotFound) {
		t.Errorf("删除后应当返回 ErrNotFound，实际: %v", err)
	}
	if list, err := d.ListRevisions(ctx, p.ProjectID); err != nil || len(list) != 2 {
		t.Errorf("删除后 ListRevisions = %d 条, err=%v", len(list), err)
	}

	// 被会话引用的版本不可删：外键约束兜底。
	// 用一个孤立版本，保证“会话引用”是唯一的拦截原因（r1 还被 r2 的 base_revision_id 引用着）。
	solo := &Revision{ProjectID: p.ProjectID, ManifestHash: digestSHA256([]byte("m4")), ManifestArtID: newID(), CreatedAt: 4000}
	mustWrite(t, d, func(tx *sql.Tx) error {
		if err := d.CreateRevision(ctx, tx, solo); err != nil {
			return err
		}
		return d.CreateSession(ctx, tx, &Session{
			ProjectID: p.ProjectID, RevisionID: solo.RevisionID, Mode: "coding", Role: "main",
			PISessionPath: `C:\sessions\main.jsonl`,
		})
	})
	err = d.WriteTx(ctx, func(tx *sql.Tx) error { return d.DeleteRevision(ctx, tx, solo.RevisionID) })
	if !errors.Is(err, sqlite3.ErrConstraintForeignKey) {
		t.Errorf("删除被会话引用的版本应当被外键拦截，实际: %v", err)
	}
}

func TestSessionCRUD(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	p, r, _ := seedChain(t, d)

	s := &Session{ProjectID: p.ProjectID, RevisionID: r.RevisionID, Mode: "audit", Role: "hunter", PISessionPath: `C:\sessions\hunter.jsonl`}
	mustWrite(t, d, func(tx *sql.Tx) error { return d.CreateSession(ctx, tx, s) })
	if _, err := ulid.Parse(s.SessionID); err != nil {
		t.Errorf("SessionID 不是合法 ULID: %v", err)
	}
	if s.ParentSessionID != nil || s.DraftText != "" || s.UpdatedAt == 0 {
		t.Errorf("默认值不对: %+v", s)
	}
	got, err := d.GetSession(ctx, s.SessionID)
	if err != nil || !reflect.DeepEqual(got, s) {
		t.Fatalf("GetSession = %+v, err=%v；want %+v", got, err, s)
	}

	// 子会话挂在父会话下面
	child := &Session{
		ProjectID: p.ProjectID, RevisionID: r.RevisionID, Mode: "audit", Role: "verifier",
		PISessionPath: `C:\sessions\verifier.jsonl`, ParentSessionID: strp(s.SessionID),
	}
	mustWrite(t, d, func(tx *sql.Tx) error { return d.CreateSession(ctx, tx, child) })
	if got, err := d.GetSession(ctx, child.SessionID); err != nil || !reflect.DeepEqual(got, child) {
		t.Errorf("GetSession(child) = %+v, err=%v；want %+v", got, err, child)
	}

	// Update：保存草稿
	updated := s.UpdatedAt
	time.Sleep(2 * time.Millisecond)
	s.DraftText = "还没发出去的草稿"
	mustWrite(t, d, func(tx *sql.Tx) error { return d.UpdateSession(ctx, tx, s) })
	if got, err := d.GetSession(ctx, s.SessionID); err != nil || !reflect.DeepEqual(got, s) {
		t.Errorf("更新后 GetSession = %+v, err=%v；want %+v", got, err, s)
	}
	if s.UpdatedAt <= updated {
		t.Errorf("更新后 updated_at 没有变新: %d → %d", updated, s.UpdatedAt)
	}

	// 约束：CHECK、必填项、UNIQUE
	for i, bad := range []*Session{
		{ProjectID: p.ProjectID, RevisionID: r.RevisionID, Mode: "hacking", Role: "main", PISessionPath: `C:\a.jsonl`},
		{ProjectID: p.ProjectID, RevisionID: r.RevisionID, Mode: "coding", Role: "boss", PISessionPath: `C:\b.jsonl`},
		{ProjectID: p.ProjectID, RevisionID: r.RevisionID, Mode: "coding", PISessionPath: `C:\c.jsonl`},
		{ProjectID: p.ProjectID, RevisionID: r.RevisionID, Mode: "coding", Role: "main", PISessionPath: s.PISessionPath},
	} {
		err := d.WriteTx(ctx, func(tx *sql.Tx) error { return d.CreateSession(ctx, tx, bad) })
		if err == nil {
			t.Errorf("非法会话 #%d 应当报错", i)
		}
	}
	if n := countRows(t, d.ReadDB(), `SELECT COUNT(*) FROM sessions`); n != 2 {
		t.Errorf("sessions = %d, want 2", n)
	}

	// Delete
	mustWrite(t, d, func(tx *sql.Tx) error { return d.DeleteSession(ctx, tx, child.SessionID) })
	if _, err := d.GetSession(ctx, child.SessionID); !errors.Is(err, ErrNotFound) {
		t.Errorf("删除后应当返回 ErrNotFound，实际: %v", err)
	}
	err = d.WriteTx(ctx, func(tx *sql.Tx) error { return d.DeleteSession(ctx, tx, child.SessionID) })
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("重复删除应当返回 ErrNotFound，实际: %v", err)
	}

	// 被任务引用的会话不可删
	s2 := &Session{ProjectID: p.ProjectID, RevisionID: r.RevisionID, Mode: "coding", Role: "main", PISessionPath: `C:\main.jsonl`}
	mustWrite(t, d, func(tx *sql.Tx) error {
		if err := d.CreateSession(ctx, tx, s2); err != nil {
			return err
		}
		return d.CreateTask(ctx, tx, &Task{ProjectID: p.ProjectID, RevisionID: r.RevisionID, SessionID: strp(s2.SessionID), Kind: "coding_review"})
	})
	err = d.WriteTx(ctx, func(tx *sql.Tx) error { return d.DeleteSession(ctx, tx, s2.SessionID) })
	if !errors.Is(err, sqlite3.ErrConstraintForeignKey) {
		t.Errorf("删除被任务引用的会话应当被外键拦截，实际: %v", err)
	}
}

func TestTaskCRUD(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	p, r, _ := seedChain(t, d)

	// Create：入口补齐默认值
	task := &Task{ProjectID: p.ProjectID, RevisionID: r.RevisionID, Kind: "audit_full"}
	mustWrite(t, d, func(tx *sql.Tx) error { return d.CreateTask(ctx, tx, task) })
	if _, err := ulid.Parse(task.TaskID); err != nil {
		t.Errorf("TaskID 不是合法 ULID: %v", err)
	}
	if task.State != "queued" || task.CurrentStage != "init" || task.Priority != 100 ||
		string(task.LimitsJSON) != "{}" || string(task.ConfigJSON) != "{}" || task.CreatedAt == 0 {
		t.Errorf("默认值不符合表定义: %+v", task)
	}
	if task.BaseRevID != nil || task.ParentTaskID != nil || task.SessionID != nil ||
		task.DraftArtID != nil || task.SummaryArtID != nil || task.PauseReason != nil || task.EndedAt != nil {
		t.Errorf("可空字段默认应为 nil: %+v", task)
	}
	got, err := d.GetTask(ctx, task.TaskID)
	if err != nil || !reflect.DeepEqual(got, task) {
		t.Fatalf("GetTask = %+v, err=%v；want %+v", got, err, task)
	}

	// Update：整行覆盖；created_at 不变
	created := task.CreatedAt
	time.Sleep(2 * time.Millisecond)
	s := &Session{ProjectID: p.ProjectID, RevisionID: r.RevisionID, Mode: "audit", Role: "hunter", PISessionPath: `C:\sessions\h.jsonl`}
	mustWrite(t, d, func(tx *sql.Tx) error { return d.CreateSession(ctx, tx, s) })
	task.State = "waiting_approval"
	task.CurrentStage = "stage3"
	task.SessionID = strp(s.SessionID)
	task.RetryCount = 1
	task.LimitsJSON = json.RawMessage(`{"max_steps":50}`)
	task.ConfigJSON = json.RawMessage(`{"scene":"full"}`)
	task.DraftArtID = strp("art-draft")
	task.PauseReason = strp("等待人工审批")
	mustWrite(t, d, func(tx *sql.Tx) error { return d.UpdateTask(ctx, tx, task) })
	got, err = d.GetTask(ctx, task.TaskID)
	if err != nil || !reflect.DeepEqual(got, task) {
		t.Fatalf("更新后 GetTask = %+v, err=%v；want %+v", got, err, task)
	}
	if got.CreatedAt != created || got.UpdatedAt <= created {
		t.Errorf("更新后时间戳不对: created %d→%d, updated=%d", created, got.CreatedAt, got.UpdatedAt)
	}

	// 结案：ended_at 落库
	ended := time.Now().UTC().UnixMilli()
	task.State, task.EndedAt, task.PauseReason = "completed", &ended, nil
	mustWrite(t, d, func(tx *sql.Tx) error { return d.UpdateTask(ctx, tx, task) })
	if got, err := d.GetTask(ctx, task.TaskID); err != nil || !reflect.DeepEqual(got, task) {
		t.Errorf("结案后 GetTask = %+v, err=%v；want %+v", got, err, task)
	}

	// 约束：必填项在 Go 侧，枚举交给 CHECK
	err = d.WriteTx(ctx, func(tx *sql.Tx) error {
		return d.CreateTask(ctx, tx, &Task{ProjectID: p.ProjectID, RevisionID: r.RevisionID})
	})
	if err == nil {
		t.Error("缺 kind 的任务应当报错")
	}
	for i, bad := range []*Task{
		{ProjectID: p.ProjectID, RevisionID: r.RevisionID, Kind: "delete_everything"},
		{ProjectID: p.ProjectID, RevisionID: r.RevisionID, Kind: "repair", State: "finished"},
	} {
		err := d.WriteTx(ctx, func(tx *sql.Tx) error { return d.CreateTask(ctx, tx, bad) })
		if !errors.Is(err, sqlite3.ErrConstraint) {
			t.Errorf("非法任务 #%d 应当被 CHECK 约束拦截，实际: %v", i, err)
		}
	}

	// Delete：级联删除事件与写锁
	mustWrite(t, d, func(tx *sql.Tx) error {
		for seq := int64(1); seq <= 2; seq++ {
			ev := &TaskEvent{TaskID: task.TaskID, Seq: seq, Kind: "progress", PayloadJSON: json.RawMessage(`{}`)}
			if err := d.AppendTaskEvent(ctx, tx, ev); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO worktree_leases (project_id, task_id, worktree_path, acquired_at)
			VALUES (?, ?, ?, ?)`, p.ProjectID, task.TaskID, `C:\worktrees\task`, 1)
		return err
	})
	if n := countRows(t, d.ReadDB(), `SELECT COUNT(*) FROM task_events`); n != 2 {
		t.Errorf("前置数据不对: task_events = %d, want 2", n)
	}
	if n := countRows(t, d.ReadDB(), `SELECT COUNT(*) FROM worktree_leases`); n != 1 {
		t.Errorf("前置数据不对: worktree_leases = %d, want 1", n)
	}
	mustWrite(t, d, func(tx *sql.Tx) error { return d.DeleteTask(ctx, tx, task.TaskID) })
	if _, err := d.GetTask(ctx, task.TaskID); !errors.Is(err, ErrNotFound) {
		t.Errorf("删除后应当返回 ErrNotFound，实际: %v", err)
	}
	for _, table := range []string{"task_events", "worktree_leases"} {
		if n := countRows(t, d.ReadDB(), "SELECT COUNT(*) FROM "+table); n != 0 {
			t.Errorf("删除任务后 %s = %d, want 0（应级联删除）", table, n)
		}
	}
	// seedChain 建的另一个任务不受影响
	if n := countRows(t, d.ReadDB(), `SELECT COUNT(*) FROM tasks`); n != 1 {
		t.Errorf("tasks = %d, want 1（无关任务应保留）", n)
	}
	err = d.WriteTx(ctx, func(tx *sql.Tx) error { return d.DeleteTask(ctx, tx, task.TaskID) })
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("重复删除应当返回 ErrNotFound，实际: %v", err)
	}
}

func TestTaskEvents(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	_, _, task := seedChain(t, d)

	// 乱序写入，读出来必须按 seq 升序
	mustWrite(t, d, func(tx *sql.Tx) error {
		for _, e := range []*TaskEvent{
			{TaskID: task.TaskID, Seq: 3, Kind: "finished", PayloadJSON: json.RawMessage(`{"step":3}`)},
			{TaskID: task.TaskID, Seq: 1, Kind: "stage_changed", PayloadJSON: json.RawMessage(`{"step":1}`), CreatedAt: 42},
			{TaskID: task.TaskID, Seq: 2, Kind: "progress", PayloadJSON: json.RawMessage(`{"step":2}`)},
		} {
			if err := d.AppendTaskEvent(ctx, tx, e); err != nil {
				return err
			}
		}
		return nil
	})
	seqs := func(after int64) string {
		t.Helper()
		events, err := d.ListTaskEvents(ctx, task.TaskID, after)
		if err != nil {
			t.Fatalf("ListTaskEvents(after=%d): %v", after, err)
		}
		parts := make([]string, 0, len(events))
		for _, e := range events {
			parts = append(parts, fmt.Sprintf("%d:%s:%s", e.Seq, e.Kind, e.PayloadJSON))
		}
		return strings.Join(parts, " | ")
	}
	if got := seqs(0); got != `1:stage_changed:{"step":1} | 2:progress:{"step":2} | 3:finished:{"step":3}` {
		t.Errorf("全部事件 = %q", got)
	}
	if got := seqs(1); got != `2:progress:{"step":2} | 3:finished:{"step":3}` {
		t.Errorf("seq > 1 的事件 = %q", got)
	}
	if got := seqs(3); got != "" {
		t.Errorf("seq > 3 的事件 = %q, want 空", got)
	}
	// 调用方指定的时间戳被原样保留
	if events, err := d.ListTaskEvents(ctx, task.TaskID, 0); err != nil || events[0].CreatedAt != 42 {
		t.Errorf("CreatedAt 未保留: %+v, err=%v", events, err)
	}

	// 同一任务内 seq 重复：主键拒绝
	err := d.WriteTx(ctx, func(tx *sql.Tx) error {
		return d.AppendTaskEvent(ctx, tx, &TaskEvent{TaskID: task.TaskID, Seq: 1, Kind: "progress", PayloadJSON: json.RawMessage(`{}`)})
	})
	if !errors.Is(err, sqlite3.ErrConstraint) {
		t.Errorf("重复 seq 应当被主键约束拒绝，实际: %v", err)
	}
	// 引用不存在的任务：外键拒绝
	err = d.WriteTx(ctx, func(tx *sql.Tx) error {
		return d.AppendTaskEvent(ctx, tx, &TaskEvent{TaskID: "no-such-task", Seq: 1, Kind: "progress", PayloadJSON: json.RawMessage(`{}`)})
	})
	if !errors.Is(err, sqlite3.ErrConstraintForeignKey) {
		t.Errorf("引用不存在的任务应当被外键拦截，实际: %v", err)
	}
	// 入口校验
	for i, bad := range []*TaskEvent{
		{Seq: 9, Kind: "progress", PayloadJSON: json.RawMessage(`{}`)},    // 缺 TaskID
		{TaskID: task.TaskID, Seq: 9, PayloadJSON: json.RawMessage(`{}`)}, // 缺 Kind
		{TaskID: task.TaskID, Seq: 9, Kind: "progress"},                   // 缺 PayloadJSON
		{TaskID: task.TaskID, Seq: 9, Kind: "progress", PayloadJSON: json.RawMessage(`{bad`)},
		{TaskID: task.TaskID, Seq: 0, Kind: "progress", PayloadJSON: json.RawMessage(`{}`)}, // seq 必须从 1 开始
	} {
		err := d.WriteTx(ctx, func(tx *sql.Tx) error { return d.AppendTaskEvent(ctx, tx, bad) })
		if err == nil {
			t.Errorf("非法事件 #%d 应当报错", i)
		}
	}
}

// 删除项目会沿外键级联删掉它的从属记录与 artifacts 索引行；不属于该项目的原件不受影响。
func TestDeleteProject_Cascades(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	p, r, task := seedChain(t, d)
	s := &Session{ProjectID: p.ProjectID, RevisionID: r.RevisionID, Mode: "coding", Role: "main", PISessionPath: `C:\main.jsonl`}
	mustWrite(t, d, func(tx *sql.Tx) error {
		if err := d.CreateSession(ctx, tx, s); err != nil {
			return err
		}
		for seq := int64(1); seq <= 2; seq++ {
			ev := &TaskEvent{TaskID: task.TaskID, Seq: seq, Kind: "progress", PayloadJSON: json.RawMessage(`{}`)}
			if err := d.AppendTaskEvent(ctx, tx, ev); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO worktree_leases (project_id, task_id, worktree_path, acquired_at)
			VALUES (?, ?, ?, ?)`, p.ProjectID, task.TaskID, `C:\worktrees\task`, 1)
		return err
	})
	scoped, err := d.PutArtifact(ctx, p.ProjectID, "log", []byte("项目内原件"), true)
	if err != nil {
		t.Fatal(err)
	}
	global, err := d.PutArtifact(ctx, "", "log", []byte("全局原件"), false)
	if err != nil {
		t.Fatal(err)
	}

	mustWrite(t, d, func(tx *sql.Tx) error { return d.DeleteProject(ctx, tx, p.ProjectID) })

	for _, table := range []string{"projects", "revisions", "sessions", "tasks", "task_events", "worktree_leases"} {
		if n := countRows(t, d.ReadDB(), "SELECT COUNT(*) FROM "+table); n != 0 {
			t.Errorf("删除项目后 %s = %d, want 0", table, n)
		}
	}
	if _, err := d.GetArtifact(ctx, scoped.ArtifactID); !errors.Is(err, ErrArtifactNotFound) {
		t.Errorf("项目的 artifacts 索引行应随级联删除，实际: %v", err)
	}
	if body, _, err := d.ReadArtifact(ctx, global.ArtifactID); err != nil || string(body) != "全局原件" {
		t.Errorf("不属于该项目的原件不应受影响: %q, err=%v", body, err)
	}
	// 现状记录：索引行没了，磁盘上的原件文件还在（回收交给后续的清理机制）。
	if _, err := os.Stat(filepath.Join(d.artifactDir, filepath.FromSlash(scoped.StoragePath))); err != nil {
		t.Errorf("项目删除不应删除磁盘原件，实际文件没了: %v", err)
	}
}
