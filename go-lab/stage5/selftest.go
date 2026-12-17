// stage5/selftest.go — 离线自测，覆盖方案清单的可测项，零成本无需 Key。
package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/schema"
)

func selfTest() bool {
	ok := true
	check := func(name string, pass bool, detail string) {
		status := "OK"
		if !pass {
			ok = false
			status = "FAIL"
		}
		fmt.Printf("[%s] %s %s\n", status, name, detail)
	}

	// 1) 预算裁剪：system 保留，超限丢弃最早消息。
	b := Budget{MaxTokens: 20, Counter: runeCounter{}}
	msgs := []*schema.Message{
		schema.SystemMessage("系统提示四字"),
		schema.UserMessage(strings.Repeat("旧", 40)),
		schema.AssistantMessage(strings.Repeat("旧答", 40), nil),
		schema.UserMessage("新问题"),
	}
	trimmed := b.trim(msgs)
	check("预算裁剪", len(trimmed) < len(msgs) && trimmed[0].Role == schema.System && trimmed[len(trimmed)-1].Content == "新问题",
		fmt.Sprintf("%d→%d 条", len(msgs), len(trimmed)))

	// 1b) 读路径压缩：超预算时历史被事实抽取保留，而非直接丢弃。
	hist := []*schema.Message{
		schema.UserMessage("2023年营收10亿"),
		schema.AssistantMessage("结论增长10%", nil),
		schema.UserMessage("2024年营收12.8亿"),
		schema.AssistantMessage("结论增长28%，毛利率35%", nil),
	}
	built := buildContext(hist, 10, 8, runeCounter{})
	summaryText := ""
	for _, m := range built {
		if m.Role == schema.System {
			summaryText = m.Content
		}
	}
	check("压缩而非丢弃", summaryText != "" && strings.Contains(summaryText, "事实") && len(built) < len(hist)+1,
		fmt.Sprintf("摘要=%q 剩余=%d", truncate(summaryText, 50), len(built)))

	// 2) 去重键：参数顺序不同规范化后相同。
	k1 := callCacheKey("get_metric", `{"year":2024,"metric":"revenue"}`)
	k2 := callCacheKey("get_metric", `{"metric":"revenue","year":2024}`)
	check("去重键规范化", k1 == k2, k1[:12])

	// 3) 错误分级。
	check("错误分级", classify(fmt.Errorf("HTTP 429 rate limit")) == classTransient &&
		classify(fmt.Errorf("参数校验失败: year 越界")) == classBusiness &&
		classify(fmt.Errorf("boom")) == classFatal, "429→transient / 校验→business / 其他→fatal")

	// 4) 结构化校验 + 拒答出口。
	good := `{"status":"ok","conclusion":"营收12.8亿","evidence":"12.8/10-1=28%","source":"get_metric","confidence":"high"}`
	_, err := parseAnswer(good)
	check("结构化校验", err == nil, fmt.Sprintf("合法提交: %v", err))
	bad := `{"status":"ok","conclusion":"增长","evidence":"无数字","source":"","confidence":"LOW"}`
	_, err2 := parseAnswer(bad)
	check("结构化拒收", err2 != nil, fmt.Sprintf("非法提交被拒: %v", err2))
	refusal := `{"status":"insufficient_evidence","conclusion":"工具无相关数据","evidence":"无可用数据","source":"get_metric","confidence":"low"}`
	ansRefuse, err3 := parseAnswer(refusal)
	check("拒答出口", err3 == nil && ansRefuse.isRefusal(), fmt.Sprintf("拒答通过: %v", err3))

	// 5) 收口重试 + thread 隔离 + 原文落库。
	rc := runConfig{
		Store:    newSessionStore(defaultWindowTurns),
		Budget:   Budget{MaxTokens: 3000, Counter: runeCounter{}},
		Selector: bm25Selector{TopK: 3},
		Usage:    &usageAccum{},
	}
	attempts := 0
	rc.Gen = func(_ context.Context, _ []*schema.Message) (*schema.Message, error) {
		attempts++
		if attempts == 1 {
			return schema.AssistantMessage(`{"status":"ok","conclusion":"增长","evidence":"无数字"}`, nil), nil
		}
		return schema.AssistantMessage(good, nil), nil
	}
	ans, _, runErr := run(context.Background(), rc, "u1", "营收增长?", 1)
	check("收口重试", runErr == nil && ans.Attempts == 2 && attempts == 2,
		fmt.Sprintf("attempts=%d ans=%s err=%v", attempts, ans.Conclusion, runErr))
	check("原文落库", rc.Store.Len("u1") == 2, "同一个 Store 追加一问一答")

	// 6) thread 隔离：一个 Store 内不同 thread 互不串数据。
	rc.Store.Append("u2", schema.UserMessage("另一个会话"), schema.AssistantMessage("无关答案", nil))
	check("thread 隔离", rc.Store.Len("u1") == 2 && rc.Store.Len("u2") == 2,
		fmt.Sprintf("同一个 Store: u1=%d u2=%d", rc.Store.Len("u1"), rc.Store.Len("u2")))

	// 7) 白名单 BM25 主实现：问题含"营收/增长"应选中计算/指标类工具。
	ctx := context.Background()
	allTools, terr := buildTools()
	if terr != nil {
		check("白名单 BM25", false, terr.Error())
	} else {
		sel := bm25Selector{TopK: 3}.Select(ctx, allTools, "分析2024年营收增长率")
		names := toolNames(ctx, sel)
		found := false
		for _, n := range names {
			if n == "growth_rate" || n == "get_metric" {
				found = true
			}
		}
		check("白名单 BM25", found, fmt.Sprintf("选中 %v", names))

		// 8) bigram 对照 + RRF 融合：两路都能召回，融合结果非空。
		bg := bigramSelector{MinHits: 1}.Select(ctx, allTools, "分析2024年营收增长率")
		hy := hybridSelector{BM25TopK: 3}.Select(ctx, allTools, "分析2024年营收增长率")
		check("bigram 对照", len(bg) > 0, fmt.Sprintf("选中 %v", toolNames(ctx, bg)))
		check("RRF 融合", len(hy) > 0, fmt.Sprintf("选中 %v", toolNames(ctx, hy)))
	}
	return ok
}
