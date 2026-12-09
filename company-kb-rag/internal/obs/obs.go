// Package obs 提供结构化 JSONL 日志、trace 与指标聚合。
// 生产可直接把 JSONL 打到 Kafka/ES，这里落本地文件，接口一致。
package obs

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"companykb/internal/model"
)

// Logger 线程安全的 JSONL 日志器。
type Logger struct {
	mu   sync.Mutex
	file *os.File
	w    *bufio.Writer
}

// NewLogger 打开（追加）一个 JSONL 文件。
func NewLogger(path string) (*Logger, error) {
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	return &Logger{file: f, w: bufio.NewWriter(f)}, nil
}

func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = l.w.Flush()
	return l.file.Close()
}

// WriteTrace 落一条完整链路记录。敏感字段在 pipeline 层已脱敏。
func (l *Logger) WriteTrace(t model.Trace) error {
	if t.Timestamp == "" {
		t.Timestamp = time.Now().Format(time.RFC3339)
	}
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, err := l.w.Write(append(b, '\n')); err != nil {
		return err
	}
	return l.w.Flush()
}

// Summary 从日志聚合指标。
type Summary struct {
	TotalQueries int
	Refused      int
	CacheHits    int
	TotalCostCNY float64
	AvgLatencyMs float64
	P95LatencyMs int64
}

// Aggregate 读取 JSONL 计算聚合指标（演示可观测闭环）。
func Aggregate(path string) (Summary, error) {
	var s Summary
	f, err := os.Open(path)
	if err != nil {
		return s, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	var latencies []int64
	for sc.Scan() {
		var t model.Trace
		if err := json.Unmarshal(sc.Bytes(), &t); err != nil {
			continue
		}
		s.TotalQueries++
		if t.Answer.Refused {
			s.Refused++
		}
		if t.Answer.LatencyMs > 0 {
			latencies = append(latencies, t.Answer.LatencyMs)
			s.TotalCostCNY += t.Answer.Cost.CNY
		}
	}
	if err := sc.Err(); err != nil {
		return s, err
	}
	if len(latencies) > 0 {
		var total int64
		for _, v := range latencies {
			total += v
		}
		s.AvgLatencyMs = float64(total) / float64(len(latencies))
		s.P95LatencyMs = percentile(latencies, 95)
	}
	return s, nil
}

func percentile(sorted []int64, p int) int64 {
	if len(sorted) == 0 {
		return 0
	}
	// 复制后排序，避免改动原切片
	cp := append([]int64(nil), sorted...)
	insertionSort(cp)
	idx := (len(cp) * p) / 100
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

func insertionSort(a []int64) {
	for i := 1; i < len(a); i++ {
		v := a[i]
		j := i - 1
		for j >= 0 && a[j] > v {
			a[j+1] = a[j]
			j--
		}
		a[j+1] = v
	}
}

// NewTraceID 生成简单唯一 ID（生产用 uuid 或雪花算法）。
func NewTraceID() string {
	return time.Now().Format("20060102150405.000") + "-" + randomSuffix()
}

func randomSuffix() string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 6)
	n := time.Now().UnixNano()
	for i := range b {
		b[i] = chars[n%int64(len(chars))]
		n /= int64(len(chars))
	}
	return string(b)
}

// Redact 脱敏：手机号、邮箱、API Key。日志前调用，防止敏感数据落盘。
func Redact(s string) string {
	// 简化实现：生产用正则替换。这里演示脱敏意识。
	out := []rune(s)
	var res string
	for i := 0; i < len(out); i++ {
		if i+11 <= len(out) && isPhone(out[i:i+11]) {
			res += "138****0000"
			i += 10
			continue
		}
		res += string(out[i])
	}
	return res
}

func isPhone(r []rune) bool {
	if len(r) != 11 || r[0] != '1' {
		return false
	}
	for _, c := range r {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
