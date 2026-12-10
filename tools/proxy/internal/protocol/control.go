package protocol

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
)

const maxControlMsg = 64 * 1024

// 控制面消息类型。
const (
	CtrlRegister  = "register"  // agent → server：注册（第一条控制消息）
	CtrlAck       = "ack"       // server → agent：注册应答
	CtrlHeartbeat = "heartbeat" // agent → server：心跳 + 本地健康探测结果
	CtrlError     = "error"     // 双向：错误提示
)

// ControlMessage 控制面消息（length-prefixed JSON）。
type ControlMessage struct {
	Type     string `json:"type"`
	NodeID   string `json:"nodeId,omitempty"`
	ProtoVer int    `json:"protoVer,omitempty"`
	Status   string `json:"status,omitempty"`
	ProbeOK  bool   `json:"probeOk,omitempty"`
	Version  string `json:"version,omitempty"`
	TS       int64  `json:"ts,omitempty"` // unix nanos
}

// WriteControl 写入一条 length-prefixed JSON 控制消息。
func WriteControl(w io.Writer, m ControlMessage) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if len(data) > maxControlMsg {
		return fmt.Errorf("protocol: control message too large: %d", len(data))
	}
	buf := make([]byte, 4+len(data))
	binary.BigEndian.PutUint32(buf, uint32(len(data)))
	copy(buf[4:], data)
	_, err = w.Write(buf)
	return err
}

// ReadControl 读取一条 length-prefixed JSON 控制消息。
func ReadControl(r io.Reader) (*ControlMessage, error) {
	var length uint32
	if err := binary.Read(r, binary.BigEndian, &length); err != nil {
		return nil, err
	}
	if length > maxControlMsg {
		return nil, fmt.Errorf("protocol: control message too large: %d", length)
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}
	var m ControlMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return &m, nil
}
