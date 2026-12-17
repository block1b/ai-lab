// stage5/main.go — CLI 入口。
//
// 运行（在 go-lab 目录）：
//
//	go run ./stage5 --selftest                 # 离线自测，零成本
//	go test ./stage5 -v                        # 单元测试，零成本
//	go run ./stage5 --thread u1 "分析2024年营收增长和风险"   # 真实调用，需有效 Key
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
	flagSelftest = flag.Bool("selftest", false, "离线自测，零成本")
	flagThread   = flag.String("thread", "default", "会话 thread_id")
	flagBudget   = flag.Int("budget", 3000, "单次上下文 token 预算")
	flagRetry    = flag.Int("retry", 1, "结构化校验失败重试次数")
)

func main() {
	flag.Parse()
	if *flagSelftest {
		if selfTest() {
			fmt.Println("stage5 ReAct 生产实现自测：PASS")
			return
		}
		fmt.Println("stage5 ReAct 生产实现自测：FAIL")
		os.Exit(1)
	}

	question := strings.TrimSpace(strings.Join(flag.Args(), " "))
	if question == "" {
		fmt.Fprintln(os.Stderr, "用法：go run ./stage5 [--thread u1] [--budget 3000] \"问题\"")
		os.Exit(1)
	}

	rc := runConfig{
		Store:    newSessionStore(defaultWindowTurns),
		Budget:   Budget{MaxTokens: *flagBudget, Counter: runeCounter{}},
		Selector: bm25Selector{TopK: 3},
		Usage:    &usageAccum{},
	}
	start := time.Now()
	ans, trace, err := run(context.Background(), rc, *flagThread, question, *flagRetry)
	if err != nil {
		fmt.Fprintf(os.Stderr, "运行失败: %v\n", err)
		printTrace(trace)
		os.Exit(1)
	}
	b, _ := json.MarshalIndent(ans, "", "  ")
	fmt.Println(string(b))
	printTrace(trace)
	fmt.Printf("[elapsed] %s\n", time.Since(start))
}

func printTrace(t *RunTrace) {
	fmt.Printf("[trace] run=%s steps=%d\n", t.RunID, len(t.snapshot()))
	for _, s := range t.snapshot() {
		flag := ""
		if s.Cached {
			flag = " cached"
		}
		if s.Error != "" {
			fmt.Printf("  - %s args=%q %s err=%s\n", s.Name, s.Args, s.Duration, s.Error)
		} else {
			fmt.Printf("  - %s args=%q %s%s\n", s.Name, s.Args, s.Duration, flag)
		}
	}
	p, c, n := t.Usage.snapshot()
	fmt.Printf("[usage] prompt=%d completion=%d calls=%d\n", p, c, n)
}
