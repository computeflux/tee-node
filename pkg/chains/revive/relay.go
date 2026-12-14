package revive

import (
	"github.com/computeflux/tee-provider/pkg/chaintypes"
	chain "github.com/wetee-dao/ink.go"
)

// GetLatestNonce 查询主链合约最新事件 nonce | Query latest event nonce on main chain contract
func (c *Contract) GetLatestNonce() (uint64, error) {
	param := chain.DefaultParamWithOrigin(c.signer.AccountID())
	v, _, err := c.token.QueryGetLatestNonce(param)
	if err != nil || v == nil {
		return 0, err
	}
	return uint64(*v), nil
}

// GetRelayEvents 批量查询 events (from..=to) | Batch query events from..=to
//
// 新版合约 get_events 带 limit 参数，单次最多返回 100 条（合约内 MAX_QUERY_ITEMS，
// 超出部分静默截断）；区间超过 100 时由 worker 的 relayCache（cachedMax）在下一轮
// tick 续拉剩余 nonce，不会丢事件。
func (c *Contract) GetRelayEvents(from, to uint64) ([]chaintypes.RelayEvent, error) {
	param := chain.DefaultParamWithOrigin(c.signer.AccountID())
	records, _, err := c.token.QueryGetEvents(from, to, maxQueryLimit, param)
	if err != nil {
		return nil, err
	}
	if records == nil || len(*records) == 0 {
		return nil, nil
	}
	events := make([]chaintypes.RelayEvent, 0, len(*records))
	for _, rec := range *records {
		events = append(events, chaintypes.RelayEvent{
			TargetContract: rec.TargetContract,
			EventType:      rec.EventType,
			EventData:      rec.EventData,
		})
	}
	return events, nil
}
