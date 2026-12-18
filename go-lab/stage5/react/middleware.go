// stage5/middleware.go — 工具治理：调用去重、错误分级、超时、trace。
//
// 关键约束：工具错误一律转成字符串结果回填（nil error），不返回原生 error。
// Eino ToolsNode 遇到原生 error（非 interrupt/rerun 类）会让本批所有 ToolMessage
// 都不产出、当前 Run 直接失败，模型既看不到错误也无法自行改策略；只有
// interrupt/rerun 类错误才走 CompositeInterrupt 的断点/重跑语义。
// 这里统一吞掉错误、回填文本，让模型看到失败原因后自行改参数或换工具。
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/compose"
)

// ── 调用去重缓存 ──────────────────────────────────────────────────────

// callCache 保存"工具名 + 规范化参数"→结果，命中直接返回，避免重复调用。
//
// 边界（别当成幂等保证）：
//   - 只在"调用前"拦截，挡不住"已执行但响应丢失、重试导致副作用×2"；
//     真正的幂等必须由工具/服务端用幂等键在执行侧保证。
//   - 仅适用于确定性只读工具；时变查询（余额/时间）命中缓存会拿到旧快照。
//   - 生命周期 = 单次 Run（在 run() 内创建、结束即丢弃），故无需 TTL/LRU；
//     若将来改成跨 Run 复用，必须补 TTL、容量上限与 thread 隔离。
//   - key 不含工具版本/租户；升级或跨租户时需清空或纳入 key。
type callCache struct {
	mu   sync.Mutex
	seen map[string]string
}

func newCallCache() *callCache { return &callCache{seen: make(map[string]string)} }

// canonicalArgs 对 JSON 对象键排序，消除字段顺序差异造成的假 miss。
func canonicalArgs(raw string) string {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return strings.TrimSpace(raw)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return string(b)
}

func callCacheKey(name, args string) string {
	h := sha256.Sum256([]byte(name + "|" + canonicalArgs(args)))
	return hex.EncodeToString(h[:12])
}

func (c *callCache) get(k string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.seen[k]
	return v, ok
}

func (c *callCache) put(k, v string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen[k] = v
}

// ── 错误分级 ──────────────────────────────────────────────────

type errClass string

const (
	classTransient errClass = "transient" // 网络抖动/限流/超时：可重试
	classBusiness  errClass = "business"  // 参数校验/值域错误：回填改策略，不重试
	classFatal     errClass = "fatal"     // 其他：回填说明，不重试
)

func classify(err error) errClass {
	if err == nil {
		return classFatal
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return classTransient
	}
	var ne net.Error
	if errors.As(err, &ne) && (ne.Timeout() || ne.Temporary()) {
		return classTransient
	}
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "429") || strings.Contains(s, "rate limit") ||
		strings.Contains(s, "temporarily") || strings.Contains(s, "timeout") {
		return classTransient
	}
	if strings.Contains(s, "校验") || strings.Contains(s, "参数") ||
		strings.Contains(s, "invalid") || strings.Contains(s, "unknown tool") {
		return classBusiness
	}
	return classFatal
}

func isRetryable(err error) bool { return classify(err) == classTransient }

// ── 中间件 ────────────────────────────────────────────────────

type govConfig struct {
	ToolTimeout time.Duration
	MaxRetry    int
	Backoff     time.Duration
	Trace       *RunTrace
	Cache       *callCache
}

// govMiddleware 用 Eino 官方 ToolCallMiddlewares 做 timeout / 调用去重 / 分级重试 / trace。
func govMiddleware(cfg govConfig) compose.ToolMiddleware {
	return compose.ToolMiddleware{
		Invokable: func(next compose.InvokableToolEndpoint) compose.InvokableToolEndpoint {
			return func(ctx context.Context, input *compose.ToolInput) (*compose.ToolOutput, error) {
				started := time.Now()
				finish := func(err error, cached bool) {
					e := ""
					if err != nil {
						e = err.Error()
					}
					cfg.Trace.add(Step{
						Name: input.Name, Args: truncate(input.Arguments, 160),
						Duration: time.Since(started), Error: e, Cached: cached,
					})
				}

				k := callCacheKey(input.Name, input.Arguments)
				if hit, ok := cfg.Cache.get(k); ok {
					finish(nil, true)
					return &compose.ToolOutput{Result: hit}, nil
				}

				var out *compose.ToolOutput
				var err error
				for attempt := 0; attempt <= cfg.MaxRetry; attempt++ {
					callCtx, cancel := context.WithTimeout(ctx, cfg.ToolTimeout)
					out, err = next(callCtx, input)
					cancel()
					if err == nil || !isRetryable(err) {
						break
					}
					if attempt < cfg.MaxRetry && cfg.Backoff > 0 {
						time.Sleep(cfg.Backoff)
					}
				}
				if err != nil {
					msg := fmt.Sprintf("工具 %s 执行失败（%s）: %v。请据此调整参数或改用其他工具。",
						input.Name, classify(err), err)
					finish(err, false)
					return &compose.ToolOutput{Result: msg}, nil
				}
				cfg.Cache.put(k, out.Result)
				finish(nil, false)
				return out, nil
			}
		},
	}
}
