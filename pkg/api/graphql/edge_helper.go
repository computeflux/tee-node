package graph

import (
	"sort"

	"github.com/computeflux/tee-provider/pkg/indexer"
	"github.com/computeflux/tee-provider/pkg/model"
)

// rankedModel 把列表条目与其排行依据绑定，排序后仍能取回原条目。
type rankedModel struct {
	item *model.ModelInfoWithProvider
	rank indexer.Rank
}

// sortRanked 按 indexer.RankLess 的排行规则稳定排序，同分条目保持索引原有顺序。
func sortRanked(items []rankedModel) {
	sort.SliceStable(items, func(i, j int) bool {
		return indexer.RankLess(items[i].rank, items[j].rank)
	})
}
