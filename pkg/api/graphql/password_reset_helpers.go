package graph

// 密码重置审计辅助（非 resolver，gqlgen 不管理本文件）。
// 密码重置三阶段（requested / verified / completed）均写审计记录，
// EmailHash 脱敏，满足「恢复操作审计留痕」要求。

import (
	types "github.com/computeflux/tee-provider/pkg/storage"
	"github.com/computeflux/tee-provider/pkg/util"
)

// auditPasswordReset 写入密码重置审计记录（脱敏：只存 email 哈希）。
func auditPasswordReset(email, action, detail string) {
	rec, err := types.PutPasswordResetAudit(types.HashEmailKey(email), action, detail)
	if err != nil {
		util.LogWithYellow("PasswordReset", "audit write failed:", action, err)
		return
	}
	util.LogWithYellow("PasswordReset", "audit:", action, "emailHash:", types.HashEmailKey(email), "auditID:", rec.ID)
}
