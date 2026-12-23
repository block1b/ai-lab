// supervisor/batch.go — 分批派发计划：把契约依赖编译成专家执行批次。
//
// Supervisor 默认一次扇出全部专家；当契约声明 DependsOn 时，
// 按依赖拓扑分层，让前一批先发布 evidence 到背景、后一批再作为 SystemMessage 读取，
// 避免同批并发时背景交接靠时序竞态。与 Plan 的 DAG 不同：
// 这里只分层不传参，数据交接靠背景文本而非精确参数引用。
package main

// planBatches 按契约 DependsOn 把 specialists 分成有序批次。
// 只考虑同在 specialists 内的依赖；依赖未选中则忽略，无依赖时退化为单批并发。
// 若出现环，剩余专家整体并入最后一批，保证不丢专家也不阻塞运行。
func planBatches(specialists []string, contracts []RouteContract) [][]string {
	if len(specialists) == 0 {
		return nil
	}
	selected := make(map[string]bool, len(specialists))
	for _, s := range specialists {
		selected[s] = true
	}
	deps := make(map[string]map[string]bool, len(specialists))
	for _, s := range specialists {
		m := map[string]bool{}
		if c, ok := contractByName(contracts, s); ok {
			for _, d := range c.DependsOn {
				if d != "" && d != s && selected[d] {
					m[d] = true
				}
			}
		}
		deps[s] = m
	}
	done := map[string]bool{}
	var batches [][]string
	remaining := append([]string(nil), specialists...)
	for len(remaining) > 0 {
		var batch, next []string
		var readyNow []string
		for _, s := range remaining {
			ready := true
			for d := range deps[s] {
				if !done[d] {
					ready = false
					break
				}
			}
			if ready {
				batch = append(batch, s)
				readyNow = append(readyNow, s)
			} else {
				next = append(next, s)
			}
		}
		if len(batch) == 0 {
			batches = append(batches, append([]string(nil), remaining...))
			break
		}
		// 轮末统一提交：同轮新完成的专家不能解锁同轮下游，链式依赖才会逐批展开。
		for _, s := range readyNow {
			done[s] = true
		}
		batches = append(batches, batch)
		remaining = next
	}
	return batches
}

// withBatches 把分批计划附着到路由决策；Batches 为空时派发层回退为单批。
// 规则路由与模型路由共用它：模型决定"派谁"，契约决定"分几批"。
func withBatches(d routeDecision, contracts []RouteContract) routeDecision {
	if len(d.Specialists) == 0 {
		return d
	}
	d.Batches = planBatches(d.Specialists, contracts)
	return d
}
