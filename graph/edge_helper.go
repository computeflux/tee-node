package graph

import (
	"sort"

	"github.com/computeflux/tee-provider/pkg/model"
)

// modelRank 是 models 列表条目的排行依据：provider 维度的累计调用次数与成功率（基点）。
type modelRank struct {
	providerID  uint64
	requests    uint64
	successRate uint32
}

// rankedModel 把列表条目与其排行依据绑定，排序后仍能取回原条目。
type rankedModel struct {
	item *model.ModelInfoWithProvider
	rank modelRank
}

// rankLess 定义排行规则：调用次数多者优先，次数相同则成功率高者优先。
func rankLess(a, b modelRank) bool {
	if a.requests != b.requests {
		return a.requests > b.requests
	}
	return a.successRate > b.successRate
}

// sortRanked 按排行规则稳定排序，同分条目保持索引原有顺序。
func sortRanked(items []rankedModel) {
	sort.SliceStable(items, func(i, j int) bool {
		return rankLess(items[i].rank, items[j].rank)
	})
}

// aggregateRouteRank 用路由成员模型的 provider 统计估算路由热度。
// provider 的调用次数是 provider 维度的累计值：同一 provider 的多个成员模型只计一次，
// 路由成功率按各 provider 的调用次数加权。没有可用成员或成员均无调用记录时返回零值。
func aggregateRouteRank(modelIDs []uint64, ranks map[uint64]modelRank) modelRank {
	seen := make(map[uint64]struct{}, len(modelIDs))
	var requests, weighted uint64
	for _, id := range modelIDs {
		r, ok := ranks[id]
		if !ok {
			continue
		}
		if _, dup := seen[r.providerID]; dup {
			continue
		}
		seen[r.providerID] = struct{}{}
		requests += r.requests
		weighted += r.requests * uint64(r.successRate)
	}
	if requests == 0 {
		return modelRank{}
	}
	return modelRank{requests: requests, successRate: uint32(weighted / requests)}
}
