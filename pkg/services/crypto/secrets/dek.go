package secrets

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/computeflux/tee-provider/pkg/util"
)

const (
	// DEKSize 是 provider key 再加密 DEK 的字节长度（AES-256）。
	DEKSize = 32
	// defaultKeysDir 与 pkg/crypto 的密钥目录保持一致（节点本地配置目录）。
	defaultKeysDir = "./token_chain_data/config"
)

// DEK 是节点本地数据加密密钥（Data Encryption Key），用于 AEAD 再加密链上门限
// 还原出的明文。节点启动时随机生成、product-key seal 落盘，重启 unseal 还原。
// **绝不上链、绝不派生自 seed**（与 auth 派生密钥解耦）。
type DEK []byte

// Zeroize 清零 DEK 字节（淘汰/过期/退出时必须调用，不能只丢引用）。
func (d DEK) Zeroize() {
	for i := range d {
		d[i] = 0
	}
}

// LoadOrCreateDEK 从 sealedFile 加载 DEK；文件不存在或损坏则生成新 DEK 并密封落盘。
// sealer 必须注入（生产用 pkg/crypto 的 EcryptoSealer，单测用内存实现）；
// 为 nil 时返回错误（fail-closed，绝不静默用空密钥）。
//
// 落盘语义与 pkg/crypto/key.go 的 loadOrGenerateKey 一致：
//   - 文件存在且 unseal 成功 → 直接返回；
//   - 文件存在但 unseal/解析失败 → 记日志并重新生成（旧文件被覆盖）；
//   - 文件不存在 → 生成并密封落盘。
func LoadOrCreateDEK(sealedFile string, sealer Sealer) (DEK, error) {
	if sealer == nil {
		return nil, errors.New("secrets: sealer is required (inject crypto.EcryptoSealer in production)")
	}

	data, err := os.ReadFile(sealedFile)
	if err == nil {
		plain, uerr := sealer.Unseal(data)
		if uerr != nil {
			util.LogWithRed("ProviderKeyDEK", "failed to unseal, regenerating:", uerr)
		} else if len(plain) == DEKSize {
			return DEK(plain), nil
		} else {
			// 长度错误：丢弃已解密的字节前必须清零（其中是明文密钥材料）。
			Zeroize(plain)
			util.LogWithRed("ProviderKeyDEK", "stored DEK has wrong length, regenerating:", len(plain))
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read DEK sealed file: %w", err)
	}

	// 无可用 DEK → 生成新的并密封落盘
	util.LogWithYellow("ProviderKeyDEK", "no sealed DEK, generating new one")

	fresh := make(DEK, DEKSize)
	if _, err := io.ReadFull(rand.Reader, fresh); err != nil {
		return nil, fmt.Errorf("generate DEK: %w", err)
	}

	sealed, err := sealer.Seal(fresh)
	if err != nil {
		fresh.Zeroize()
		return nil, fmt.Errorf("seal DEK: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(sealedFile), 0700); err != nil {
		fresh.Zeroize()
		return nil, fmt.Errorf("mkdir for DEK: %w", err)
	}
	// 原子写：临时文件 + rename，避免崩溃中途留下半截 sealed 文件
	// （下次启动走「损坏重新生成」路径，静默销毁合法 DEK）。
	tmp := sealedFile + ".tmp"
	if err := os.WriteFile(tmp, sealed, 0600); err != nil {
		fresh.Zeroize()
		return nil, fmt.Errorf("write DEK sealed tmp: %w", err)
	}
	if err := os.Rename(tmp, sealedFile); err != nil {
		fresh.Zeroize()
		return nil, fmt.Errorf("rename DEK sealed file: %w", err)
	}

	util.LogWithGreen("ProviderKeyDEK", "generated and sealed new DEK", "file", sealedFile)
	return fresh, nil
}

// DefaultDEKFile 返回 provider key DEK 的默认密封文件路径。
func DefaultDEKFile() string {
	return filepath.Join(defaultKeysDir, "provider_key_dek.sealed")
}
