package main

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

func TestSQLiteCheckpointRoundTrip(t *testing.T) {
	cp, err := openSQLiteCheckpoint("file:cp_test.db?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer cp.Close()
	ctx := context.Background()
	snap := &StepSnapshot{
		RunID: "sql-1", Question: "2024 营收",
		Steps: []Step{{ID: "s1", Tool: "get_metric", Args: `{"year":2024}`}},
		Done:  map[string]*StepResult{"s1": {StepID: "s1", Tool: "get_metric", Output: "12.8"}},
	}
	if err := cp.Save(ctx, snap); err != nil {
		t.Fatalf("Save 失败: %v", err)
	}
	got, err := cp.Load(ctx, "sql-1")
	if err != nil {
		t.Fatalf("Load 失败: %v", err)
	}
	if got == nil || got.Question != "2024 营收" || got.Done["s1"].Output != "12.8" || len(got.Steps) != 1 {
		t.Fatalf("回读内容不符: %+v", got)
	}
	if _, err := cp.Load(ctx, "not-exist"); err != nil {
		t.Fatalf("不存在 run 应返回 nil,nil，得到 %v", err)
	}
}

func TestSQLiteCheckpointUpsertVersion(t *testing.T) {
	cp, err := openSQLiteCheckpoint("file:cp_version_test.db?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	defer cp.Close()
	ctx := context.Background()
	base := &StepSnapshot{RunID: "v1", Steps: []Step{}, Done: map[string]*StepResult{}}
	if err := cp.Save(ctx, base); err != nil {
		t.Fatal(err)
	}
	base.Done["s1"] = &StepResult{StepID: "s1", Output: "done"}
	if err := cp.Save(ctx, base); err != nil {
		t.Fatalf("upsert 失败: %v", err)
	}
	var version int64
	if err := cp.db.QueryRowContext(ctx,
		"SELECT version FROM plan_checkpoints WHERE run_id = ?", "v1").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 2 {
		t.Fatalf("两次写入版本号应为 2，得到 %d", version)
	}
	got, _ := cp.Load(ctx, "v1")
	if got.Done["s1"] == nil {
		t.Fatal("upsert 后应保留最新 done")
	}
}

func TestSQLCheckpointPurge(t *testing.T) {
	cp, err := openSQLiteCheckpoint("file:cp_purge_test.db?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	defer cp.Close()
	ctx := context.Background()
	if err := cp.Save(ctx, &StepSnapshot{RunID: "old", Done: map[string]*StepResult{}}); err != nil {
		t.Fatal(err)
	}
	_, err = cp.db.ExecContext(ctx,
		"UPDATE plan_checkpoints SET updated_at = ? WHERE run_id = ?",
		time.Now().Add(-48*time.Hour).UnixNano(), "old")
	if err != nil {
		t.Fatal(err)
	}
	n, err := cp.Purge(ctx, 24*time.Hour)
	if err != nil || n != 1 {
		t.Fatalf("Purge 应删除 1 行，得到 n=%d err=%v", n, err)
	}
}

func TestSQLCheckpointRejectsBadConfig(t *testing.T) {
	if _, err := newSQLCheckpoint(nil, dialectMySQL, "t"); err == nil {
		t.Fatal("nil db 应报错")
	}
	db, _ := sql.Open("sqlite", ":memory:")
	defer db.Close()
	if _, err := newSQLCheckpoint(db, "oracle", "t"); err == nil {
		t.Fatal("未知方言应报错")
	}
	if _, err := newSQLCheckpoint(db, dialectSQLite, ""); err == nil {
		t.Fatal("空表名应报错")
	}
}

func TestBuildCheckpointDrivers(t *testing.T) {
	if _, err := buildCheckpoint("mem", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := buildCheckpoint("file", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := buildCheckpoint("sqlite", "file:cp_build_test.db?mode=memory&cache=shared"); err != nil {
		t.Fatal(err)
	}
	if _, err := buildCheckpoint("mysql", ""); err == nil {
		t.Fatal("mysql 缺 DSN 应报错")
	}
	if _, err := buildCheckpoint("weird", ""); err == nil {
		t.Fatal("未知 driver 应报错")
	}
}
