// Command demo 演示两个真实场景：
//
//	go run ./cmd/demo cache   # 场景1：设备信息缓存（Cache-Aside）
//	go run ./cmd/demo status  # 场景2：状态批量同步（Stream + Worker）
//
// 默认连 192.168.1.4（Mac mini 上的 Docker）。可用环境变量覆盖：
//	REDIS_ADDR=127.0.0.1:6379  MYSQL_DSN='lab:lab123456@tcp(...)/devicelab?...'
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/redis/go-redis/v9"

	"redislab/internal/cache"
	"redislab/internal/db"
	"redislab/internal/model"
	"redislab/internal/status"
)

const (
	defaultRedisAddr = "192.168.1.4:6379"
	defaultMySQLDSN  = "lab:lab123456@tcp(192.168.1.4:3306)/devicelab?charset=utf8mb4&parseTime=True&loc=Local"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Println("用法: go run ./cmd/demo cache|status")
		os.Exit(1)
	}
	redisAddr := env("REDIS_ADDR", defaultRedisAddr)
	dsn := env("MYSQL_DSN", defaultMySQLDSN)

	rdb := redis.NewClient(&redis.Options{Addr: redisAddr, DialTimeout: 3 * time.Second})
	ctx := context.Background()
	if err := rdb.Ping(ctx).Err(); err != nil {
		log.Fatalf("连接 Redis(%s) 失败: %v", redisAddr, err)
	}
	store, err := db.Open(dsn)
	if err != nil {
		log.Fatalf("连接 MySQL 失败: %v", err)
	}

	switch os.Args[1] {
	case "cache":
		demoCache(ctx, rdb, store)
	case "status":
		demoStatus(ctx, rdb, store)
	default:
		log.Fatalf("未知场景: %s", os.Args[1])
	}
}

func demoCache(ctx context.Context, rdb *redis.Client, store *db.Store) {
	fmt.Println("=== 场景1：设备基本信息缓存（Cache-Aside）===")
	dev := model.Device{ID: "demo-d1", Name: "演示传感器", Model: "X100", TenantID: "t1", Version: 1}
	_ = store.SeedDevice(dev)
	c := cache.NewDeviceCache(rdb, store)
	_ = c.Invalidate(ctx, dev.ID) // 清掉旧缓存，保证演示从冷启动开始

	for i := 1; i <= 3; i++ {
		d, fromCache, err := c.Get(ctx, dev.ID)
		if err != nil {
			log.Fatalf("读取失败: %v", err)
		}
		src := "回源MySQL"
		if fromCache {
			src = "命中Redis"
		}
		fmt.Printf("第%d次读: %s, 设备名=%s\n", i, src, d.Name)
	}

	// 更新：先写库再删缓存
	updated := dev
	updated.Name = "演示传感器-改名"
	updated.Version = 2
	if err := c.Update(ctx, updated); err != nil {
		log.Fatalf("更新失败: %v", err)
	}
	fmt.Println("已更新设备名（DB 已写、缓存已删）")

	d, fromCache, _ := c.Get(ctx, dev.ID)
	fmt.Printf("更新后再读: fromCache=%v, 设备名=%s\n", fromCache, d.Name)
}

func demoStatus(ctx context.Context, rdb *redis.Client, store *db.Store) {
	fmt.Println("=== 场景2：设备状态批量同步（Stream + Worker）===")
	w := status.NewWriter(rdb)
	batch := 100
	for i := 0; i < batch; i++ {
		// 模拟 100 次上报，但只有 3 台设备 → 应合并成 3 次 DB 写入
		devID := fmt.Sprintf("dev-%d", i%3)
		_ = w.Report(ctx, model.DeviceState{
			DeviceID: devID, Status: "online", Value: fmt.Sprintf("v%d", i),
			Timestamp: time.Now().UnixMilli() + int64(i),
		})
	}
	fmt.Printf("已上报 %d 条状态到 Redis Stream\n", batch)

	worker := status.NewWorker(rdb, store, "demo-consumer", 200, 100*time.Millisecond)
	if err := worker.DrainOnce(ctx); err != nil {
		log.Fatalf("批量落库失败: %v", err)
	}
	fmt.Println("Worker 已批量合并落库（3 台设备 → 3 条记录）")

	for _, id := range []string{"dev-0", "dev-1", "dev-2"} {
		if st, err := store.GetState(id); err == nil {
			fmt.Printf("MySQL 中 %s 最新状态: %s @%d\n", id, st.Value, st.Timestamp)
		}
	}
	pending, _ := status.PendingCount(ctx, rdb)
	fmt.Printf("PEL 积压消息数: %d（0 表示全部确认）\n", pending)
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
