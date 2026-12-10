package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
)

// ErrAADMismatch 表示 AEAD 校验失败：AAD 被篡改/搬用（跨模型、跨链重放）或密文损坏。
var ErrAADMismatch = errors.New("secrets: aad mismatch or ciphertext corrupted")

// BuildAAD 绑定上下文（红线 R3）：chain_id ‖ model_id ‖ provider_id ‖ key_id。
// 防止密文被搬用到别的模型/链上重放。固定顺序、固定宽度（小端），共 28 字节。
// 任何字段缺失或错位都会导致 AEAD 校验失败。
func BuildAAD(chainID uint32, modelID, providerID, keyID uint64) []byte {
	buf := make([]byte, 28)
	binary.LittleEndian.PutUint32(buf[0:4], chainID)
	binary.LittleEndian.PutUint64(buf[4:12], modelID)
	binary.LittleEndian.PutUint64(buf[12:20], providerID)
	binary.LittleEndian.PutUint64(buf[20:28], keyID)
	return buf
}

// AeadEncrypt 用 DEK 做 AES-256-GCM 加密，返回 nonce ‖ ciphertext（GCM tag 含在 ciphertext 尾部）。
// aad 必须与解密时一致，否则解密返回 ErrAADMismatch。
func AeadEncrypt(dek DEK, aad, plaintext []byte) ([]byte, error) {
	if len(dek) != DEKSize {
		return nil, errors.New("secrets: invalid DEK length")
	}
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	// Seal 把 nonce 前置进输出：调用方拿到的就是 nonce ‖ ciphertext
	return gcm.Seal(nonce, nonce, plaintext, aad), nil
}

// AeadDecrypt 还原 AeadEncrypt 的输出（nonce ‖ ciphertext）。aad 不匹配返回 ErrAADMismatch。
// 返回的明文由调用方负责 zeroize（用完即毁，绝不缓存）。
func AeadDecrypt(dek DEK, aad, sealed []byte) ([]byte, error) {
	if len(dek) != DEKSize {
		return nil, errors.New("secrets: invalid DEK length")
	}
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(sealed) < ns {
		return nil, ErrAADMismatch
	}
	nonce, ciphertext := sealed[:ns], sealed[ns:]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, ErrAADMismatch
	}
	return plaintext, nil
}

// Zeroize 清零字节切片（明文/密文/nonce 用完即毁）。
func Zeroize(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
