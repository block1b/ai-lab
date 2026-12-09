// Package model 定义全链路共享的数据结构。
// 设计要点：所有结构可 JSON 序列化，便于接入 HTTP/MCP/日志，也便于评估落盘。
package model

// Document 原始文档。
type Document struct {
	ID     string `json:"id"`
	Source string `json:"source"` // 相对路径，溯源用
	Title  string `json:"title"`
	Text   string `json:"text"`
}

// Chunk 分块后的文档片段。ID 全局唯一（source#idx），Source 文档级、ID 块级。
type Chunk struct {
	ID      string `json:"id"`
	Source  string `json:"source"`
	Title   string `json:"title"`
	Text    string `json:"text"`
	Start   int    `json:"start"` // 原文字符起点（rune）
	End     int    `json:"end"`
	Section string `json:"section"` // 所属章节，metadata 过滤用
}

// Scored 带分数的候选项，检索各路统一返回它。
type Scored struct {
	Chunk Chunk   `json:"chunk"`
	Score float64 `json:"score"`
}

// Citation 引用溯源：答案里的每个断言都能指回具体块。
type Citation struct {
	ChunkID string  `json:"chunk_id"`
	Source  string  `json:"source"`
	Title   string  `json:"title"`
	Quote   string  `json:"quote"` // 原文证据，逐字截取
	Score   float64 `json:"score"`
}

// Answer 最终答案，带引用与判定信息。
type Answer struct {
	Question   string      `json:"question"`
	Text       string      `json:"text"`
	Citations  []Citation  `json:"citations"`
	Refused    bool        `json:"refused"` // 拒答标记：知识库不支持时为真
	RefuseWhy  string      `json:"refuse_why"`
	Confidence float64     `json:"confidence"`
	TraceID    string      `json:"trace_id"`
	LatencyMs  int64       `json:"latency_ms"`
	Cost       Cost        `json:"cost"`
	Stages     []StageStat `json:"stages"`
}

// Cost 单次调用成本（人民币），用于成本治理。
type Cost struct {
	InputTokens  int     `json:"input_tokens"`
	OutputTokens int     `json:"output_tokens"`
	CNY          float64 `json:"cny"`
}

// StageStat 链路各阶段耗时，可观测性用。
type StageStat struct {
	Stage string `json:"stage"`
	Ms    int64  `json:"ms"`
}

// Trace 一次完整请求的链路记录（JSONL 落盘）。
type Trace struct {
	TraceID   string   `json:"trace_id"`
	Question  string   `json:"question"`
	Answer    Answer   `json:"answer"`
	Hits      []Scored `json:"hits"`
	Timestamp string   `json:"timestamp"`
}
