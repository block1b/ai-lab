// plan/checkpoint_sql.go — CheckpointStore 的 SQL 实现：MySQL（生产）与 SQLite（本地/单机）。
//
// 与 Cache 的职责不同：这里是 run 级状态，决定续跑正确性，不能丢。
//
// 保存语义是「读-合并-条件写」的乐观锁（CAS），不是整体覆盖：
//   1. Load 当前快照（含 version）；
//   2. 校验 Question 一致，Steps/Question 以首次固化值为准；
//   3. 把本次 Done 合并进去（同 stepID 以本次为准）；
//   4. UPDATE ... WHERE run_id = ? AND version = ?；RowsAffected=0 说明有人抢先写了，
//      重读重试。这样同一 run 内同层并发步骤、以及跨进程抢同一 runID，
//      各自完成的步骤都不会互相覆盖。
//
// MySQL 与 SQLite 的 UPDATE ... WHERE 语法一致，无需方言分支。
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	snap := &StepSnapshot{RunID: runID, Question: question, Version: version}
	if err := json.Unmarshal([]byte(stepsJSON), &snap.Steps); err != nil {
		return nil, fmt.Errorf("steps_json 损坏(%s): %w", runID, err)
	}
	if err := json.Unmarshal([]byte(doneJSON), &snap.Done); err != nil {
		return nil, fmt.Errorf("done_json 损坏(%s): %w", runID, err)
	}
	return snap, nil
}

// casMaxAttempts CAS 冲突重试上限；同层并发步骤 + 进程数通常远小于此值。
const casMaxAttempts = 16

// errCASConflict 冲突重试耗尽（极少发生，通常意味着并发写远超预期）。
var errCASConflict = errors.New("断点保存 CAS 冲突重试耗尽")

// Save 用乐观锁合并写入：读最新 → 校验 → 合并 Done → 条件更新 → 冲突重试。
// 不是整体覆盖，因此同一 run 的同层并发步骤、以及跨进程写同一 runID 都不会丢结果。
func (s *sqlCheckpoint) Save(ctx context.Context, snap *StepSnapshot) error {
	if snap == nil || snap.RunID == "" {
		return fmt.Errorf("快照为空或缺少 runID")
	}
	if _, err := json.Marshal(snap.Done); err != nil {
		return err
	}

	for attempt := 0; attempt < casMaxAttempts; attempt++ {
		cur, err := s.Load(ctx, snap.RunID)
		if err != nil {
			return err
		}
		if cur == nil {
			// 首次写入：Steps / Question 由本次固化。若被别的进程抢先插入，
			// insertIfAbsent 返回 false，下一轮自动走合并路径。
			inserted, err := s.insertIfAbsent(ctx, snap)
			if err != nil {
				return err
			}
			if inserted {
				return nil
			}
			continue
		}

		// 同一 runID 不能承载两个问题——与 planNode 的校验保持一致。
		if cur.Question != "" && snap.Question != "" && cur.Question != snap.Question {
			return fmt.Errorf("runID %q 已绑定问题 %q，不能改存 %q", snap.RunID, cur.Question, snap.Question)
		}

		// 合并：Steps / Question 保留首次固化值；Done 逐项合并，同 stepID 以本次为准。
		merged := cloneSnapshot(cur)
		if merged.Done == nil {
			merged.Done = make(map[string]*StepResult)
		}
		for id, r := range snap.Done {
			if r == nil {
				continue
			}
			cp := *r
			merged.Done[id] = &cp
		}
		if len(merged.Steps) == 0 && len(snap.Steps) > 0 {
			merged.Steps = append([]Step(nil), snap.Steps...)
		}
		if merged.Question == "" && snap.Question != "" {
			merged.Question = snap.Question
		}
		stepsJSON, err := json.Marshal(merged.Steps)
		if err != nil {
			return err
		}
		doneJSON, err := json.Marshal(merged.Done)
		if err != nil {
			return err
		}

		// CAS：只有数据库里的版本仍是刚读到的 cur.Version 才写入。
		r, err := s.db.ExecContext(ctx, fmt.Sprintf(
			"UPDATE %s SET question=?, steps_json=?, done_json=?, version=version+1, updated_at=? "+
				"WHERE run_id=? AND version=?", s.table),
			merged.Question, string(stepsJSON), string(doneJSON),
			time.Now().UnixNano(), snap.RunID, cur.Version)
		if err != nil {
			return err
		}
		n, err := r.RowsAffected()
		if err != nil {
			return err
		}
		if n == 1 {
			return nil
		}
		// n == 0：有人抢先更新了，重读重试并合并它的结果。
	}
	return fmt.Errorf("%w: %s（%d 次）", errCASConflict, snap.RunID, casMaxAttempts)
}

// insertIfAbsent 首次插入（version=1）。返回 false 表示 runID 已被占用，
// 调用方应重读快照走条件更新路径，避免覆盖先写者。
func (s *sqlCheckpoint) insertIfAbsent(ctx context.Context, snap *StepSnapshot) (bool, error) {
	stepsJSON, err := json.Marshal(snap.Steps)
	if err != nil {
		return false, err
	}
	doneJSON, err := json.Marshal(snap.Done)
	if err != nil {
		return false, err
	}
	now := time.Now().UnixNano()
	var query string
	if s.dialect == dialectMySQL {
		// run_id=run_id 是空更新：行已存在时 RowsAffected=0，用于判断是否抢先插入。
		query = fmt.Sprintf(`INSERT INTO %s (run_id, question, steps_json, done_json, version, updated_at)
			VALUES (?, ?, ?, ?, 1, ?) ON DUPLICATE KEY UPDATE run_id=run_id`, s.table)
	} else {
		query = fmt.Sprintf(`INSERT INTO %s (run_id, question, steps_json, done_json, version, updated_at)
			VALUES (?, ?, ?, ?, 1, ?) ON CONFLICT(run_id) DO NOTHING`, s.table)
	}
	r, err := s.db.ExecContext(ctx, query, snap.RunID, snap.Question,
		string(stepsJSON), string(doneJSON), now)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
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
