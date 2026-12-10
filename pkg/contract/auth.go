// Package contract 是 tee-chain 合约的查询/提交桥接层（auth/gateway）。
//
// 从 tee-chain 迁出：合约桥接不参与共识流程，不应留在共识核心包。所有函数
// 接收 *teechain.TeeChain（借用其合约 runtime 与提交能力），不改链上状态语义。
package contract

import (
	"fmt"

	"github.com/computeflux/tee-provider/pkg/chaintypes"
	teechain "github.com/computeflux/tee-provider/tee-chain"
	contracts "github.com/computeflux/tee-provider/tee-chain/runtime"
	cauth "github.com/computeflux/tee-provider/tee-chain/runtime/module/auth"
	"github.com/computeflux/tee-provider/tee-chain/runtime/store"
)

// runAuthQuery 构造 AuthQuery 并执行 fn，统一处理合约 runtime 的创建与回滚。
func runAuthQuery[T any](chain *teechain.TeeChain, fn func(cauth.AuthQuery) (T, error)) (T, error) {
	return teechain.WithRuntime(chain, func(runtime *contracts.Runtime) (T, error) {
		return fn(cauth.AuthQuery{Auth: *cauth.NewAuth(runtime)})
	})
}

// runAuthSecret 构造 AuthSecret 并执行 fn，统一处理合约 runtime 的创建与回滚。
func runAuthSecret[T any](chain *teechain.TeeChain, fn func(cauth.AuthSecret) (T, error)) (T, error) {
	return teechain.WithRuntime(chain, func(runtime *contracts.Runtime) (T, error) {
		return fn(cauth.AuthSecret{Auth: *cauth.NewAuth(runtime)})
	})
}

// AuthGetAuthUser 查询 Web3Auth 用户信息。
func AuthGetAuthUser(chain *teechain.TeeChain, ref string) (*cauth.AuthUserRecord, error) {
	return runAuthQuery(chain, func(q cauth.AuthQuery) (*cauth.AuthUserRecord, error) {
		return q.GetAuthUser(ref)
	})
}

// AuthStoreAuthUser 将 Web3Auth 用户信息提交到链上合约。
func AuthStoreAuthUser(chain *teechain.TeeChain, ref string, ciphertext []byte) error {
	refBytes, _ := store.ScaleEncode(ref)
	cipherBytes, _ := store.ScaleEncode(ciphertext)
	nonceBytes, _ := store.ScaleEncode([]byte{})
	return chain.SubmitContract("auth", store.MethodToSelectorBytes("store_auth_user"), [][]byte{refBytes, cipherBytes, nonceBytes})
}

// AuthGetPrivateKey 查询用户加密私钥（跨节点同步）。
func AuthGetPrivateKey(chain *teechain.TeeChain, ref string) (*cauth.PrivateKeyRecord, error) {
	return runAuthQuery(chain, func(q cauth.AuthQuery) (*cauth.PrivateKeyRecord, error) {
		return q.GetPrivateKey(ref)
	})
}

// AuthStorePrivateKey 将用户加密私钥提交到链上合约（跨节点同步）。
func AuthStorePrivateKey(chain *teechain.TeeChain, ref string, ciphertext []byte) error {
	refBytes, _ := store.ScaleEncode(ref)
	cipherBytes, _ := store.ScaleEncode(ciphertext)
	nonceBytes, _ := store.ScaleEncode([]byte{})
	return chain.SubmitContract("auth", store.MethodToSelectorBytes("store_private_key"), [][]byte{refBytes, cipherBytes, nonceBytes})
}

// AuthGetConfig 查询认证服务配置（TEE 内部，不对外）。
func AuthGetConfig(chain *teechain.TeeChain) (*cauth.AuthConfig, error) {
	return runAuthSecret(chain, func(s cauth.AuthSecret) (*cauth.AuthConfig, error) {
		return s.GetConfig()
	})
}

// AuthGetPubConfig 查询认证服务配置（对外，已脱敏）。
func AuthGetPubConfig(chain *teechain.TeeChain) (*cauth.AuthConfig, error) {
	return runAuthQuery(chain, func(q cauth.AuthQuery) (*cauth.AuthConfig, error) {
		return q.GetConfig()
	})
}

// AuthSetConfig 设置认证服务业务配置（只含非敏感字段；链上存储）。
// 敏感材料（SMTP 密码/OAuth secret）走 AuthSetSecrets 密文 blob，不经此路径。
func AuthSetConfig(
	chain *teechain.TeeChain,
	smtpHost string, smtpPort uint32,
	smtpUser, smtpFrom, smtpFromName string, mockEmail bool,
	googleID, googleRedirect string,
	githubID, githubRedirect string,
	twitterID, twitterRedirect string,
) error {
	hostBytes, _ := store.ScaleEncode(smtpHost)
	portBytes, _ := store.ScaleEncode(smtpPort)
	userBytes, _ := store.ScaleEncode(smtpUser)
	fromBytes, _ := store.ScaleEncode(smtpFrom)
	fromNameBytes, _ := store.ScaleEncode(smtpFromName)
	mockBytes, _ := store.ScaleEncode(mockEmail)
	gIDBytes, _ := store.ScaleEncode(googleID)
	gRedBytes, _ := store.ScaleEncode(googleRedirect)
	ghIDBytes, _ := store.ScaleEncode(githubID)
	ghRedBytes, _ := store.ScaleEncode(githubRedirect)
	twIDBytes, _ := store.ScaleEncode(twitterID)
	twRedBytes, _ := store.ScaleEncode(twitterRedirect)

	return chain.SubmitContract("auth", store.MethodToSelectorBytes("set_config"), [][]byte{
		hostBytes, portBytes, userBytes,
		fromBytes, fromNameBytes, mockBytes,
		gIDBytes, gRedBytes,
		ghIDBytes, ghRedBytes,
		twIDBytes, twRedBytes,
	})
}

// AuthSetSecrets 写入门限加密的业务敏感配置密文 blob（服务层已用当前 epoch
// DKG 群公钥 EncryptSecret 加密；Version 由合约自增）。绝不经此路径提交明文。
func AuthSetSecrets(chain *teechain.TeeChain, encCmt []byte, encScrt [][]byte) error {
	cmtBytes, _ := store.ScaleEncode(encCmt)
	scrtBytes, _ := store.ScaleEncode(encScrt)
	return chain.SubmitContract("auth", store.MethodToSelectorBytes("set_secrets"), [][]byte{
		cmtBytes, scrtBytes,
	})
}

// AuthGetSecrets 读取门限加密的业务敏感配置密文 blob（TEE 内部，仅系统调用）。
// 未设置时返回 (nil, nil)。
func AuthGetSecrets(chain *teechain.TeeChain) (*cauth.EncryptedAuthSecrets, error) {
	return runAuthSecret(chain, func(s cauth.AuthSecret) (*cauth.EncryptedAuthSecrets, error) {
		return s.GetSecrets()
	})
}

// AuthGetSeedForSystem 以系统账户（caller = sudo = dkgPub）读取密封 seed，供
// authseed 在 DKG 就绪后触发门限解密/一次性初始化时使用。DKG 未就绪返回
// ErrDKGNotReady；链上尚未写 seed 返回 (nil, nil)。
func AuthGetSeedForSystem(chain *teechain.TeeChain) (*cauth.AuthSeedStore, error) {
	pub, err := chain.GetDkgPubkey()
	if err != nil {
		return nil, fmt.Errorf("%w: get dkg pubkey: %v", teechain.ErrDKGNotReady, err)
	}
	var seed *cauth.AuthSeedStore
	_, err = teechain.WithRuntimeCaller(chain, chaintypes.UniAddr{V: pub.ToBytes()}, func(rt *contracts.Runtime) (struct{}, error) {
		var e error
		seed, e = cauth.AuthSecret{Auth: *cauth.NewAuth(rt)}.GetSeed()
		return struct{}{}, e
	})
	return seed, err
}
