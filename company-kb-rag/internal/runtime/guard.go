// Package runtime 实现 Agent 运行期护栏。
// 这是 J14547 JD 第4条的直接对标：工具误调用、循环调用、超时、
// 部分失败、任务恢复、紧急停止——本质都是后端工程问题，不是 AI 问题。
package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// GuardConfig 护栏配置。
type GuardConfig struct {
	MaxSteps      int           // 最大步数，防循环调用
	StepTimeout   time.Duration // 单步超时
	TotalTimeout  time.Duration // 全流程超时
	MaxRetries    int           // 单步重试次数
	RetryBaseWait time.Duration // 指数退避基数
}

// DefaultGuard 默认配置。
func DefaultGuard() GuardConfig {
	return GuardConfig{
		MaxSteps: 8, StepTimeout: 5 * time.Second, TotalTimeout: 30 * time.Second,
		MaxRetries: 2, RetryBaseWait: 100 * time.Millisecond,
	}
}

var (
	ErrAborted     = errors.New("任务已被紧急停止")
	ErrLoop        = errors.New("检测到循环调用：重复参数")
	ErrMaxSteps    = errors.New("超过最大步数")
	ErrPartialFail = errors.New("部分步骤失败，已降级继续")
)

// Step 一个可执行的步骤。
type Step struct {
	Name string
	Key  string // 用于循环检测的参数指纹
	Run  func(ctx context.Context) error
}

// Result 执行结果，含降级信息。
type Result struct {
	StepsRun   int
	Failed     []string
	Degraded   bool
	Duration   time.Duration
	AbortedBy  string
	StopReason string
}

// Runner 带护栏的步骤执行器。
type Runner struct {
	Cfg GuardConfig
	// Abort 由外部（如 HTTP 取消、人工干预）置位，实现紧急停止
	Abort func() bool
}

// Run 顺序执行步骤，带循环检测 / 超时 / 重试 / 部分失败降级 / 紧急停止。
func (r *Runner) Run(ctx context.Context, steps []Step) (*Result, error) {
	res := &Result{}
	start := time.Now()
	defer func() { res.Duration = time.Since(start) }()

	ctx, cancel := context.WithTimeout(ctx, r.Cfg.TotalTimeout)
	defer cancel()

	seen := map[string]bool{}
	for i, s := range steps {
		if err := ctx.Err(); err != nil {
			res.StopReason = "total_timeout"
			return res, err
		}
		if r.Abort != nil && r.Abort() {
			res.AbortedBy = "manual"
			res.StopReason = "aborted"
			return res, ErrAborted
		}
		if i >= r.Cfg.MaxSteps {
			res.StopReason = "max_steps"
			return res, ErrMaxSteps
		}
		if s.Key != "" && seen[s.Key] {
			res.StopReason = "loop_detected"
			return res, fmt.Errorf("%w: step %s key=%s", ErrLoop, s.Name, s.Key)
		}
		seen[s.Key] = true

		if err := r.runStepWithRetry(ctx, s); err != nil {
			res.Failed = append(res.Failed, s.Name)
			res.Degraded = true
			// 部分失败不中断全流程——这是"带副作用工作流"的正确处理：
			// 记录失败、继续后续安全步骤，最后在结果里如实标注降级。
			continue
		}
		res.StepsRun++
	}
	if res.Degraded {
		res.StopReason = "partial_failure"
	}
	return res, nil
}

func (r *Runner) runStepWithRetry(ctx context.Context, s Step) error {
	var lastErr error
	for attempt := 0; attempt <= r.Cfg.MaxRetries; attempt++ {
		if attempt > 0 {
			wait := r.Cfg.RetryBaseWait * time.Duration(1<<(attempt-1)) // 指数退避
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		stepCtx, cancel := context.WithTimeout(ctx, r.Cfg.StepTimeout)
		err := func() (err error) {
			defer func() {
				if p := recover(); p != nil {
					err = fmt.Errorf("panic recovered: %v", p)
				}
			}()
			return s.Run(stepCtx)
		}()
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		// 不可重试的错误直接返回
		if errors.Is(err, ErrAborted) || errors.Is(err, context.Canceled) {
			return err
		}
	}
	return lastErr
}

// TrimContext 上下文裁剪：按 token 预算保留最近 N 条消息，防止长会话撑爆上下文。
// 策略：保留 system + 最近 keepRecent 条 + 早期内容压缩成一条摘要。
func TrimContext(messages []string, system string, keepRecent int) []string {
	if len(messages) <= keepRecent+1 {
		return messages
	}
	out := []string{system}
	if keepRecent < len(messages) {
		skipped := len(messages) - keepRecent
		out = append(out, fmt.Sprintf("[已压缩前 %d 条历史对话]", skipped))
	}
	out = append(out, messages[len(messages)-keepRecent:]...)
	return out
}
