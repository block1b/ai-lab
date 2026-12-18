// plan/resolve.go — 步骤参数引用解析：把 plan 阶段写死的 {{stepID.field}} 占位符
// 在执行时替换为上游步骤的真实输出值。这是 Plan 模式补上"数据依赖"的一层——
// DependsOn 只管顺序与成败传播，本文件负责把上游 Output 注入下游 Args。
//
// 语法：Args 里任意 JSON 字符串值写成 "{{s1.value}}" 或嵌在文本里
// "本期 {{s1.value}} 亿元"。占位符独占字符串时按原类型注入（数字仍是数字），
// 内嵌时按文本拼接。字段路径支持点号嵌套（{{s1.data.value}}）。
package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

var argRefRE = regexp.MustCompile(`\{\{\s*([A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*)\s*\}\}`)

// resolveArgs 解析 args 中的引用，done 是已完成步骤的结果集合（含断点恢复的步骤）。
// 无占位符时原样返回，不做 JSON 编解码（避免"频繁 map json 编解码"）。
// 上游未完成/失败/字段不存在/输出非 JSON → 返回可读错误，由调用方把该步记失败。
func resolveArgs(args string, done map[string]*StepResult) (string, error) {
	if !strings.Contains(args, "{{") {
		return args, nil
	}
	var root any
	if err := json.Unmarshal([]byte(args), &root); err != nil {
		return "", fmt.Errorf("参数含引用但不是合法 JSON: %w", err)
	}
	resolved, err := resolveArgValue(root, done)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(resolved)
	if err != nil {
		return "", fmt.Errorf("引用替换后序列化失败: %w", err)
	}
	return string(b), nil
}

// resolveArgValue 递归遍历 JSON 值树，替换字符串里的引用。
func resolveArgValue(v any, done map[string]*StepResult) (any, error) {
	switch x := v.(type) {
	case string:
		// 整串就是一个引用 → 按原类型注入（数字/布尔/对象都保持类型）
		if m := argRefRE.FindStringSubmatch(x); len(m) == 2 && m[0] == x {
			return lookupArgRef(m[1], done)
		}
		// 引用嵌在文本里 → 字符串化拼接
		if !argRefRE.MatchString(x) {
			return x, nil
		}
		var firstErr error
		out := argRefRE.ReplaceAllStringFunc(x, func(raw string) string {
			m := argRefRE.FindStringSubmatch(raw)
			val, err := lookupArgRef(m[1], done)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return raw
			}
			return scalarText(val)
		})
		if firstErr != nil {
			return nil, firstErr
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			r, err := resolveArgValue(val, done)
			if err != nil {
				return nil, fmt.Errorf("参数字段 %q: %w", k, err)
			}
			out[k] = r
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			r, err := resolveArgValue(val, done)
			if err != nil {
				return nil, fmt.Errorf("参数数组第 %d 项: %w", i, err)
			}
			out[i] = r
		}
		return out, nil
	default:
		return v, nil
	}
}

// lookupArgRef 按 stepID.field 从已完成结果里取值。
// 无字段（{{s1}}）时返回整个 Output 字符串；有字段时要求 Output 是 JSON 对象。
func lookupArgRef(ref string, done map[string]*StepResult) (any, error) {
	parts := strings.Split(ref, ".")
	stepID := parts[0]
	r, ok := done[stepID]
	if !ok {
		return nil, fmt.Errorf("引用 %q 失败：步骤 %s 尚未完成", ref, stepID)
	}
	if r.Error != "" || r.Skipped {
		return nil, fmt.Errorf("引用 %q 失败：上游步骤 %s 失败或跳过", ref, stepID)
	}
	if r.Output == "" {
		return nil, fmt.Errorf("引用 %q 失败：步骤 %s 无输出", ref, stepID)
	}
	if len(parts) == 1 {
		return r.Output, nil
	}
	var root any
	if err := json.Unmarshal([]byte(r.Output), &root); err != nil {
		return nil, fmt.Errorf("引用 %q 失败：步骤 %s 输出不是 JSON（%s）", ref, stepID, r.Output)
	}
	cur := root
	for _, p := range parts[1:] {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("引用 %q 失败：路径 %q 处不是 JSON 对象", ref, p)
		}
		cur, ok = obj[p]
		if !ok {
			return nil, fmt.Errorf("引用 %q 失败：字段 %q 不存在", ref, p)
		}
	}
	return cur, nil
}

// scalarText 把注入值转成文本，供内嵌引用拼接用。
func scalarText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		s := string(b)
		if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
			return s[1 : len(s)-1]
		}
		return s
	}
}
