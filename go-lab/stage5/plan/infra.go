// plan/infra.go — 内联自包含基础设施：配置、token 记账、工具集、入参校验。
//
// 刻意不引用 stage5 根目录、stage4 或 pkg：本目录可单独拷贝、单独编译，
// 避免公共包改动影响方案二的迭代。与 stage5 根目录同名符号互不干扰（不同 package main）。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	openaimodel "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"
)

// ── 配置 ────────────────────────────────────────────────────────────

func envPath() string {
	_, thisFile, _, _ := runtime.Caller(0)
	dir := filepath.Dir(thisFile)
	return filepath.Clean(filepath.Join(dir, "..", "..", "stage1", ".env"))
}

func loadEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		val := strings.Trim(strings.TrimSpace(parts[1]), "\"'")
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, val)
		}
	}
	return sc.Err()
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// newChatModel 与 stage5 根目录同配置；本目录独立副本，互不引用。
func newChatModel(ctx context.Context, temp *float32) (model.ChatModel, error) {
	_ = loadEnv(envPath())
	key := os.Getenv("DASHSCOPE_API_KEY")
	if key == "" {
		return nil, fmt.Errorf("未找到 DASHSCOPE_API_KEY（%s）", envPath())
	}
	return openaimodel.NewChatModel(ctx, &openaimodel.ChatModelConfig{
		APIKey:      key,
		BaseURL:     envOr("QWEN_BASE_URL", "https://dashscope.aliyuncs.com/compatible-mode/v1"),
		Model:       envOr("QWEN_MODEL", "qwen-plus"),
		Temperature: temp,
	})
}

// ── token 记账 ──────────────────────────────────────────────────────

type usageAccum struct {
	mu         sync.Mutex
	prompt     int
	completion int
	calls      int
}

func (u *usageAccum) add(p, c int) {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.prompt += p
	u.completion += c
	u.calls++
}

func (u *usageAccum) snapshot() (int, int, int) {
	if u == nil {
		return 0, 0, 0
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.prompt, u.completion, u.calls
}

// meteredModel 包装 ToolCallingChatModel，从 ResponseMeta.Usage 记真实账。
// WithTools 返回新实例时必须把同一个 usage 指针传下去，否则绑定后记账丢失。
type meteredModel struct {
	model.ToolCallingChatModel
	usage *usageAccum
}

func (m *meteredModel) Generate(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	resp, err := m.ToolCallingChatModel.Generate(ctx, in, opts...)
	if err == nil && resp != nil && resp.ResponseMeta != nil && resp.ResponseMeta.Usage != nil {
		m.usage.add(resp.ResponseMeta.Usage.PromptTokens, resp.ResponseMeta.Usage.CompletionTokens)
	}
	return resp, err
}

func (m *meteredModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	inner, err := m.ToolCallingChatModel.WithTools(tools)
	if err != nil {
		return nil, err
	}
	return &meteredModel{ToolCallingChatModel: inner, usage: m.usage}, nil
}

// ── 工具集 ──────────────────────────────────────────────────────────

type calcInput struct {
	Expression string `json:"expression" jsonschema:"required" jsonschema_description:"算术表达式，支持 + - * / %"`
}
type growthInput struct {
	Current  float64 `json:"current" jsonschema:"required" jsonschema_description:"本期数值"`
	Previous float64 `json:"previous" jsonschema:"required" jsonschema_description:"上期数值，不能为 0"`
}
type metricInput struct {
	Year   int    `json:"year" jsonschema:"required,enum=2023,enum=2024" jsonschema_description:"年份"`
	Metric string `json:"metric" jsonschema:"required,enum=revenue,enum=net_profit,enum=gross_margin,enum=rd_spend,enum=overseas_ratio" jsonschema_description:"指标名"`
}
type searchInput struct {
	Query string `json:"query" jsonschema:"required" jsonschema_description:"检索关键词"`
}

var financials = map[int]map[string]float64{
	2024: {"revenue": 12.8, "net_profit": 1.9, "gross_margin": 45.2, "rd_spend": 1.54, "overseas_ratio": 32.0},
	2023: {"revenue": 10.0, "net_profit": 1.4, "gross_margin": 42.0, "rd_spend": 1.2, "overseas_ratio": 28.0},
}
var corpus = []string{
	"公司 2024 年营业收入 12.8 亿元，同比增长 28%。净利润 1.9 亿元。",
	"2024 年毛利率为 45.2%，较上年提升 3.2 个百分点。研发投入占营业收入的 12%。",
	"公司面临供应链成本波动风险、海外市场汇率风险以及行业竞争加剧风险。前五大客户收入占比为 45%，客户集中度较高。",
	"海外收入占比为 32%，汇率波动对利润有一定影响。未来目标将海外收入占比提升至 45%。",
}

func buildTools() (map[string]tool.InvokableTool, error) {
	// 每个 InferTool 需具名调用：传 any 会让 Go 无法推断 T（InferTool[T]）。
	calcT, err := utils.InferTool("calculate", "安全算术计算器，支持 + - * / %", calc)
	if err != nil {
		return nil, err
	}
	growthT, err := utils.InferTool("growth_rate", "计算增长率百分比", growth)
	if err != nil {
		return nil, err
	}
	metricT, err := utils.InferTool("get_metric",
		"查询财报结构化指标。输出 JSON：{\"year\":数字,\"metric\":字符串,\"value\":数字}；下游可用 {{步骤ID.value}} 引用数值", metric)
	if err != nil {
		return nil, err
	}
	searchT, err := utils.InferTool("rag_search", "检索财报文本段落", search)
	if err != nil {
		return nil, err
	}
	return map[string]tool.InvokableTool{
		"calculate": calcT, "growth_rate": growthT,
		"get_metric": metricT, "rag_search": searchT,
	}, nil
}

func calc(_ context.Context, in *calcInput) (string, error) {
	if in == nil || strings.TrimSpace(in.Expression) == "" {
		return "", fmt.Errorf("参数校验失败: expression 为空")
	}
	expr := strings.ReplaceAll(in.Expression, " ", "")
	for _, r := range expr {
		if !((r >= '0' && r <= '9') || r == '.' || strings.ContainsRune("+-*/%()", r)) {
			return "", fmt.Errorf("参数校验失败: 非法字符 %q", r)
		}
	}
	v, err := evalSimple(expr)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s = %g", in.Expression, v), nil
}

func growth(_ context.Context, in *growthInput) (string, error) {
	if in == nil || in.Previous == 0 {
		return "", fmt.Errorf("参数校验失败: previous 不能为 0")
	}
	r := (in.Current - in.Previous) / in.Previous * 100
	return fmt.Sprintf("增长率 = (%g - %g) / %g × 100%% = %.1f%%", in.Current, in.Previous, in.Previous, r), nil
}

func metric(_ context.Context, in *metricInput) (string, error) {
	if in == nil || financials[in.Year] == nil {
		return "", fmt.Errorf("参数校验失败: 年份不支持")
	}
	v, ok := financials[in.Year][in.Metric]
	if !ok {
		return "", fmt.Errorf("参数校验失败: 未知 metric %q", in.Metric)
	}
	// 结构化输出：下游步骤可用 {{步骤ID.value}} 按字段引用，避免从自然语言里抠数字。
	b, err := json.Marshal(map[string]any{"year": in.Year, "metric": in.Metric, "value": v})
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func search(_ context.Context, in *searchInput) (string, error) {
	if in == nil || strings.TrimSpace(in.Query) == "" {
		return "", fmt.Errorf("参数校验失败: query 为空")
	}
	q := bigramSet(in.Query)
	type hit struct{ score int; text string }
	var hits []hit
	for _, text := range corpus {
		t := bigramSet(text)
		n := 0
		for g := range q {
			if t[g] {
				n++
			}
		}
		if n > 0 {
			hits = append(hits, hit{n, text})
		}
	}
	if len(hits) == 0 {
		return "财报中未检索到相关内容", nil
	}
	for i := 0; i < len(hits); i++ {
		for j := i + 1; j < len(hits); j++ {
			if hits[j].score > hits[i].score {
				hits[i], hits[j] = hits[j], hits[i]
			}
		}
	}
	out := make([]string, 0, 3)
	for i := 0; i < 3 && i < len(hits); i++ {
		out = append(out, fmt.Sprintf("[%d] %s", i+1, hits[i].text))
	}
	return strings.Join(out, "\n\n"), nil
}

func bigramSet(s string) map[string]bool {
	out := map[string]bool{}
	var runes []rune
	for _, r := range strings.ToLower(s) {
		if r >= '\u4e00' && r <= '\u9fff' || r >= '0' && r <= '9' {
			runes = append(runes, r)
		}
	}
	for i := 0; i+1 < len(runes); i++ {
		out[string(runes[i:i+2])] = true
	}
	return out
}

// evalSimple 递归下降求值，拒绝非算术字符（复用 stage5 思路，内联）。
func evalSimple(expr string) (float64, error) {
	p := &exprParser{s: expr}
	v, err := p.expr()
	if err != nil {
		return 0, err
	}
	if p.pos != len(p.s) {
		return 0, fmt.Errorf("表达式解析错误，剩余: %s", p.s[p.pos:])
	}
	return v, nil
}

type exprParser struct {
	s   string
	pos int
}

func (p *exprParser) expr() (float64, error) {
	v, err := p.term()
	if err != nil {
		return 0, err
	}
	for p.pos < len(p.s) && (p.s[p.pos] == '+' || p.s[p.pos] == '-') {
		op := p.s[p.pos]
		p.pos++
		r, err := p.term()
		if err != nil {
			return 0, err
		}
		if op == '+' {
			v += r
		} else {
			v -= r
		}
	}
	return v, nil
}

func (p *exprParser) term() (float64, error) {
	v, err := p.factor()
	if err != nil {
		return 0, err
	}
	for p.pos < len(p.s) && strings.ContainsRune("*/%", rune(p.s[p.pos])) {
		op := p.s[p.pos]
		p.pos++
		r, err := p.factor()
		if err != nil {
			return 0, err
		}
		switch op {
		case '*':
			v *= r
		case '/':
			if r == 0 {
				return 0, fmt.Errorf("除数不能为 0")
			}
			v /= r
		case '%':
			if int(r) == 0 {
				return 0, fmt.Errorf("模数不能为 0")
			}
			v = float64(int(v) % int(r))
		}
	}
	return v, nil
}

func (p *exprParser) factor() (float64, error) {
	if p.pos >= len(p.s) {
		return 0, fmt.Errorf("表达式不完整")
	}
	if p.s[p.pos] == '(' {
		p.pos++
		v, err := p.expr()
		if err != nil {
			return 0, err
		}
		if p.pos >= len(p.s) || p.s[p.pos] != ')' {
			return 0, fmt.Errorf("缺少右括号")
		}
		p.pos++
		return v, nil
	}
	start := p.pos
	for p.pos < len(p.s) && ((p.s[p.pos] >= '0' && p.s[p.pos] <= '9') || p.s[p.pos] == '.') {
		p.pos++
	}
	if start == p.pos {
		return 0, fmt.Errorf("期望数字，实际: %c", p.s[p.pos])
	}
	return strconv.ParseFloat(p.s[start:p.pos], 64)
}
