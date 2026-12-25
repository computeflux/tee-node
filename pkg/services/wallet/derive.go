package wallet

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"

	ethcrypto "github.com/ethereum/go-ethereum/crypto"

	contract "github.com/computeflux/tee-provider/pkg/contract"
	"github.com/computeflux/tee-provider/pkg/services/auth"
	types "github.com/computeflux/tee-provider/pkg/storage"
	teechain "github.com/computeflux/tee-provider/tee-chain"
)

// WalletService 密钥派生、签名、加密
type WalletService struct {
	tc *teechain.TeeChain
	// chainWriteQueues 是 per-email 的加密私钥链上写队列：同一 email 的所有
	// 链上写（前向写/回滚）按入队顺序由单一消费 goroutine 串行消费，保证
	// 回滚写必然后于前向写落地（链上记录是 getEncryptedKey 的唯一数据源）；
	// 不同 email 互不阻塞。
	// 替代此前的全局 WaitGroup 方案：避免「Add called concurrently with
	// Wait」的 misuse panic（进程级崩溃）与跨 email 阻塞。
	chainMu     sync.Mutex
	chainQueues map[string][]chainWriteTask
	chainActive map[string]bool // 该 email 当前是否有消费 goroutine 在运行
}

func NewWalletService(tc *teechain.TeeChain) *WalletService {
	return &WalletService{tc: tc}
}

func (s *WalletService) cfg() *auth.AuthConfig {
	return auth.LoadConfig(s.tc)
}

// DeriveSeed email → 确定性种子 (HMAC-SHA256)
func (s *WalletService) DeriveSeed(email string) string {
	mac := hmac.New(sha256.New, []byte(s.cfg().SeedSecret))
	mac.Write([]byte(email))
	return hex.EncodeToString(mac.Sum(nil))
}

// DerivePrivateKey email → ECDSA 私钥
func (s *WalletService) DerivePrivateKey(email string) (*ecdsa.PrivateKey, error) {
	seed := s.DeriveSeed(email)
	mac := hmac.New(sha256.New, []byte(s.cfg().SeedSecret))
	mac.Write([]byte("eth-key:" + seed))
	keyBytes := mac.Sum(nil)
	return ethcrypto.ToECDSA(keyBytes)
}

// DeriveAddress email → Ethereum 地址
func (s *WalletService) DeriveAddress(email string) string {
	priv, err := s.DerivePrivateKey(email)
	if err != nil {
		return "0x"
	}
	addr := ethcrypto.PubkeyToAddress(priv.PublicKey).Hex()

	// 如果还没有加密存储，用服务端密钥加密保存
	if !s.HasEncryptedKey(email) {
		s.encryptWithServerKey(email, ethcrypto.FromECDSA(priv))
	}
	return addr
}

// ── Server-side key wrapping ─────────────────────────────

func (s *WalletService) serverKey(email string) []byte {
	h := sha256.Sum256([]byte(s.cfg().KeyWrapSecret + ":keywrap:" + email))
	return h[:]
}

// encryptWithServerKey 用服务端密钥加密私钥（便利模式，用户未设密码时使用）
func (s *WalletService) encryptWithServerKey(email string, keyBytes []byte) error {
	block, _ := aes.NewCipher(s.serverKey(email))
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	io.ReadFull(rand.Reader, nonce)
	ciphertext := gcm.Seal(nonce, nonce, keyBytes, nil)

	record := &types.EncryptedKey{
		Email:    email,
		Blob:     hex.EncodeToString(ciphertext),
		BlobType: "aes-256-gcm-server",
	}
	if err := types.PutEncryptedKey(record); err != nil {
		return err
	}

	// 异步上链：同步 EncryptedKey 到合约，支持跨节点解密
	s.persistEncryptedKeyToChain(email, record)
	return nil
}

// DecryptWithServerKey 用服务端密钥解密私钥（先查链上合约，再回退本地缓存）。
func (s *WalletService) DecryptWithServerKey(email string) ([]byte, error) {
	// 走带 chain fallback 的 getEncryptedKey：跨节点时本地 PebbleDB 1h TTL
	// 过期也能从链上合约取回。
	record, err := s.getEncryptedKey(email)
	if err != nil || record == nil {
		return nil, fmt.Errorf("no stored key for %s", email)
	}
	ciphertext, _ := hex.DecodeString(record.Blob)
	block, _ := aes.NewCipher(s.serverKey(email))
	gcm, _ := cipher.NewGCM(block)
	nonceSize := gcm.NonceSize()
	if len(ciphertext) < nonceSize {
		return nil, fmt.Errorf("invalid ciphertext")
	}
	return gcm.Open(nil, ciphertext[:nonceSize], ciphertext[nonceSize:], nil)
}

// HasEncryptedKey 检查用户是否已有加密存储的密钥（先查本地，再查链上）。
func (s *WalletService) HasEncryptedKey(email string) bool {
	record, _ := s.getEncryptedKey(email)
	return record != nil
}

// GetStoredEncryptedKey 读取当前存储的加密私钥记录（链上优先，本地缓存回退）。
// 密码重置流程用于回滚：后续步骤失败时可恢复旧记录。无记录时返回 (nil, err)。
func (s *WalletService) GetStoredEncryptedKey(email string) (*types.EncryptedKey, error) {
	return s.getEncryptedKey(email)
}

// RestoreEncryptedKey 将加密私钥记录回滚为指定记录（上链 + 本地），
// 用于密码重置流程中途失败时恢复旧状态，保证密文与密码材料一致。
//
// 顺序保证（链上优先）：链上记录是 getEncryptedKey 的唯一数据源——先把
// 回滚写与前向写（重加密）放入同一 per-email FIFO 队列并等待写链成功，
// 之后才写本地缓存；链上写失败/超时时本地保持不动，避免本地/链上分叉。
// 超时后任务仍可能异步落地，但链上为权威数据源，功能状态会正确收敛。
// 写链失败返回错误（不再 fire-and-forget）。
//
// 限制：合约无删除接口，record 为 nil 时链上记录无法真正移除、只能删除
// 本地记录。CompletePasswordReset 已阻止「无旧记录」场景进入回滚（读取
// 返回 nil 即中止），此分支仅作防御。
func (s *WalletService) RestoreEncryptedKey(email string, record *types.EncryptedKey) error {
	if record == nil {
		return types.DeleteEncryptedKey(email)
	}
	if s.tc != nil {
		// 链上回滚优先：与前向写同一 per-email 队列入队并等待完成（FIFO 保证后落地）
		done := make(chan error, 1)
		s.enqueueChainWrite(email, record, done)
		select {
		case err := <-done:
			if err != nil {
				return fmt.Errorf("rollback encrypted key to chain: %w", err)
			}
		case <-time.After(15 * time.Second):
			return fmt.Errorf("rollback encrypted key to chain: timeout waiting for chain write")
		}
	}
	// 链上已落地回滚，随后才更新本地缓存（本地仅是异步上链窗口的回退）。
	return types.PutEncryptedKey(record)
}

// getEncryptedKey 获取加密私钥（链上合约为数据源，本地缓存仅在异步上链窗口期内回退）。
func (s *WalletService) getEncryptedKey(email string) (*types.EncryptedKey, error) {
	// 1. 链上合约为数据源（跨节点同步）
	if s.tc != nil {
		rec, err := contract.AuthGetPrivateKey(s.tc, "private_key:"+email)
		if err == nil && rec != nil && len(rec.Ciphertext) > 0 {
			var key types.EncryptedKey
			if json.Unmarshal(rec.Ciphertext, &key) == nil {
				return &key, nil
			}
		}
	}
	// 2. 回退到本地缓存（异步上链尚未完成的短暂窗口）
	record, err := types.GetEncryptedKey(email)
	if err == nil && record != nil {
		return record, nil
	}
	return nil, fmt.Errorf("no stored key for %s", email)
}

// persistEncryptedKeyToChain 异步将 EncryptedKey 上传到链上合约（per-email
// FIFO 队列），支持跨节点访问。同一 email 按入队顺序消费，保证前向写与
// 回滚写按调用顺序落地。
func (s *WalletService) persistEncryptedKeyToChain(email string, record *types.EncryptedKey) {
	if s.tc == nil || record == nil {
		return
	}
	// 异步前向写：入队即可（按 email 串行消费，无需等待）
	s.enqueueChainWrite(email, record, nil)
}

// chainWriteTask 加密私钥链上写任务（per-email FIFO 队列消费）。
type chainWriteTask struct {
	record *types.EncryptedKey
	done   chan error // 非 nil：等待方关心结果（回滚路径）；nil：fire-and-forget
}

// enqueueChainWrite 入队一个加密私钥链上写任务（同 email 按 FIFO 串行消费）。
// done 非 nil 时调用方可等待写结果（须传 buffered(1) channel，避免阻塞消费者）。
func (s *WalletService) enqueueChainWrite(email string, record *types.EncryptedKey, done chan error) {
	s.chainMu.Lock()
	if s.chainQueues == nil {
		s.chainQueues = make(map[string][]chainWriteTask)
		s.chainActive = make(map[string]bool)
	}
	s.chainQueues[email] = append(s.chainQueues[email], chainWriteTask{record: record, done: done})
	if !s.chainActive[email] {
		s.chainActive[email] = true
		go s.drainChainQueue(email)
	}
	s.chainMu.Unlock()
}

// drainChainQueue 串行消费指定 email 的队列（单消费者，队列空即退出）。
// 消费写链时不持锁，入队操作不被阻塞；队列空时在锁内清除 active 标记与
// 队列——此后并发到达的新任务会启动新消费者，而此前入队的任务必被本循环
// 看到（同一把锁串行化），不会丢失任务。
func (s *WalletService) drainChainQueue(email string) {
	for {
		s.chainMu.Lock()
		q := s.chainQueues[email]
		if len(q) == 0 {
			delete(s.chainActive, email)
			delete(s.chainQueues, email)
			s.chainMu.Unlock()
			return
		}
		task := q[0]
		s.chainQueues[email] = q[1:]
		s.chainMu.Unlock()

		var err error
		func() {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("chain write panic: %v", r)
				}
			}()
			err = s.writeEncryptedKeyToChain(email, task.record)
		}()
		if task.done != nil {
			task.done <- err
		}
	}
}

// writeEncryptedKeyToChain 同步将 EncryptedKey 写入链上合约（带重试）。
func (s *WalletService) writeEncryptedKeyToChain(email string, record *types.EncryptedKey) error {
	plain, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("marshal encrypted key: %w", err)
	}
	key := "private_key:" + email
	const maxRetries = 3
	var lastErr error
	for i := 0; i < maxRetries; i++ {
		if i > 0 {
			time.Sleep(time.Duration(i) * 500 * time.Millisecond)
		}
		if lastErr = contract.AuthStorePrivateKey(s.tc, key, plain); lastErr == nil {
			return nil
		}
	}
	return fmt.Errorf("store private key to chain: %w", lastErr)
}

// decryptKeyByType 根据 BlobType 选择正确的解密方式
func (s *WalletService) decryptKeyByType(email, passwordHash string) (*ecdsa.PrivateKey, error) {
	record, err := s.getEncryptedKey(email)
	if err != nil || record == nil {
		return nil, fmt.Errorf("no stored key for %s", email)
	}

	switch record.BlobType {
	case "aes-256-gcm":
		// 用户密码加密
		if passwordHash == "" {
			return nil, fmt.Errorf("password required: key is encrypted with user password")
		}
		return s.DecryptPrivateKey(email, passwordHash)
	case "aes-256-gcm-server":
		// 服务端密钥加密
		keyBytes, err := s.DecryptWithServerKey(email)
		if err != nil {
			return nil, err
		}
		return ethcrypto.ToECDSA(keyBytes)
	default:
		// 未知类型，尝试两种方式
		if passwordHash != "" {
			priv, err := s.DecryptPrivateKey(email, passwordHash)
			if err == nil {
				return priv, nil
			}
		}
		keyBytes, err := s.DecryptWithServerKey(email)
		if err != nil {
			return nil, fmt.Errorf("cannot decrypt key (unknown blob type %q): %w", record.BlobType, err)
		}
		return ethcrypto.ToECDSA(keyBytes)
	}
}
