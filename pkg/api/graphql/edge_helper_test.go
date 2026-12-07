package graph

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/computeflux/tee-provider/pkg/model"
)

func TestRankLess(t *testing.T) {
	// 调用次数优先
	assert.True(t, rankLess(modelRank{requests: 10}, modelRank{requests: 5}))
	assert.False(t, rankLess(modelRank{requests: 5}, modelRank{requests: 10}))

	// 次数相同比成功率
	assert.True(t, rankLess(modelRank{requests: 5, successRate: 9900}, modelRank{requests: 5, successRate: 9000}))
	assert.False(t, rankLess(modelRank{requests: 5, successRate: 9000}, modelRank{requests: 5, successRate: 9900}))

	// 完全同分
	assert.False(t, rankLess(modelRank{requests: 5, successRate: 9000}, modelRank{requests: 5, successRate: 9000}))
}

func TestSortRanked(t *testing.T) {
	items := []rankedModel{
		{item: &model.ModelInfoWithProvider{ID: 1}, rank: modelRank{requests: 10, successRate: 9000}},
		{item: &model.ModelInfoWithProvider{ID: 2}, rank: modelRank{requests: 100, successRate: 5000}},
		{item: &model.ModelInfoWithProvider{ID: 3}, rank: modelRank{requests: 10, successRate: 9900}},
		{item: &model.ModelInfoWithProvider{ID: 4}, rank: modelRank{requests: 10, successRate: 9000}},
		{item: &model.ModelInfoWithProvider{ID: 5}},
	}

	sortRanked(items)

	got := make([]int, len(items))
	for i, it := range items {
		got[i] = it.item.ID
	}
	// 2 调用次数最高；3 与 1/4 同次数但成功率更高；1 与 4 同分保持原顺序；5 无调用记录垫底。
	assert.Equal(t, []int{2, 3, 1, 4, 5}, got)
}

func TestAggregateRouteRank(t *testing.T) {
	ranks := map[uint64]modelRank{
		1: {providerID: 7, requests: 100, successRate: 10000},
		2: {providerID: 7, requests: 100, successRate: 10000}, // 同一 provider 只计一次
		3: {providerID: 8, requests: 300, successRate: 5000},
		// 4 不在可用模型中，应被忽略
	}

	got := aggregateRouteRank([]uint64{1, 2, 3, 4}, ranks)
	// requests = 100 + 300 = 400；成功率按次数加权: (100*10000 + 300*5000) / 400 = 6250
	assert.Equal(t, modelRank{requests: 400, successRate: 6250}, got)
}

func TestAggregateRouteRank_NoBackend(t *testing.T) {
	assert.Equal(t, modelRank{}, aggregateRouteRank(nil, nil))
	assert.Equal(t, modelRank{}, aggregateRouteRank([]uint64{1, 2}, map[uint64]modelRank{
		1: {providerID: 7},
		2: {providerID: 8},
	}))
}
