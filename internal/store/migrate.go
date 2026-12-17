package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

var (
	// ErrMigrationChecksum：数据库里已应用的迁移，与本构建内嵌的同版本文件内容不一致。
	ErrMigrationChecksum = errors.New("store: applied migration checksum mismatch")
	// ErrMigrationUnknown：数据库应用过本构建不认识的迁移版本，通常是旧构建打开了新库。
	ErrMigrationUnknown = errors.New("store: applied migration missing from this build")
)

// migration 是一个内嵌的迁移文件；version 取自文件名前缀（001_init.sql → 1）。
type migration struct {
	version  int64
	name     string
	sql      string
	checksum string
}

// loadMigrations 读取内嵌的 migrations/*.sql，按版本号升序返回。
func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("store: read embedded migrations: %w", err)
	}
	var migs []migration
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".sql") {
			continue
		}
		num, _, ok := strings.Cut(strings.TrimSuffix(name, ".sql"), "_")
		version, err := strconv.ParseInt(num, 10, 64)
		if !ok || err != nil || version < 1 {
			return nil, fmt.Errorf("store: invalid migration file name %q", name)
		}
		raw, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return nil, fmt.Errorf("store: read embedded migration %s: %w", name, err)
		}
		// 统一成 LF：git 的换行符转换不应让同一份迁移在不同机器上算出不同的校验和。
		body := strings.ReplaceAll(string(raw), "\r\n", "\n")
		migs = append(migs, migration{
			version:  version,
			name:     name,
			sql:      body,
			checksum: digestSHA256([]byte(body)),
		})
	}
	if len(migs) == 0 {
		return nil, errors.New("store: no embedded migrations")
	}
	sort.Slice(migs, func(i, j int) bool { return migs[i].version < migs[j].version })
	for i := 1; i < len(migs); i++ {
		if migs[i].version == migs[i-1].version {
			return nil, fmt.Errorf("store: duplicate migration version %d (%s, %s)",
				migs[i].version, migs[i-1].name, migs[i].name)
		}
	}
	return migs, nil
}

// migrate 在写通道内执行 migs 中所有尚未应用的迁移。整个过程在一个事务里：要么全部生效，要么全部回滚。
//
// 重启幂等靠两点：已应用的版本直接跳过；已应用版本的校验和必须与给定文件一致，
// 否则说明有人改过旧迁移，此时拒绝启动而不是让不同用户的库悄悄分叉。
func (d *DB) migrate(ctx context.Context, migs []migration) error {
	byVersion := make(map[int64]migration, len(migs))
	for _, m := range migs {
		byVersion[m.version] = m
	}

	return d.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
			version    INTEGER PRIMARY KEY,
			name       TEXT NOT NULL,
			checksum   TEXT NOT NULL,
			applied_at INTEGER NOT NULL
		)`); err != nil {
			return fmt.Errorf("store: create schema_migrations: %w", err)
		}

		rows, err := tx.QueryContext(ctx, `SELECT version, checksum FROM schema_migrations ORDER BY version`)
		if err != nil {
			return fmt.Errorf("store: read schema_migrations: %w", err)
		}
		applied := make(map[int64]string)
		for rows.Next() {
			var version int64
			var checksum string
			if err := rows.Scan(&version, &checksum); err != nil {
				rows.Close()
				return fmt.Errorf("store: scan schema_migrations: %w", err)
			}
			applied[version] = checksum
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("store: read schema_migrations: %w", err)
		}
		rows.Close()

		// 先校验已应用的版本，再动任何结构。
		for version, checksum := range applied {
			m, known := byVersion[version]
			if !known {
				return fmt.Errorf("%w: version %d", ErrMigrationUnknown, version)
			}
			if m.checksum != checksum {
				return fmt.Errorf("%w: %s was modified after it was applied", ErrMigrationChecksum, m.name)
			}
		}

		for _, m := range migs {
			if _, done := applied[m.version]; done {
				continue
			}
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				return fmt.Errorf("store: apply migration %s: %w", m.name, err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, checksum, applied_at)
				VALUES (?, ?, ?, ?)`, m.version, m.name, m.checksum, nowMillis()); err != nil {
				return fmt.Errorf("store: record migration %s: %w", m.name, err)
			}
		}
		return nil
	})
}
