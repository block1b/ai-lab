// supervisor/infra.go — 内联自包含基础设施：配置 + token 记账。
//
// 刻意不引用 stage5 根目录、stage4、plan 或 pkg：本目录可单独拷贝、单独编译。
// 与同项目其他 package main 的同名符号互不干扰（不同目录即不同包）。
package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	openaimodel "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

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

// usageSnapshot 冻结的用量快照（value 语义，run 结束后不再随累计账本变化）。
type usageSnapshot struct {
	Prompt     int `json:"prompt"`
	Completion int `json:"completion"`
	Calls      int `json:"calls"`
}

func (s usageSnapshot) total() int { return s.Prompt + s.Completion }

type usageAccum struct {
	mu         sync.Mutex
	prompt     int
	completion int
	calls      int
	parent     *usageAccum // 可选：子账本记账时同步汇总到父账本（进程级累计）
}

// newChildUsage 创建挂在 parent 下的单次 run 子账本。
// 子账本只记本 run 的增量，parent 保留跨 run 累计；并发 run 各自持有独立子账本，不互相污染。
func newChildUsage(parent *usageAccum) *usageAccum {
	return &usageAccum{parent: parent}
}

func (u *usageAccum) add(p, c int) {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.prompt += p
	u.completion += c
	u.calls++
	parent := u.parent
	u.mu.Unlock()
	if parent != nil {
		parent.add(p, c)
	}
}

func (u *usageAccum) snapshot() usageSnapshot {
	if u == nil {
		return usageSnapshot{}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return usageSnapshot{Prompt: u.prompt, Completion: u.completion, Calls: u.calls}
}

func (u *usageAccum) total() int { return u.snapshot().total() }

type usageCtxKey struct{}

func withUsage(ctx context.Context, u *usageAccum) context.Context {
	return context.WithValue(ctx, usageCtxKey{}, u)
}

func usageFromCtx(ctx context.Context) *usageAccum {
	if u, ok := ctx.Value(usageCtxKey{}).(*usageAccum); ok {
		return u
	}
	return nil
}

// meteredModel 包装 ToolCallingChatModel，从 ResponseMeta.Usage 记真实账。
// 优先记入 ctx 中的单次 run 子账本；无 ctx 账本时退回构造期注入的 usage。
type meteredModel struct {
	model.ToolCallingChatModel
	usage *usageAccum
}

func (m *meteredModel) Generate(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	resp, err := m.ToolCallingChatModel.Generate(ctx, in, opts...)
	if err == nil && resp != nil && resp.ResponseMeta != nil && resp.ResponseMeta.Usage != nil {
		u := usageFromCtx(ctx)
		if u == nil {
			u = m.usage
		}
		u.add(resp.ResponseMeta.Usage.PromptTokens, resp.ResponseMeta.Usage.CompletionTokens)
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
