// plan/verify.go — 事实核验：答案里的数字必须能在执行结果里找到。
//
// 方案二验收项："汇总前做事实核验，答案中的数字必须能在执行结果里找到，
// 缺数据不许编造"。这是最后一道闸：即使汇总模型无视 prompt 编了数，也在这里拦下。
package main

import (
	"fmt"
	"regexp"
	"strings"
)

var numberRE = regexp.MustCompile(`\d+(?:\.\d+)?`)

// verifyFacts 返回答案中出现、但执行结果里找不到的数字（无依据数字）。
// 用字符串包含做宽松匹配：结果文本里出现 "12.8" 即认为该数有据。
// 返回空切片表示核验通过。
func verifyFacts(answer string, results []*StepResult) ([]string, error) {
	if strings.TrimSpace(answer) == "" {
		return nil, fmt.Errorf("答案为空，无法核验")
	}
	var corpus strings.Builder
	for _, r := range results {
		if r == nil || r.Error != "" || r.Output == "" {
			continue
		}
		corpus.WriteString(r.Output)
		corpus.WriteString("\n")
	}
	evidence := corpus.String()

	seen := make(map[string]bool)
	var unbacked []string
	for _, n := range numberRE.FindAllString(answer, -1) {
		if seen[n] {
			continue
		}
		seen[n] = true
		if !strings.Contains(evidence, n) {
			unbacked = append(unbacked, n)
		}
	}
	return unbacked, nil
}

// buildSummaryContext 组装汇总上下文：成功结果 + 失败/跳过步骤的显式标注。
// 方案二验收项："失败步骤显式标注进汇总上下文"——避免模型把失败当成功数据用。
func buildSummaryContext(question string, results []*StepResult) string {
	var b strings.Builder
	b.WriteString("问题：" + question + "\n\n执行结果：\n")
	ok, bad := 0, 0
	for _, r := range results {
		if r == nil {
			continue
		}
		switch {
		case r.Skipped:
			bad++
			fmt.Fprintf(&b, "- [%s] 【已跳过】依赖的步骤失败，无数据\n", r.StepID)
		case r.Error != "":
			bad++
			fmt.Fprintf(&b, "- [%s] 【失败】%s（工具 %s）：%s\n", r.StepID, r.Tool, r.Tool, r.Error)
		default:
			ok++
			fmt.Fprintf(&b, "- [%s] %s\n", r.StepID, r.Output)
		}
	}
	fmt.Fprintf(&b, "\n统计：成功 %d 步，失败/跳过 %d 步。只能使用上面列出的数字，禁止编造未出现的数值；若数字不足以回答，请明确说明缺少什么。", ok, bad)
	return b.String()
}
