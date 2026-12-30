package indexer

// Rank 是模型/路由列表条目的排行依据：provider 维度的累计调用次数与成功率
// （基点）。GraphQL 的 Models 查询与 REST 的 /v1/models 目录共用同一套排行
// 规则，统一放在这里，避免两处各自实现后排序结果悄悄分叉。
type Rank struct {
	ProviderID  uint64
	Requests    uint64
	SuccessRate uint32
}

// RankLess 定义排行规则：调用次数多者优先，次数相同则成功率高者优先。
func RankLess(a, b Rank) bool {
	if a.Requests != b.Requests {
		return a.Requests > b.Requests
	}
	return a.SuccessRate > b.SuccessRate
}

// AggregateRouteRank 用路由成员模型的 provider 统计估算路由热度。
// provider 的调用次数是 provider 维度的累计值：同一 provider 的多个成员模型只计一次，
// 路由成功率按各 provider 的调用次数加权。没有可用成员或成员均无调用记录时返回零值。
func AggregateRouteRank(modelIDs []uint64, ranks map[uint64]Rank) Rank {
	seen := make(map[uint64]struct{}, len(modelIDs))
	var requests, weighted uint64
	for _, id := range modelIDs {
		r, ok := ranks[id]
		if !ok {
			continue
		}
		if _, dup := seen[r.ProviderID]; dup {
			continue
		}
		seen[r.ProviderID] = struct{}{}
		requests += r.Requests
		weighted += r.Requests * uint64(r.SuccessRate)
	}
	if requests == 0 {
		return Rank{}
	}
	return Rank{Requests: requests, SuccessRate: uint32(weighted / requests)}
}
