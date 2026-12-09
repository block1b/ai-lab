// Package embed 提供向量化接口与两种实现。
// HashEmbedder：离线、零成本、确定性，用于无 Key 环境跑通全链路与评估。
// EinoEmbedder：通过 Eino OpenAI 兼容组件接真实 embedding 服务。
// 两者实现同一接口，业务层无感知——这就是"可插拔模型层"的价值。
package embed

import (
	"context"
	"hash/fnv"
	"math"
	"unicode"

	openaiemb "github.com/cloudwego/eino-ext/components/embedding/openai"
	"github.com/cloudwego/eino/components/embedding"
)

// Embedder 向量化接口。
type Embedder interface {
	EmbedStrings(ctx context.Context, texts []string) ([][]float64, error)
	Dim() int
}

// HashEmbedder 字符 bigram 哈希投影 + L2 归一化。
// 无语义但确定性、可离线；配合 BM25 混合足以演示工程链路。
type HashEmbedder struct{ DimSize int }

func NewHashEmbedder(dim int) *HashEmbedder {
	if dim <= 0 {
		dim = 256
	}
	return &HashEmbedder{DimSize: dim}
}

func (h *HashEmbedder) Dim() int { return h.DimSize }

func (h *HashEmbedder) EmbedStrings(_ context.Context, texts []string) ([][]float64, error) {
	out := make([][]float64, len(texts))
	for i, t := range texts {
		v := make([]float64, h.DimSize)
		runes := []rune(t)
		for j := 0; j < len(runes); j++ {
			// 单字 + 相邻两字组合，兼顾中文与英文数字
			h.add(v, string(runes[j]))
			if j+1 < len(runes) && !unicode.IsSpace(runes[j+1]) {
				h.add(v, string(runes[j:j+2]))
			}
		}
		norm := 0.0
		for _, x := range v {
			norm += x * x
		}
		norm = math.Sqrt(norm)
		if norm > 0 {
			for k := range v {
				v[k] /= norm
			}
		}
		out[i] = v
	}
	return out, nil
}

func (h *HashEmbedder) add(v []float64, token string) {
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(token))
	idx := int(hash.Sum64() % uint64(h.DimSize))
	v[idx]++
}

// EinoEmbedder 用真实 embedding 模型，配置从环境变量读取。
type EinoEmbedder struct {
	inner embedding.Embedder
	dim   int
}

// NewEinoEmbedder 构造真实向量化器。dim 需与模型一致（如 text-embedding-v3 = 1024）。
func NewEinoEmbedder(ctx context.Context, apiKey, baseURL, model string, dim int) (*EinoEmbedder, error) {
	e, err := openaiemb.NewEmbedder(ctx, &openaiemb.EmbeddingConfig{
		APIKey: apiKey, BaseURL: baseURL, Model: model,
	})
	if err != nil {
		return nil, err
	}
	return &EinoEmbedder{inner: e, dim: dim}, nil
}

func (e *EinoEmbedder) Dim() int { return e.dim }

func (e *EinoEmbedder) EmbedStrings(ctx context.Context, texts []string) ([][]float64, error) {
	return e.inner.EmbedStrings(ctx, texts)
}
