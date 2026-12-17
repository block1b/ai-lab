// stage5：ReAct Agent 生产完善样例，对标 stage4/agent.go 与 stage4/stateful.go。
//
// 运行（在 go-lab 目录）：
//
//	go run ./stage5 --react-selftest
//	go run ./stage5 --react-tools
//	go run ./stage5 --react-thread u1 "分析2024年营收增长和主要风险"
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	stage4 "golab/stage4"
	"golab/stage4/tools"
)

var (
	flagSelftest = flag.Bool("react-selftest", false, "离线自测，零成本")
	flagTools    = flag.Bool("react-tools", false, "工具治理自测，零成本")
	flagThread   = flag.String("react-thread", "default", "会话 thread_id")
	flagMaxStep  = flag.Int("react-max-step", 8, "ReAct 最大步数")
	flagBudget   = flag.Int("react-budget", 3000, "单次问答最大估算 token")
	flagDeadline = flag.Int("react-deadline", 30, "单次问答全局超时秒数")
)

type governedTool struct {
	tool.InvokableTool
	timeout time.Duration
	trace   *Trace
}

func (g governedTool) InvokableRun(ctx context.Context, input string, opts ...tool.Option) (string, error) {
	info, _ := g.Info(ctx)
	name := "unknown"
	if info != nil {
		name = info.Name
	}
	started := time.Now()
	var out string
	var err error

	for attempt := 0; attempt < 2; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, g.timeout)
		out, err = g.InvokableTool.InvokableRun(callCtx, input, opts...)
		cancel()
		if err == nil {
			g.trace.Add(name, time.Since(started), nil)
			return out, nil
		}
		if !isRetryable(err) || attempt == 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	g.trace.Add(name, time.Since(started), err)
	return "", fmt.Errorf("工具 %s 执行失败（参数=%s）: %w", name, truncate(input, 160), err)
}

func isRetryable(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout() || netErr.Temporary()
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "timeout") ||
		strings.Contains(s, "429") ||
		strings.Contains(s, "rate limit") ||
		strings.Contains(s, "temporary")
}

type Trace struct {
	mu      sync.Mutex
	RunID   string
	Steps   []TraceStep
	Prompt  int
	Answer  int
	Usage   int
	Elapsed time.Duration
}

type TraceStep struct {
	Name     string
	Duration time.Duration
	Error    string
}

func (t *Trace) Add(name string, duration time.Duration, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	step := TraceStep{Name: name, Duration: duration}
	if err != nil {
		step.Error = err.Error()
	}
	t.Steps = append(t.Steps, step)
}

func (t *Trace) Snapshot() []TraceStep {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]TraceStep(nil), t.Steps...)
}

// estimateTokens 使用离线 RuneEstimator 粗估；线上可替换为精确 tokenizer。
func estimateTokens(text string) int {
	runes := utf8.RuneCountInString(text)
	return (runes + 3) / 4
}

func toolName(ctx context.Context, t tool.InvokableTool) string {
	info, err := t.Info(ctx)
	if err != nil || info == nil {
		return ""
	}
	return info.Name
}

// selectTools 根据问题意图做工具白名单，避免全量工具注入。
func selectTools(ctx context.Context, all []tool.InvokableTool, question string) []tool.InvokableTool {
	q := strings.ToLower(question)
	want := make(map[string]bool)

	for _, name := range []string{"增长", "计算", "率", "利润", "营收", "收入", "指标"} {
		if strings.Contains(q, name) {
			want["calculate"] = true
			want["growth_rate"] = true
			want["get_metric"] = true
		}
	}
	for _, name := range []string{"风险", "客户", "策略", "展望", "集中度", "问题"} {
		if strings.Contains(q, name) {
			want["rag_search"] = true
		}
	}
	if len(want) == 0 {
		want["get_metric"] = true
		want["rag_search"] = true
	}

	selected := make([]tool.InvokableTool, 0, len(want))
	for _, t := range all {
		if want[toolName(ctx, t)] {
			selected = append(selected, t)
		}
	}
	return selected
}

type FinalAnswer struct {
	Conclusion string
	Evidence   string
	Source     string
	Confidence string
}

func validateFinalAnswer(answer string) ([]string, FinalAnswer) {
	result := FinalAnswer{
		Conclusion: extractSection(answer, "结论"),
		Evidence:   extractSection(answer, "数字与证据"),
		Source:     extractSection(answer, "来源"),
		Confidence: extractSection(answer, "置信度"),
	}
	issues := make([]string, 0)
	if strings.TrimSpace(result.Conclusion) == "" {
		issues = append(issues, "缺少结论")
	}
	if strings.TrimSpace(result.Evidence) == "" || !regexp.MustCompile(`\d`).MatchString(result.Evidence) {
		issues = append(issues, "缺少数字证据")
	}
	if strings.TrimSpace(result.Source) == "" {
		issues = append(issues, "缺少来源")
	}
	if strings.TrimSpace(result.Confidence) == "" {
		issues = append(issues, "缺少置信度")
	}
	return issues, result
}

func extractSection(answer, label string) string {
	pattern := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(label) + `[:：]\s*(.+)$`)
	match := pattern.FindStringSubmatch(answer)
	if len(match) == 2 {
		return strings.TrimSpace(match[1])
	}
	return ""
}

func truncate(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "..."
}

func runReact(ctx context.Context, threadID, question string, maxStep, budget, deadlineSeconds int) (string, *Trace, error) {
	started := time.Now()
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(deadlineSeconds)*time.Second)
	defer cancel()

	trace := &Trace{RunID: fmt.Sprintf("%d-%s", time.Now().UnixNano(), threadID)}
	estimatedPrompt := estimateTokens(question)
	trace.Prompt = estimatedPrompt
	if estimatedPrompt > budget {
		return "", trace, fmt.Errorf("问题预估 token %d 超过单次预算 %d", estimatedPrompt, budget)
	}

	all, err := tools.BuildTools()
	if err != nil {
		return "", trace, err
	}
	selected := selectTools(runCtx, all, question)
	governed := make([]tool.InvokableTool, 0, len(selected))
	names := make([]string, 0, len(selected))
	for _, t := range selected {
		names = append(names, toolName(runCtx, t))
		governed = append(governed, governedTool{
			InvokableTool: t,
			timeout:       3 * time.Second,
			trace:         trace,
		})
	}

	ag, err := stage4.NewAgent(runCtx, maxStep, governed)
	if err != nil {
		return "", trace, err
	}
	store := stage4.NewSessionStore(4)

	// 生产样例保留会话隔离；真实部署可将 store 替换为 Redis。
	sa := stage4.NewStatefulAgent(
		func(c context.Context, msgs []*schema.Message) (*schema.Message, error) {
			return ag.Generate(c, msgs)
		},
		store,
	)
	sa.SetSummarizer(func(_ context.Context, dropped []*schema.Message) (string, error) {
		parts := make([]string, 0, len(dropped))
		for _, m := range dropped {
			parts = append(parts, m.Content)
		}
		return strings.Join(parts, " / "), nil
	})

	answer, err := sa.RunWithThread(runCtx, threadID, question)
	if err != nil {
		trace.Add("agent", time.Since(started), err)
		return "", trace, fmt.Errorf("Agent 执行失败（工具白名单=%v）: %w", names, err)
	}
	trace.Answer = estimateTokens(answer)
	trace.Usage = trace.Prompt + trace.Answer
	trace.Elapsed = time.Since(started)
	if trace.Usage > budget {
		return "", trace, fmt.Errorf("本轮预估总 token %d 超过预算 %d", trace.Usage, budget)
	}

	issues, _ := validateFinalAnswer(answer)
	if len(issues) > 0 {
		answer = fmt.Sprintf("%s\n\n结构化收口修正：结论以模型原始回答为准；当前缺少字段: %s。",
			answer, strings.Join(issues, "、"))
	}
	return answer, trace, nil
}

func runSelfTest() bool {
	ctx := context.Background()
	all, err := tools.BuildTools()
	if err != nil {
		fmt.Println("[tools] FAIL:", err)
		return false
	}
	selected := selectTools(ctx, all, "分析2024年营收增长和主要风险")
	names := make([]string, 0, len(selected))
	for _, t := range selected {
		names = append(names, toolName(ctx, t))
	}
	fmt.Printf("[tools] 白名单=%v\n", names)

	for _, t := range all {
		name := toolName(ctx, t)
		if name == "growth_rate" {
			out, invokeErr := t.InvokableRun(ctx, `{"current":12.8,"previous":10}`)
			fmt.Printf("[tool:%s] %s err=%v\n", name, out, invokeErr)
		}
		if name == "get_metric" {
			out, invokeErr := t.InvokableRun(ctx, `{"year":2024,"metric":"revenue"}`)
			fmt.Printf("[tool:%s] %s err=%v\n", name, out, invokeErr)
		}
	}

	traces := []*Trace{{RunID: "A"}, {RunID: "B"}}
	traces[0].Add("retrieve", 20*time.Millisecond, nil)
	traces[1].Add("calculate", 30*time.Millisecond, nil)
	a := traces[0].Snapshot()
	b := traces[1].Snapshot()
	isolated := len(a) == 1 && a[0].Name == "retrieve" &&
		len(b) == 1 && b[0].Name == "calculate"
	fmt.Printf("[trace] 并发隔离=%v\n", isolated)

	_, parsed := validateFinalAnswer("结论：营收增长28%\n数字与证据：12.8/10.0-1=28%\n来源：get_metric工具\n置信度：高")
	valid := parsed.Conclusion != "" && parsed.Evidence != "" && parsed.Source != "" && parsed.Confidence != ""
	fmt.Printf("[schema] 结构化收口=%v\n", valid)
	return len(selected) > 0 && isolated && valid
}

func main() {
	flag.Parse()

	if *flagSelftest {
		if runSelfTest() {
			fmt.Println("stage5 ReAct 生产基线自测：PASS")
		} else {
			fmt.Println("stage5 ReAct 生产基线自测：FAIL")
			os.Exit(1)
		}
		return
	}
	if *flagTools {
		runToolSelftest()
		return
	}

	question := strings.TrimSpace(strings.Join(flag.Args(), " "))
	if question == "" {
		fmt.Fprintln(os.Stderr, "用法：go run ./stage5 [--react-thread u1] [--react-budget 3000] [--react-deadline 30] \"问题\"")
		os.Exit(1)
	}

	ctx := context.Background()
	answer, trace, err := runReact(ctx, *flagThread, question, *flagMaxStep, *flagBudget, *flagDeadline)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ReAct 运行失败: %v\n", err)
		fmt.Printf("[trace] run=%s prompt=%d answer=%d usage=%d elapsed=%s\n",
			trace.RunID, trace.Prompt, trace.Answer, trace.Usage, trace.Elapsed)
		os.Exit(1)
	}
	fmt.Println(answer)
	fmt.Printf("\n[trace] run=%s prompt≈%d answer≈%d usage≈%d elapsed=%s tool_steps=%d\n",
		trace.RunID, trace.Prompt, trace.Answer, trace.Usage, trace.Elapsed, len(trace.Snapshot()))
	for _, step := range trace.Snapshot() {
		if step.Error != "" {
			fmt.Printf("[tool] %s 耗时=%s error=%s\n", step.Name, step.Duration, step.Error)
		} else {
			fmt.Printf("[tool] %s 耗时=%s\n", step.Name, step.Duration)
		}
	}
}

func runToolSelftest() {
	ctx := context.Background()
	all, err := tools.BuildTools()
	if err != nil {
		fmt.Println("构建工具失败:", err)
		return
	}
	for _, t := range all {
		info, _ := t.Info(ctx)
		fmt.Printf("- %s: %s\n", info.Name, truncate(info.Desc, 60))
	}
}
