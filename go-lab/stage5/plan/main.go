// plan/main.go — CLI 入口。
//
// 运行（在 go-lab 目录）：
//
//	go run ./stage5/plan --selftest               # 离线自测，零成本
//	go test ./stage5/plan -v                      # 单元测试，零成本
//	go run ./stage5/plan --run r1 "分析2024年营收增长和风险"   # 真实调用，需有效 Key
//
// --run 同时是 checkpoint key：kill 进程后用同一个 --run 重跑会从断点续跑。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

var (
	flagSelftest   = flag.Bool("selftest", false, "离线自测，零成本")
	flagRunID      = flag.String("run", "", "runID（checkpoint key），留空则按时间戳生成")
	flagCPDriver   = flag.String("cp-driver", "mem", "断点存储: mem / file / sqlite / mysql")
	flagCPDir      = flag.String("cp", "", "file 断点目录 / sqlite DSN / mysql DSN")
	flagCache      = flag.String("cache", "mem", "工具缓存: mem / redis / off")
	flagRedisAddr  = flag.String("redis-addr", "127.0.0.1:6379", "Redis 地址")
	flagCacheTTL   = flag.Duration("cache-ttl", 5*time.Minute, "缓存有效期")
	flagRetry      = flag.Int("retry", 1, "规划解析失败重试次数")
)

// buildCheckpoint 按 driver 构造断点存储；SQL 连接在此处一次性建立。
func buildCheckpoint(driver, loc string) (CheckpointStore, error) {
	switch driver {
	case "mem", "":
		return newMemCheckpoint(), nil
	case "file":
		if loc == "" {
			loc = "./plan-checkpoints"
		}
		return newFileCheckpoint(loc)
	case "sqlite":
		if loc == "" {
			loc = "file:./plan.db?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
		}
		return openSQLiteCheckpoint(loc)
	case "mysql":
		if loc == "" {
			return nil, fmt.Errorf("mysql 需要 DSN，例如 user:pass@tcp(127.0.0.1:3306)/ai_lab?parseTime=true")
		}
		return openMySQLCheckpoint(loc)
	default:
		return nil, fmt.Errorf("未知 cp-driver: %s", driver)
	}
}

// buildCache 按 driver 构造工具缓存；Redis 连接失败直接报错，不静默降级到 mem
// （避免线上以为在用 Redis 实则退化为单进程缓存）。
func buildCache(driver, addr string) (ToolCache, error) {
	switch driver {
	case "mem", "":
		return newMemCache(1024), nil
	case "off":
		return nil, nil
	case "redis":
		return newRedisCache(addr, "", 0)
	default:
		return nil, fmt.Errorf("未知 cache: %s", driver)
	}
}

func main() {
	flag.Parse()
	if *flagSelftest {
		if planSelfTest() {
			fmt.Println("stage5 Plan 生产实现自测：PASS")
			return
		}
		fmt.Println("stage5 Plan 生产实现自测：FAIL")
		os.Exit(1)
	}

	question := strings.TrimSpace(strings.Join(flag.Args(), " "))
	if question == "" {
		fmt.Fprintln(os.Stderr, "用法：go run ./stage5/plan [--run r1] [--cp-driver mem|file|sqlite|mysql] [--cp DSN] [--cache mem|redis|off] \"问题\"")
		os.Exit(1)
	}
	runID := *flagRunID
	if runID == "" {
		runID = fmt.Sprintf("plan-%d", time.Now().UnixNano())
	}
	cp, err := buildCheckpoint(*flagCPDriver, *flagCPDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "checkpoint 初始化失败:", err)
		os.Exit(1)
	}
	cache, err := buildCache(*flagCache, *flagRedisAddr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "缓存初始化失败:", err)
		os.Exit(1)
	}
	rc, err := buildRunConfig(context.Background(), cp, cache)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer func() {
		if cache != nil {
			_ = cache.Close()
		}
		if c, ok := cp.(interface{ Close() error }); ok {
			_ = c.Close()
		}
	}()
	rc.CacheTTL = *flagCacheTTL
	rc.PlanRetry = *flagRetry
	started := time.Now()
	reply, trace, err := run(context.Background(), *rc, runID, question)
	if err != nil {
		fmt.Fprintf(os.Stderr, "运行失败: %v\n", err)
		printPlanTrace(trace)
		os.Exit(1)
	}
	b, _ := json.MarshalIndent(reply, "", "  ")
	fmt.Println(string(b))
	printPlanTrace(trace)
	fmt.Printf("[elapsed] %s\n", time.Since(started))
}

func printPlanTrace(t *PlanTrace) {
	if t == nil {
		return
	}
	fmt.Printf("[trace] run=%s events=%d parseFailures=%d\n", t.RunID, len(t.snapshot()), t.parseFailures())
	for _, e := range t.snapshot() {
		flag := ""
		if e.Cached {
			flag = " cached"
		}
		if e.Error != "" {
			fmt.Printf("  - %s/%s args=%q %s err=%s\n", e.Phase, e.Name, e.Args, e.Duration, e.Error)
		} else {
			fmt.Printf("  - %s/%s %s%s\n", e.Phase, e.Name, e.Duration, flag)
		}
	}
	p, c, n := t.Usage.snapshot()
	fmt.Printf("[usage] prompt=%d completion=%d calls=%d\n", p, c, n)
}
