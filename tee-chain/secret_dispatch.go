package teechain

// P2P "secret" 主题的分发注册表。
//
// 秘密类 P2P 消息（旧版 Pod 秘密重加密 / auth seed / provider key）的处理逻辑
// 已迁到 pkg 层服务（pkg/services/crypto/podsecret、crypto/authseed、crypto/providerkey）。为避免
// tee-chain ↔ pkg 服务的循环依赖，本包只保留一个通用的**注册表**：
// 各服务在启动时（main.go）调用 RegisterSecretBoxHandler 注册自己的处理器，
// 本包收到 P2P 消息后依次询问，直到某个处理器认领（handled=true）。

import (
	"fmt"
	"sync"

	"github.com/computeflux/tee-provider/pkg/model"
)

// SecretBoxHandler 处理一条 P2P "secret" 消息。返回 handled=false 表示不认领
// 该 payload（交给下一个处理器）；handled=true 时 err 原样返回给 P2P 层。
type SecretBoxHandler func(s *TeeChain, mbox *model.SecretBox) (bool, error)

var (
	secretBoxHandlers   []SecretBoxHandler
	secretBoxHandlersMu sync.RWMutex
)

// RegisterSecretBoxHandler 注册一个 "secret" 主题处理器（启动时调用，线程安全）。
func RegisterSecretBoxHandler(h SecretBoxHandler) {
	if h == nil {
		return
	}
	secretBoxHandlersMu.Lock()
	secretBoxHandlers = append(secretBoxHandlers, h)
	secretBoxHandlersMu.Unlock()
}

// revSecret 把入站 "secret" 消息分发给已注册的处理器（P2P 订阅入口，行为不变）。
func (s *TeeChain) revSecret(m any) error {
	mbox, ok := m.(*model.SecretBox)
	if !ok {
		return fmt.Errorf("invalid secret box type")
	}

	secretBoxHandlersMu.RLock()
	handlers := append([]SecretBoxHandler(nil), secretBoxHandlers...)
	secretBoxHandlersMu.RUnlock()

	for _, h := range handlers {
		handled, err := h(s, mbox)
		if handled {
			return err
		}
	}
	return fmt.Errorf("unknown secret message type")
}
