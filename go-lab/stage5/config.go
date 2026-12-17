// stage5/config.go — 本阶段自包含的模型配置。
//
// 刻意不引用 pkg/config 或其他 stage：stage5 要能被单独拷贝、单独迭代，
// 后续对比各阶段实现时不会因为公共包改动而互相影响。
package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	openaimodel "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
)

// envPath 指向 Python 版 stage1/.env，Go 各阶段复用同一份 Key。
// 本文件在 go-lab/stage5，往上两级是 ai-lab。
func envPath() string {
	_, thisFile, _, _ := runtime.Caller(0)
	dir := filepath.Dir(thisFile)
	return filepath.Clean(filepath.Join(dir, "..", "..", "stage1", ".env"))
}

// loadEnv 读取 KEY=VALUE，已存在的环境变量优先，不覆盖。
func loadEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("打开 .env 失败 (%s): %w", path, err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key, val := strings.TrimSpace(parts[0]), strings.Trim(strings.TrimSpace(parts[1]), "\"'")
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, val)
		}
	}
	return scanner.Err()
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// newChatModel 用 Eino 的 OpenAI 兼容组件接千问。
// temperature 传 nil 表示让服务端用默认值。
func newChatModel(ctx context.Context, temperature *float32) (model.ChatModel, error) {
	_ = loadEnv(envPath()) // .env 不存在时仍允许用系统环境变量
	key := os.Getenv("DASHSCOPE_API_KEY")
	if key == "" {
		return nil, fmt.Errorf("未找到 DASHSCOPE_API_KEY，请检查 %s 或系统环境变量", envPath())
	}
	return openaimodel.NewChatModel(ctx, &openaimodel.ChatModelConfig{
		APIKey:      key,
		BaseURL:     envOr("QWEN_BASE_URL", "https://dashscope.aliyuncs.com/compatible-mode/v1"),
		Model:       envOr("QWEN_MODEL", "qwen-plus"),
		Temperature: temperature,
	})
}
