// plan/step.go — Step DAG：步骤类型、依赖校验、拓扑分层。
//
// 方案二相对 stage4 planning.go 的核心升级之一：步骤从 []string 变成
// []Step{ID, Tool, Args, DependsOn}，从"线性序列"变成"可并发的有向无环图"。
// 本文件只做纯数据结构与图算法，不碰模型/工具，便于离线单测。
package main

import (
	"fmt"
	"sort"
	"strings"
)

// Step 是一个可执行步骤。Args 是工具参数的 JSON 字符串（透传给 InvokableRun）。
// DependsOn 引用其他步骤的 ID；同层无依赖的步骤可并发执行。
type Step struct {
	ID        string   `json:"id" jsonschema:"required,minLength=1" jsonschema_description:"步骤唯一标识，如 s1"`
	Tool      string   `json:"tool" jsonschema:"required" jsonschema_description:"要调用的工具名，必须是允许列表中的一个"`
	Args      string   `json:"args" jsonschema:"required" jsonschema_description:"工具参数，JSON 字符串；需要上游输出时用 {{步骤id.字段}} 引用"`
	DependsOn []string `json:"depends_on" jsonschema_description:"依赖的步骤 ID 列表，可为空"`
}

// planInput 是 submit_plan 工具的参数，即规划阶段的 Structured Output。
type planInput struct {
	Steps []Step `json:"steps" jsonschema:"required,minItems=1" jsonschema_description:"拆解后的步骤 DAG，至少一步"`
}

// allowedTools 与 tools.go 内联工具集一一对应；规划器不得发明工具名。
var allowedTools = map[string]bool{
	"calculate": true, "growth_rate": true, "get_metric": true, "rag_search": true,
}

// validateDAG 校验步骤图：ID 唯一、工具合法、依赖存在、无环。
func validateDAG(steps []Step) error {
	if len(steps) == 0 {
		return fmt.Errorf("计划为空")
	}
	seen := make(map[string]bool, len(steps))
	for i, s := range steps {
		if strings.TrimSpace(s.ID) == "" {
			return fmt.Errorf("第 %d 步 ID 为空", i)
		}
		if seen[s.ID] {
			return fmt.Errorf("步骤 ID 重复: %s", s.ID)
		}
		seen[s.ID] = true
		if !allowedTools[s.Tool] {
			return fmt.Errorf("步骤 %s 的工具 %q 不在允许列表", s.ID, s.Tool)
		}
	}
	for _, s := range steps {
		for _, dep := range s.DependsOn {
			if !seen[dep] {
				return fmt.Errorf("步骤 %s 依赖不存在的 ID: %s", s.ID, dep)
			}
			if dep == s.ID {
				return fmt.Errorf("步骤 %s 不能依赖自身", s.ID)
			}
		}
	}
	_, err := topoLayers(steps) // 有环会在 Kahn 里报错
	return err
}

// topoLayers 用 Kahn 算法分层：返回值每个切片内无相互依赖，可并发执行。
// 同层按 ID 排序，保证调度顺序稳定（可复现、可比对）。
func topoLayers(steps []Step) ([][]Step, error) {
	indeg := make(map[string]int, len(steps))
	next := make(map[string][]string, len(steps))
	byID := make(map[string]Step, len(steps))
	for _, s := range steps {
		indeg[s.ID] = len(s.DependsOn)
		byID[s.ID] = s
		for _, dep := range s.DependsOn {
			next[dep] = append(next[dep], s.ID)
		}
	}
	ready := make([]string, 0, len(steps))
	for id, d := range indeg {
		if d == 0 {
			ready = append(ready, id)
		}
	}
	sort.Strings(ready)

	// 以下是个广度遍历吧？
	layers := make([][]Step, 0)
	for len(ready) > 0 {
		layer := make([]Step, 0, len(ready))
		var follow []string
		for _, id := range ready {
			layer = append(layer, byID[id])
			for _, child := range next[id] {
				indeg[child]--
				if indeg[child] == 0 {
					follow = append(follow, child)
				}
			}
		}
		layers = append(layers, layer)
		sort.Strings(follow)
		ready = follow
	}

	total := 0
	for _, l := range layers {
		total += len(l)
	}
	if total != len(steps) {
		return nil, fmt.Errorf("步骤图存在环：仅 %d/%d 步可调度", total, len(steps))
	}
	return layers, nil
}
