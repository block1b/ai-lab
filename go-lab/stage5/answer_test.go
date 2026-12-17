package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool/utils"
)

func TestParseAnswerRejectsMissingEvidenceOnOK(t *testing.T) {
	bad := `{"status":"ok","conclusion":"增长","evidence":"无数字","source":"get_metric","confidence":"high"}`
	if _, err := parseAnswer(bad); err == nil {
		t.Fatal("status=ok 但 evidence 无数字应被拒收")
	}
	good := `{"status":"ok","conclusion":"营收12.8亿","evidence":"12.8/10-1=28%","source":"get_metric","confidence":"high"}`
	ans, err := parseAnswer(good)
	if err != nil || ans.Conclusion != "营收12.8亿" || ans.isRefusal() {
		t.Fatalf("合法提交应通过: %+v err=%v", ans, err)
	}
}

func TestParseAnswerAllowsRefusal(t *testing.T) {
	// 工具无相关数据时的合法拒答：evidence 不含数字也应通过。
	refusal := `{"status":"insufficient_evidence","conclusion":"现有工具无法回答该问题","evidence":"无可用数据","source":"get_metric","confidence":"low"}`
	ans, err := parseAnswer(refusal)
	if err != nil {
		t.Fatalf("拒答应通过: %v", err)
	}
	if !ans.isRefusal() || ans.Status != statusRefuse {
		t.Fatalf("应标记为拒答: %+v", ans)
	}
}

func TestParseAnswerRejectsUnknownStatus(t *testing.T) {
	bad := `{"status":"unknown","conclusion":"增长","evidence":"12.8亿","source":"get_metric","confidence":"high"}`
	if _, err := parseAnswer(bad); err == nil {
		t.Fatal("未知 status 应被拒收")
	}
	// status 缺失同样不合法（required 的应用层兜底）。
	missing := `{"conclusion":"增长","evidence":"12.8亿","source":"get_metric","confidence":"high"}`
	if _, err := parseAnswer(missing); err == nil {
		t.Fatal("status 缺失应被拒收")
	}
}

func TestParseAnswerRejectsInvalidJSON(t *testing.T) {
	if _, err := parseAnswer("不是 JSON"); err == nil {
		t.Fatal("非 JSON 输出应被拒收")
	}
}

// TestSubmitSchemaIsStrict 验证 InferTool 从 submitInput 反射出的 JSON Schema：
// 五个字段 required、status / confidence enum、additionalProperties=false。
// evidence 不再带静态 pattern——"status=ok 才需数字"是跨字段条件，由 validate() 承担。
func TestSubmitSchemaIsStrict(t *testing.T) {
	ctx := context.Background()
	tl, err := utils.InferTool("submit_answer", "提交最终答案", submitFn)
	if err != nil {
		t.Fatalf("InferTool 失败: %v", err)
	}
	info, err := tl.Info(ctx)
	if err != nil {
		t.Fatalf("Info 失败: %v", err)
	}
	sc, err := info.ParamsOneOf.ToJSONSchema()
	if err != nil || sc == nil {
		t.Fatalf("ToJSONSchema 失败: %v", err)
	}
	b, _ := json.Marshal(sc)
	raw := string(b)
	t.Logf("submit_answer schema: %s", raw)

	// 五个字段全部 required
	if len(sc.Required) != 5 {
		t.Fatalf("应有 5 个 required 字段，实际 %v", sc.Required)
	}
	for _, k := range []string{"status", "conclusion", "evidence", "source", "confidence"} {
		found := false
		for _, r := range sc.Required {
			if r == k {
				found = true
			}
		}
		if !found {
			t.Fatalf("%q 未在 required 中: %v", k, sc.Required)
		}
	}
	// additionalProperties=false：FalseSchema 布尔字段私有，直接断言序列化结果。
	if !strings.Contains(raw, `"additionalProperties":false`) {
		t.Fatalf("additionalProperties 应为 false，实际 raw=%s", raw)
	}
	// status enum 含 ok / insufficient_evidence
	st, ok := sc.Properties.Get("status")
	if !ok {
		t.Fatal("schema 缺 status 字段")
	}
	if len(st.Enum) != 2 || !strings.Contains(raw, "insufficient_evidence") {
		t.Fatalf("status 应有 ok/insufficient_evidence 两个枚举，实际 %v", st.Enum)
	}
	// confidence enum
	cf, ok := sc.Properties.Get("confidence")
	if !ok {
		t.Fatal("schema 缺 confidence 字段")
	}
	if len(cf.Enum) != 3 || !strings.Contains(raw, "medium") {
		t.Fatalf("confidence 应有 high/medium/low 三个枚举，实际 %v", cf.Enum)
	}
	// evidence 不再有静态 pattern（否则拒答路径被挡）
	ev, ok := sc.Properties.Get("evidence")
	if !ok {
		t.Fatal("schema 缺 evidence 字段")
	}
	if ev.Pattern != "" {
		t.Fatalf("evidence 不应带无条件 pattern，实际 %q", ev.Pattern)
	}
}
