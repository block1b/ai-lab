// plan/checkpoint_sql.go — CheckpointStore 的 SQL 实现：MySQL（生产）与 SQLite（本地/单机）。
//
// 与 Cache 的职责不同：这里是 run 级状态，决定续跑正确性，不能丢。
// 两种方言共用一份 schema 与 CRUD，差异只有 UPSERT 语法和占位符：
//   - MySQL: INSERT ... ON DUPLICATE KEY UPDATE
//   - SQLite: INSERT ... ON CONFLICT(run_id) DO UPDATE SET
//
// 并发约定：同一个 runID 只允许一个执行者（调用方保证），每次 Save 写入的是累积的完整快照，
// 因此覆盖写是安全的；表里 version 字段仅做审计（每次 Save 自增），不做 CAS。
// 若将来要允许多进程抢同一个 run，需换成 SELECT ... FOR UPDATE 或加 CAS 条件。
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "modernc.org/sqlite"
)

// sqlDialect 决定 UPSERT 语法与建表字段类型。
type sqlDialect string

const (
	dialectMySQL  sqlDialect = "mysql"
	dialectSQLite sqlDialect = "sqlite"
)

type sqlCheckpoint struct {
	db      *sql.DB
	dialect sqlDialect
	table   string
}

// newSQLCheckpoint 接收已打开的 *sql.DB（连接参数由调用方控制，便于注入测试库）。
func newSQLCheckpoint(db *sql.DB, dialect sqlDialect, table string) (*sqlCheckpoint, error) {
	if db == nil || table == "" {
		return nil, fmt.Errorf("db 与表名不能为空")
	}
	if dialect != dialectMySQL && dialect != dialectSQLite {
		return nil, fmt.Errorf("不支持的方言: %s", dialect)
	}
	s := &sqlCheckpoint{db: db, dialect: dialect, table: table}
	if err := s.initSchema(); err != nil {
		return nil, err
	}
	return s, nil
}

// openSQLiteCheckpoint 打开本地 SQLite 文件（纯 Go 驱动，无 cgo）。
// DSN 建议带 busy_timeout 与 WAL：file:./plan.db?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)
func openSQLiteCheckpoint(dsn string) (*sqlCheckpoint, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite 写串行，单连接避免 database is locked
	s, err := newSQLCheckpoint(db, dialectSQLite, "plan_checkpoints")
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// openMySQLCheckpoint 打开 MySQL 连接池。
// DSN 示例：user:pass@tcp(127.0.0.1:3306)/ai_lab?parseTime=true&charset=utf8mb4
func openMySQLCheckpoint(dsn string) (*sqlCheckpoint, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(30 * time.Minute)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, err
	}
	s, err := newSQLCheckpoint(db, dialectMySQL, "plan_checkpoints")
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *sqlCheckpoint) initSchema() error {
	body := "run_id VARCHAR(128) PRIMARY KEY, question TEXT NOT NULL, steps_json TEXT NOT NULL, " +
		"done_json TEXT NOT NULL, version BIGINT NOT NULL, updated_at BIGINT NOT NULL"
	if s.dialect == dialectSQLite {
		body = "run_id TEXT PRIMARY KEY, question TEXT NOT NULL, steps_json TEXT NOT NULL, " +
			"done_json TEXT NOT NULL, version INTEGER NOT NULL, updated_at INTEGER NOT NULL"
	}
	_, err := s.db.Exec(fmt.Sprintf(
		"CREATE TABLE IF NOT EXISTS %s (%s)", s.table, body))
	if err != nil {
		return fmt.Errorf("建表失败: %w", err)
	}
	_, err = s.db.Exec(fmt.Sprintf(
		"CREATE INDEX IF NOT EXISTS idx_%s_updated ON %s(updated_at)", s.table, s.table))
	return err
}

func (s *sqlCheckpoint) Load(ctx context.Context, runID string) (*StepSnapshot, error) {
	var question, stepsJSON, doneJSON string
	var version, updated int64
	err := s.db.QueryRowContext(ctx, fmt.Sprintf(
		"SELECT question, steps_json, done_json, version, updated_at FROM %s WHERE run_id = ?", s.table),
		runID).Scan(&question, &stepsJSON, &doneJSON, &version, &updated)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	snap := &StepSnapshot{RunID: runID, Question: question}
	if err := json.Unmarshal([]byte(stepsJSON), &snap.Steps); err != nil {
		return nil, fmt.Errorf("steps_json 损坏(%s): %w", runID, err)
	}
	if err := json.Unmarshal([]byte(doneJSON), &snap.Done); err != nil {
		return nil, fmt.Errorf("done_json 损坏(%s): %w", runID, err)
	}
	return snap, nil
}

func (s *sqlCheckpoint) Save(ctx context.Context, snap *StepSnapshot) error {
	if snap == nil || snap.RunID == "" {
		return fmt.Errorf("快照为空或缺少 runID")
	}
	stepsJSON, err := json.Marshal(snap.Steps)
	if err != nil {
		return err
	}
	doneJSON, err := json.Marshal(snap.Done)
	if err != nil {
		return err
	}
	now := time.Now().UnixNano()
	var query string
	if s.dialect == dialectMySQL {
		query = fmt.Sprintf(`INSERT INTO %s (run_id, question, steps_json, done_json, version, updated_at)
			VALUES (?, ?, ?, ?, 1, ?)
			ON DUPLICATE KEY UPDATE question=VALUES(question), steps_json=VALUES(steps_json),
			done_json=VALUES(done_json), version=version+1, updated_at=VALUES(updated_at)`, s.table)
	} else {
		query = fmt.Sprintf(`INSERT INTO %s (run_id, question, steps_json, done_json, version, updated_at)
			VALUES (?, ?, ?, ?, 1, ?)
			ON CONFLICT(run_id) DO UPDATE SET question=excluded.question, steps_json=excluded.steps_json,
			done_json=excluded.done_json, version=%s.version+1, updated_at=excluded.updated_at`, s.table, s.table)
	}
	_, err = s.db.ExecContext(ctx, query, snap.RunID, snap.Question, string(stepsJSON), string(doneJSON), now)
	return err
}

// Purge 清理过期断点（运维接口，不在 CheckpointStore 里）。返回删除行数。
func (s *sqlCheckpoint) Purge(ctx context.Context, olderThan time.Duration) (int64, error) {
	cutoff := time.Now().Add(-olderThan).UnixNano()
	r, err := s.db.ExecContext(ctx,
		fmt.Sprintf("DELETE FROM %s WHERE updated_at < ?", s.table), cutoff)
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}

func (s *sqlCheckpoint) Close() error { return s.db.Close() }
