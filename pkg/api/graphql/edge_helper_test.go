package graph

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/computeflux/tee-provider/pkg/indexer"
	"github.com/computeflux/tee-provider/pkg/model"
)

func TestSortRanked(t *testing.T) {
	items := []rankedModel{
		{item: &model.ModelInfoWithProvider{ID: 1}, rank: indexer.Rank{Requests: 10, SuccessRate: 9000}},
		{item: &model.ModelInfoWithProvider{ID: 2}, rank: indexer.Rank{Requests: 100, SuccessRate: 5000}},
		{item: &model.ModelInfoWithProvider{ID: 3}, rank: indexer.Rank{Requests: 10, SuccessRate: 9900}},
		{item: &model.ModelInfoWithProvider{ID: 4}, rank: indexer.Rank{Requests: 10, SuccessRate: 9000}},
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
