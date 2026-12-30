package indexer

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRankLess(t *testing.T) {
	// 调用次数优先
	assert.True(t, RankLess(Rank{Requests: 10}, Rank{Requests: 5}))
	assert.False(t, RankLess(Rank{Requests: 5}, Rank{Requests: 10}))

	// 次数相同比成功率
	assert.True(t, RankLess(Rank{Requests: 5, SuccessRate: 9900}, Rank{Requests: 5, SuccessRate: 9000}))
	assert.False(t, RankLess(Rank{Requests: 5, SuccessRate: 9000}, Rank{Requests: 5, SuccessRate: 9900}))

	// 完全同分
	assert.False(t, RankLess(Rank{Requests: 5, SuccessRate: 9000}, Rank{Requests: 5, SuccessRate: 9000}))
}

func TestAggregateRouteRank(t *testing.T) {
	ranks := map[uint64]Rank{
		1: {ProviderID: 7, Requests: 100, SuccessRate: 10000},
		2: {ProviderID: 7, Requests: 100, SuccessRate: 10000}, // 同一 provider 只计一次
		3: {ProviderID: 8, Requests: 300, SuccessRate: 5000},
		// 4 不在可用模型中，应被忽略
	}

	got := AggregateRouteRank([]uint64{1, 2, 3, 4}, ranks)
	// requests = 100 + 300 = 400；成功率按次数加权: (100*10000 + 300*5000) / 400 = 6250
	assert.Equal(t, Rank{Requests: 400, SuccessRate: 6250}, got)
}

func TestAggregateRouteRank_NoBackend(t *testing.T) {
	assert.Equal(t, Rank{}, AggregateRouteRank(nil, nil))
	assert.Equal(t, Rank{}, AggregateRouteRank([]uint64{1, 2}, map[uint64]Rank{
		1: {ProviderID: 7},
		2: {ProviderID: 8},
	}))
}
