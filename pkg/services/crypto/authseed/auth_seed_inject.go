package authseed

// auth seed 的一次性初始化（docs/encryption-design.md §4.1）：由 GQL mutation
// initAuthSeed 手动触发——enclave 内随机生成 32B seed，用创世世代群公钥门限
// 密封（SealAuthSeed），经系统交易（caller = dkgPub = sudo）提交 auth.set_seed
// 上链。合约保证一次写入（SetSeed 已 set 拒绝覆盖 + system-only），重复调用
// 返回 ErrSeedAlreadySealed（「无法被再次初始化」）。
//
// 设计要点：
//   - 随机生成在 enclave 内（共识路径外），密文是确定性字节，合约只搬运（R1）；
//   - 明文 seed 只在本节点内存中存在（InitAuthSeed 返回前 zeroize），永不落
//     日志、永不上链明文、永不返回给调用方；
//   - 前置校验：DKG 就绪 + 创世锚点已冻结 + 当前群公钥 == 创世锚点
//     （纪元轮换后才初始化 = ErrGenesisAnchorMismatch，交由运维处理）；
//   - 任意节点都可触发（先到先得；重复触发被合约拒绝，无竞态风险——
//     各节点密封密文不同，后到者 set 时已被占）。

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"

	contract "github.com/computeflux/tee-provider/pkg/contract"
	dbstore "github.com/computeflux/tee-provider/pkg/storage"
	teechain "github.com/computeflux/tee-provider/tee-chain"
)

// ErrSeedAlreadySealed 表示链上已存在密封 seed（auth.set_seed 一次写入，
// 不可覆盖）。重复初始化视为「无法被再次初始化」。
var ErrSeedAlreadySealed = errors.New("auth seed already sealed on chain")

// ErrGenesisAnchorMismatch 表示当前 DKG 群公钥与冻结的创世锚点不一致：
// 纪元已轮换而 seed 尚未初始化。此时用当前公钥密封会把 seed 锚到错误世代
// （创世 commits 无法解当前纪元的份额），必须拒绝并交由运维处理。
var ErrGenesisAnchorMismatch = errors.New("current dkg pubkey differs from frozen genesis anchor")

// authSeedGenesisReady 校验初始化前置条件：DKG 就绪 + 创世锚点已冻结 +
// 当前群公钥仍等于创世锚点（即仍处于创世世代，未被纪元轮换移走）。
// 不满足返回可归类错误（ErrDKGNotReady / ErrGenesisAnchorMismatch）。
func authSeedGenesisReady(chain *teechain.TeeChain) error {
	// DKG 未初始化即临时态（不碰 DB，避免 SECRET_DB 未就绪时 panic）。
	if !chain.DKGInitialized() {
		return fmt.Errorf("%w: dkg is nil", teechain.ErrDKGNotReady)
	}
	cur, err := chain.GetDkgPubkey()
	if err != nil {
		return fmt.Errorf("%w: %v", teechain.ErrDKGNotReady, err)
	}
	if _, err := teechain.GetGenesisDkgCommits(); err != nil {
		return fmt.Errorf("%w: genesis commits: %v", teechain.ErrDKGNotReady, err)
	}
	genesis, err := dbstore.SECRET_DB.GetKey(teechain.GLOABL_STATE, teechain.DKG_GENESIS_PUB_KEY)
	if err != nil || len(genesis) == 0 {
		return fmt.Errorf("%w: genesis pubkey not frozen", teechain.ErrDKGNotReady)
	}
	if !bytes.Equal(genesis, cur.ToBytes()) {
		return ErrGenesisAnchorMismatch
	}
	return nil
}

// InitAuthSeed 一次性初始化 auth seed（GQL initAuthSeed 的实现核心）：
// enclave 内随机生成 32B seed → 创世世代群公钥门限密封 → 系统交易上链。
//
// 返回语义：
//   - nil = 提交成功（seed 已密封上链，明文已 zeroize）；
//   - ErrSeedAlreadySealed = 链上已有 seed，无法被再次初始化；
//   - ErrGenesisAnchorMismatch = 纪元已轮换，拒绝（运维处理）；
//   - ErrDKGNotReady = 临时态（DKG 未就绪），调用方可重试。
//
// ⚠️ seed 明文只在本函数内存中存在，返回前 zeroize；绝不返回、绝不落日志。
func InitAuthSeed(chain *teechain.TeeChain) error {
	if !chain.DKGInitialized() {
		return fmt.Errorf("%w: dkg is nil", teechain.ErrDKGNotReady)
	}

	// 已密封 → 无法被再次初始化（先查链上，避免无谓的随机生成）。
	sealed, err := contract.AuthGetSeedForSystem(chain)
	if err != nil {
		return err // DKG 未就绪等临时态
	}
	if sealed != nil {
		return ErrSeedAlreadySealed
	}

	if err := authSeedGenesisReady(chain); err != nil {
		return err
	}

	// enclave 内随机生成 32B seed（共识路径外；R1 合规）。
	seed := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, seed); err != nil {
		return fmt.Errorf("generate auth seed: %w", err)
	}
	// 保证函数任何返回路径都清零明文（含密封/提交失败的错误路径）。
	defer func() {
		for i := range seed {
			seed[i] = 0
		}
	}()

	encCmt, encScrt, seedCheck, err := SealAuthSeed(chain, seed)
	if err != nil {
		return err
	}

	nonce, err := chain.NextDKGSignerNonce()
	if err != nil {
		return err
	}
	if err := SubmitAuthSeedTx(chain, nonce, encCmt, encScrt, seedCheck); err != nil {
		return fmt.Errorf("submit set_seed tx: %w", err)
	}
	return nil
}
