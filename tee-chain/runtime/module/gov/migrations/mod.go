package migrations

import "github.com/computeflux/tee-provider/tee-chain/runtime/store"

// Migration 按目标版本执行存量数据迁移。
//
// 全新链（创世起即用当前编码）没有存量历史数据，历史迁移 V14–V36 已全部删除。
// 未来改存储编码时在此登记新版本迁移，规范见 docs（gov/migrations 范例：
// 幂等、只重写编码、单条解码失败跳过不中断）。
func Migration(newVersion uint32, api store.ContractApi) error {
	return nil
}
