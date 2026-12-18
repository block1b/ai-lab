// stage5/validate.go — 工具入参校验（内联自包含，不引用 stage4/validate.go）。
package main

import (
	"fmt"
	"strings"
)

func validateCalc(in *calcInput) error {
	if in == nil || strings.TrimSpace(in.Expression) == "" {
		return fmt.Errorf("expression 不能为空")
	}
	for _, r := range in.Expression {
		if !((r >= '0' && r <= '9') || strings.ContainsRune("+-*/%(). ", r)) {
			return fmt.Errorf("expression 含非法字符 %q", r)
		}
	}
	return nil
}

func validateGrowth(in *growthInput) error {
	if in == nil {
		return fmt.Errorf("参数为空")
	}
	if in.Previous == 0 {
		return fmt.Errorf("previous 不能为 0")
	}
	return nil
}

func validateMetric(in *metricInput) error {
	if in == nil {
		return fmt.Errorf("参数为空")
	}
	years := map[int]bool{2023: true, 2024: true}
	if !years[in.Year] {
		return fmt.Errorf("year 仅支持 2023/2024，实际 %d", in.Year)
	}
	metrics := map[string]bool{
		"revenue": true, "net_profit": true, "gross_margin": true,
		"rd_spend": true, "overseas_ratio": true,
	}
	if !metrics[in.Metric] {
		return fmt.Errorf("未知 metric: %s", in.Metric)
	}
	return nil
}

func validateSearch(in *searchInput) error {
	if in == nil || strings.TrimSpace(in.Query) == "" {
		return fmt.Errorf("query 不能为空")
	}
	return nil
}
