package graph

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/99designs/gqlgen/graphql"
	contract "github.com/computeflux/tee-provider/pkg/contract"
	gateway "github.com/computeflux/tee-provider/pkg/services/gateway/api"
	types "github.com/computeflux/tee-provider/pkg/storage"
	teechain "github.com/computeflux/tee-provider/tee-chain"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

var (
	gatewayTokenCtxKey = &contextKey{"gateway_token"}
)

type contextKey struct {
	name string
}

// GatewayTokenFromContext extracts the authenticated gateway token from context.
// Returns nil if no token was injected by AuthMiddleware.
func GatewayTokenFromContext(ctx context.Context) *types.GatewayTokenInfo {
	token, _ := ctx.Value(gatewayTokenCtxKey).(*types.GatewayTokenInfo)
	return token
}

// AuthCheck checks the API key is valid via context.
func AuthCheck(ctx context.Context, obj any, next graphql.Resolver) (res any, err error) {
	token := GatewayTokenFromContext(ctx)
	if token == nil {
		err = gqlerror.Errorf("Please log in first.")
		return
	}
	if !token.IsActive {
		err = gqlerror.Errorf("API key is inactive.")
		return
	}
	return next(ctx)
}

// AuthMiddleware creates a middleware that decodes the Authorization header
// and validates the API Key (shared with REST Gateway).
func AuthMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := initToken(r)

			// put it in context
			ctx := context.WithValue(r.Context(), gatewayTokenCtxKey, token)

			// and call the next with our new context
			r = r.WithContext(ctx)
			next.ServeHTTP(w, r)
		})
	}
}

// initToken decodes the Authorization header and validates the API Key.
// Supports: Bearer <apiKey>
func initToken(r *http.Request) *types.GatewayTokenInfo {
	header := r.Header
	token, ok := header["Authorization"]
	if !ok || len(token) == 0 {
		return nil
	}

	raw := token[0]

	// Try Bearer API Key
	if strings.HasPrefix(raw, "Bearer ") {
		key := strings.TrimPrefix(raw, "Bearer ")
		return gateway.FindTokenByKey(key)
	}

	// Fallback: bare API Key
	return gateway.FindTokenByKey(raw)
}

var authStoreAuthUserFn = contract.AuthStoreAuthUser

// storeAuthUserToChain 同步将 AuthUser 快照写入链上合约（带重试）。
// AuthUser.Email 字段已存放 HashEmailKey 后的值（见 VerifyOtp/SocialLogin/SetPassword），
// 直接拼接即可，避免二次哈希导致读侧（getAuthUserFromContract）读不到。
func storeAuthUserToChain(chain *teechain.TeeChain, plain []byte, emailKey string) error {
	key := "auth_user:" + emailKey
	const maxRetries = 3
	var lastErr error
	for i := 0; i < maxRetries; i++ {
		if i > 0 {
			time.Sleep(time.Duration(i) * 500 * time.Millisecond)
		}
		if lastErr = authStoreAuthUserFn(chain, key, plain); lastErr == nil {
			return nil
		}
	}
	return fmt.Errorf("store auth user %s to chain after %d retries: %w", emailKey, maxRetries, lastErr)
}

// persistAuthUserToChain 异步上链 AuthUser，支持跨节点登录（带重试和可观测性）。
// 用于无需确认上链落地结果的流程；需要「失败即回滚」的流程（如密码重置）
// 使用 persistAuthUserToChainSync。
func persistAuthUserToChain(chain *teechain.TeeChain, user *types.AuthUser) {
	if chain == nil || user == nil {
		return
	}
	// 启动 goroutine 前先序列化快照：调用方可能在返回后继续修改 user 指针
	// （数据竞争），goroutine 内读取指针不安全；快照保证上链内容为本次调用
	// 时的状态。
	plain, err := json.Marshal(user)
	if err != nil {
		fmt.Printf("[AUTH] failed to marshal auth user %s: %v\n", user.Email, err)
		return
	}
	emailKey := user.Email
	go func() {
		if err := storeAuthUserToChain(chain, plain, emailKey); err != nil {
			fmt.Printf("[AUTH] %v\n", err)
		}
	}()
}

// persistAuthUserToChainSync 同步上链 AuthUser 并返回结果。
// 用于必须确认链上落地的流程（如密码重置）：失败时调用方需回滚并向客户端
// 返回错误——fire-and-forget 会让客户端收到成功而链上仍是旧密码材料，本地
// 缓存 TTL 过期后即落入「旧密码过验证却解不开密文、新密码能解密却被登录
// 拒绝」的不可用中间态。chain 为 nil（测试/本地模式）时视为成功。
func persistAuthUserToChainSync(chain *teechain.TeeChain, user *types.AuthUser) error {
	if chain == nil {
		return nil
	}
	if user == nil {
		return fmt.Errorf("persist auth user: nil user")
	}
	plain, err := json.Marshal(user)
	if err != nil {
		return fmt.Errorf("marshal auth user: %w", err)
	}
	return storeAuthUserToChain(chain, plain, user.Email)
}
