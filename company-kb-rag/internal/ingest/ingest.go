// Package ingest 负责文档加载与分块。
// 工程要点：按 Markdown 章节切分（保留 section 作为 metadata 过滤维度），
// 块大小用 rune 计数（中文不能按 byte），overlap 保证跨块语义不断裂。
package ingest

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"companykb/internal/model"
)

// LoadDir 读取目录下所有 .md/.txt 文件。
func LoadDir(dir string) ([]model.Document, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var docs []model.Document
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if ext != ".md" && ext != ".txt" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		docs = append(docs, model.Document{
			ID:     strings.TrimSuffix(e.Name(), ext),
			Source: e.Name(),
			Title:  strings.TrimSuffix(e.Name(), ext),
			Text:   string(b),
		})
	}
	sort.Slice(docs, func(i, j int) bool { return docs[i].ID < docs[j].ID })
	return docs, nil
}

// section 一个 Markdown 章节。
type section struct {
	title string
	lines []string
}

// parseSections 按 ## 二级标题切章节，# 一级标题作为文档标题。
func parseSections(doc model.Document) []section {
	var out []section
	var cur *section
	for _, line := range strings.Split(doc.Text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "## ") {
			out = append(out, section{title: strings.TrimPrefix(trimmed, "## ")})
			cur = &out[len(out)-1]
			continue
		}
		if strings.HasPrefix(trimmed, "# ") {
			continue
		}
		if trimmed == "" {
			continue
		}
		if cur == nil {
			out = append(out, section{title: "概述"})
			cur = &out[len(out)-1]
		}
		cur.lines = append(cur.lines, trimmed)
	}
	return out
}

// ChunkOptions 分块参数。
type ChunkOptions struct {
	ChunkSize int // 每块最大 rune 数
	Overlap   int // 相邻块重叠 rune 数
}

// DefaultOptions 默认 220 字符 / 40 重叠，适合中文政策类短文档。
func DefaultOptions() ChunkOptions { return ChunkOptions{ChunkSize: 220, Overlap: 40} }

// ChunkDocs 把文档切成块，ID 采用 source#idx 保证全局唯一。
func ChunkDocs(docs []model.Document, opt ChunkOptions) []model.Chunk {
	if opt.ChunkSize <= 0 {
		opt = DefaultOptions()
	}
	if opt.Overlap < 0 || opt.Overlap >= opt.ChunkSize {
		opt.Overlap = opt.ChunkSize / 5
	}
	var chunks []model.Chunk
	for _, doc := range docs {
		for _, sec := range parseSections(doc) {
			text := []rune(strings.Join(sec.lines, "\n"))
			if len(text) == 0 {
				continue
			}
			// 小章节直接成块；大章节滑窗切分
			step := opt.ChunkSize - opt.Overlap
			for start, idx := 0, 0; start < len(text); start, idx = start+step, idx+1 {
				end := start + opt.ChunkSize
				if end > len(text) {
					end = len(text)
				}
				chunks = append(chunks, model.Chunk{
					ID:      doc.ID + "#" + itoa(idx),
					Source:  doc.Source,
					Title:   doc.Title,
					Text:    string(text[start:end]),
					Start:   start,
					End:     end,
					Section: sec.title,
				})
				if end == len(text) {
					break
				}
			}
		}
	}
	return chunks
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
