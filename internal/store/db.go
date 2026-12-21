// Package store 是 Yuanjian 的唯一真相源：SQLite 单写多读连接管理、Schema 迁移、
// Artifact 原件仓与基础仓储。
//
// 本包以 CGO 方式内嵌 SQLite，构建与测试都需要：
//
//	CGO_ENABLED=1 go build -tags "sqlite_fts5 sqlite_json" ./...
package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	// 驱动以 CGO 方式内嵌 SQLite。PRAGMA 通过 DSN 参数下发，
	// 驱动会在每个新物理连接上执行，连接池换连接时设置不会丢。
	_ "github.com/mattn/go-sqlite3"
)

const (
	dbFileName       = "yuanjian.db"
	artifactsDirName = "artifacts"

	// writerMaxOpen：写通道只有一个物理连接，这是“单写”的根本保证。
	writerMaxOpen = 1
	// readerMaxOpen：读池并发上限；WAL 模式下读不阻塞写。
	readerMaxOpen = 8

	// defaultBusyTimeoutMs：遇到锁冲突时 SQLite 在内部最多等待的毫秒数（规格 04 定为 5000）。
	// 它只用来应对进程外的写者（例如用户用数据库工具打开了同一个库）；
	// 进程内的写入走单写通道，根本不会相互冲突。
	defaultBusyTimeoutMs = 5000
)

// DB 持有一个数据目录的全部连接：一条单写通道加一个只读连接池。
//
// 所有写入必须经 WriteTx；ReadDB 返回的读池以只读方式打开，物理上无法写入。
type DB struct {
	writer *sql.DB
	reader *sql.DB

	// mu 让并发的 WriteTx 调用方在进入 database/sql 之前就排成一队。
	mu sync.Mutex

	// artifactMu 把“原件改名到位”与“打开原件读取”互斥开。内容寻址的原件一旦就位就永不覆盖：
	// Windows 上覆盖正被读取的文件会失败；而且改名落地后的极短瞬间，文件还无法被普通方式打开
	//（共享冲突），不互斥的话并发读者会读到打开失败。
	artifactMu sync.Mutex

	dataDir     string
	artifactDir string
}

// Open 打开（必要时创建）dataDir 下的数据库：自动建目录、校验 WAL 与 foreign_keys=ON、执行迁移。
// 任一步失败都会返回错误，并释放已经打开的连接。
func Open(dataDir string) (*DB, error) {
	return open(dataDir, defaultBusyTimeoutMs)
}

// open 是 Open 的实现；busy_timeout 单独成参数，是为了让测试能把它调成 0 做对照实验。
func open(dataDir string, busyTimeoutMs int) (*DB, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("store: dataDir must not be empty")
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("store: resolve dataDir %q: %w", dataDir, err)
	}
	d := &DB{
		dataDir:     abs,
		artifactDir: filepath.Join(abs, artifactsDirName),
	}
	if err := os.MkdirAll(d.artifactDir, 0o755); err != nil {
		return nil, fmt.Errorf("store: create data dir: %w", err)
	}
	dbPath := filepath.Join(abs, dbFileName)
	ctx := context.Background()

	// 任何一步失败都不留半开的连接：Windows 上残留的文件句柄会让整个目录无法删除。
	opened := false
	defer func() {
		if !opened {
			_ = d.Close()
		}
	}()

	d.writer, err = sql.Open("sqlite3", writerDSN(dbPath, busyTimeoutMs))
	if err != nil {
		return nil, fmt.Errorf("store: open writer: %w", err)
	}
	d.writer.SetMaxOpenConns(writerMaxOpen)
	d.writer.SetMaxIdleConns(writerMaxOpen)
	// Ping 会真正建立第一个连接，让路径或权限问题在这里就暴露出来。
	if err := d.writer.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("store: open %s: %w", dbPath, err)
	}

	d.reader, err = sql.Open("sqlite3", readerDSN(dbPath, busyTimeoutMs))
	if err != nil {
		return nil, fmt.Errorf("store: open reader: %w", err)
	}
	d.reader.SetMaxOpenConns(readerMaxOpen)

	if err := d.checkFTS5(ctx); err != nil {
		return nil, err
	}
	if err := d.verifyPragmas(ctx); err != nil {
		return nil, err
	}
	migs, err := loadMigrations()
	if err != nil {
		return nil, err
	}
	if err := d.migrate(ctx, migs); err != nil {
		return nil, err
	}
	opened = true
	return d, nil
}

// Close 关闭全部连接。先关读池、最后关写连接：
// 写连接是最后一个关闭时，SQLite 会把 WAL 合并回主库文件并清理 -wal/-shm。
func (d *DB) Close() error {
	var errs []error
	if d.reader != nil {
		errs = append(errs, d.reader.Close())
	}
	if d.writer != nil {
		errs = append(errs, d.writer.Close())
	}
	return errors.Join(errs...)
}

// ReadDB 返回只读连接池，供并发查询使用。连接以 mode=ro 打开，任何写入都会失败。
func (d *DB) ReadDB() *sql.DB {
	return d.reader
}

// WriteTx 在唯一的写连接上执行一个事务：fn 返回 nil 则提交，返回错误或 panic 则回滚。
//
// 约束：
//   - fn 内不得再调用 WriteTx，否则会永久等待唯一的那把锁（死锁）；
//     需要多步写入时，把它们放进同一个 fn。
//   - fn 内不得等待外部 I/O（模型请求、容器命令、MinGit、人工审批）：
//     它独占整条写通道，等待期间其他所有写入都会排队。
func (d *DB) WriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return writeTx(ctx, d.writer.BeginTx, fn)
}

// WriteDurableTx 在同一条 SQLite 写通道上同步提交，用于涉及文件替换的审批记录。
func (d *DB) WriteDurableTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	conn, err := d.writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA synchronous = FULL`); err != nil {
		return err
	}
	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA synchronous = NORMAL`); err != nil {
			log.Printf("store: discard writer after synchronous reset failed: %v", err)
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	return writeTx(ctx, conn.BeginTx, fn)
}

func writeTx(ctx context.Context, begin func(context.Context, *sql.TxOptions) (*sql.Tx, error), fn func(tx *sql.Tx) error) error {
	if fn == nil {
		return errors.New("store: WriteTx: fn is nil")
	}

	// 写连接的 DSN 带 _txlock=immediate：BEGIN 时就拿到写锁，
	// 避免“先读后写”期间被进程外的写者插队而得到 SQLITE_BUSY_SNAPSHOT。
	tx, err := begin(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin write tx: %w", err)
	}
	// 兜底回滚：fn panic 或 Commit 失败时也要把唯一的写连接还回连接池，
	// 否则此后所有写入都会永久阻塞。已提交后再 Rollback 只会返回 ErrTxDone，可忽略。
	defer tx.Rollback()

	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit write tx: %w", err)
	}
	return nil
}

// CheckIntegrity 运行 SQLite 自检（PRAGMA integrity_check），结构正常时返回 nil。
// 它走读连接，不占用写通道；只检查数据库文件本身，不核验 artifacts/ 下的原件。
func (d *DB) CheckIntegrity(ctx context.Context) error {
	var result string
	if err := d.ReadDB().QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return fmt.Errorf("store: integrity_check: %w", err)
	}
	if !strings.EqualFold(result, "ok") {
		return fmt.Errorf("store: integrity_check: %s", result)
	}
	return nil
}

// checkFTS5 在迁移之前确认本构建带 FTS5，否则报错信息比“no such module: fts5”更可操作。
func (d *DB) checkFTS5(ctx context.Context) error {
	var enabled int
	err := d.writer.QueryRowContext(ctx, "SELECT sqlite_compileoption_used('ENABLE_FTS5')").Scan(&enabled)
	if err != nil {
		return fmt.Errorf("store: probe FTS5: %w", err)
	}
	if enabled != 1 {
		return errors.New(`store: SQLite was built without FTS5; build with -tags "sqlite_fts5 sqlite_json"`)
	}
	return nil
}

// verifyPragmas 实测确认两件事真的生效了：库处于 WAL 模式；两条通道的连接都开着外键约束。
func (d *DB) verifyPragmas(ctx context.Context) error {
	type pool struct {
		name string
		db   *sql.DB
	}
	for _, p := range []pool{{"writer", d.writer}, {"reader", d.reader}} {
		var journalMode string
		if err := p.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
			return fmt.Errorf("store: %s: read journal_mode: %w", p.name, err)
		}
		if !strings.EqualFold(journalMode, "wal") {
			return fmt.Errorf("store: %s: journal_mode is %q, want wal", p.name, journalMode)
		}
		var foreignKeys int
		if err := p.db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
			return fmt.Errorf("store: %s: read foreign_keys: %w", p.name, err)
		}
		if foreignKeys != 1 {
			return fmt.Errorf("store: %s: foreign_keys is %d, want 1", p.name, foreignKeys)
		}
	}
	return nil
}

// writerDSN 用普通路径（不做百分号转义，中文、空格、#、% 原样保留）。
func writerDSN(dbPath string, busyTimeoutMs int) string {
	return dbPath + fmt.Sprintf(
		"?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=%d&_foreign_keys=1&_txlock=immediate",
		busyTimeoutMs)
}

// readerDSN 用 file: URI 的 mode=ro 打开，读连接因此物理只读。
func readerDSN(dbPath string, busyTimeoutMs int) string {
	return sqliteFileURI(dbPath) + fmt.Sprintf("?mode=ro&_busy_timeout=%d&_foreign_keys=1", busyTimeoutMs)
}

// sqliteFileURI 把本机绝对路径转成 SQLite 的 file: URI。
// 除字母、数字和 -._~ 之外的每个字节都做百分号编码，斜杠也不例外：
// 这样以 // 开头的路径不会被当成 URI 的 authority 段吞掉，中文、空格、#、% 也都安全。
func sqliteFileURI(path string) string {
	p := filepath.ToSlash(path)
	var b strings.Builder
	b.Grow(len(p) + 16)
	b.WriteString("file:")
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '.', c == '_', c == '~':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
