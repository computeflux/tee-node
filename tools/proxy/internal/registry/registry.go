// Package registry 维护 proxy-server 侧的 agent session 集合，
// 提供健康判定与按地域选节点（最少连接 + 确定性 tie-break + 跨地域兜底）。
package registry

import (
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/computeflux/nodeproxy/internal/tunnelx"
)

var ErrUnknownNode = errors.New("registry: unknown node id")

// NodeState 一个已注册节点的运行态。
type NodeState struct {
	ID           string
	Region       string
	Session      tunnelx.Session // 隧道会话（TCP+yamux 或 QUIC/UDP，agent 拨号时自选）
	RegisteredAt time.Time

	probeOK atomic.Bool
	lastHB  atomic.Int64 // unix nanos；0 = 尚未收到心跳
	conns   atomic.Int32
}

// Healthy：session 存活 且 本地探测通过 且 心跳新鲜。
func (n *NodeState) Healthy(maxHBAge time.Duration) bool {
	if n.Session == nil || n.Session.IsClosed() {
		return false
	}
	if !n.probeOK.Load() {
		return false
	}
	last := n.lastHB.Load()
	if last == 0 {
		return false
	}
	return time.Since(time.Unix(0, last)) <= maxHBAge
}

// IncrConns / DecrConns 维护在途连接数（选择时 +1，处理完 -1）。
func (n *NodeState) IncrConns()       { n.conns.Add(1) }
func (n *NodeState) DecrConns()       { n.conns.Add(-1) }
func (n *NodeState) ConnCount() int32 { return n.conns.Load() }

// Registry 线程安全。regionOf 构建后不可变（server 配置为权威来源，
// 不信任 agent 自报）。
type Registry struct {
	mu       sync.RWMutex
	nodes    map[string]*NodeState
	regionOf map[string]string
	maxHBAge time.Duration
}

func New(regionOf map[string]string, maxHBAge time.Duration) *Registry {
	if maxHBAge <= 0 {
		maxHBAge = 45 * time.Second
	}
	return &Registry{
		nodes:    make(map[string]*NodeState),
		regionOf: regionOf,
		maxHBAge: maxHBAge,
	}
}

// RegionOf 返回 nodeID 的权威地域映射。
func (r *Registry) RegionOf(id string) (string, bool) {
	region, ok := r.regionOf[id]
	return region, ok
}

// Register 注册/替换节点 session；nodeID 必须在权威映射中。
// 同一 nodeID 重复注册（agent 重连残留旧 session）时关闭旧 session。
func (r *Registry) Register(id string, s tunnelx.Session) error {
	region, ok := r.regionOf[id]
	if !ok {
		return ErrUnknownNode
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, exists := r.nodes[id]; exists && old.Session != s {
		go old.Session.Close()
	}
	r.nodes[id] = &NodeState{
		ID:           id,
		Region:       region,
		Session:      s,
		RegisteredAt: time.Now(),
	}
	return nil
}

// UnregisterIf 仅当当前注册的 session 仍是 s 时移除节点
// （防止旧 goroutine 误删重连后的新 session）。
func (r *Registry) UnregisterIf(id string, s tunnelx.Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n, ok := r.nodes[id]; ok && n.Session == s {
		delete(r.nodes, id)
	}
}

// Heartbeat 更新探测结果与时间戳；未知节点忽略。
func (r *Registry) Heartbeat(id string, probeOK bool) {
	r.mu.RLock()
	n, ok := r.nodes[id]
	r.mu.RUnlock()
	if !ok {
		return
	}
	n.probeOK.Store(probeOK)
	n.lastHB.Store(time.Now().UnixNano())
}

// Get 按 ID 返回节点当前运行态（无则返回 nil）。
func (r *Registry) Get(id string) *NodeState {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.nodes[id]
}

// Nodes 返回节点快照（按 ID 排序，供看门狗/指标用）。
func (r *Registry) Nodes() []*NodeState {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*NodeState, 0, len(r.nodes))
	for _, n := range r.nodes {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// HealthyIDs 返回当前健康节点 ID（排序）。
func (r *Registry) HealthyIDs() []string {
	nodes := r.Nodes()
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if n.Healthy(r.maxHBAge) {
			out = append(out, n.ID)
		}
	}
	return out
}

// Pick 选节点：优先 region 内健康节点（最少连接，tie 按 ID 保证确定性）；
// 没有且 fallbackCross 时取任意健康节点；否则返回 nil。
// exclude 中的节点跳过（调用方 OpenStream 失败后重试用）。
func (r *Registry) Pick(region string, fallbackCross bool, exclude map[string]bool) *NodeState {
	return r.PickIn(nil, region, fallbackCross, exclude)
}

// PickIn 在 Pick 基础上增加节点白名单：allow 非 nil 时仅 ID 在其中的节点参与选择
// （vhosts 按域名拆分流量用；空集合 = 无节点可选）。allow 为 nil 等价于 Pick。
// 跨地域兜底同样受白名单约束——域名之间互不兜底。
func (r *Registry) PickIn(allow map[string]bool, region string, fallbackCross bool, exclude map[string]bool) *NodeState {
	r.mu.RLock()
	snapshot := make([]*NodeState, 0, len(r.nodes))
	for _, n := range r.nodes {
		snapshot = append(snapshot, n)
	}
	r.mu.RUnlock()

	pick := func(inRegion bool) *NodeState {
		var best *NodeState
		for _, n := range snapshot {
			if allow != nil && !allow[n.ID] {
				continue
			}
			if exclude != nil && exclude[n.ID] {
				continue
			}
			if inRegion && n.Region != region {
				continue
			}
			if !n.Healthy(r.maxHBAge) {
				continue
			}
			if best == nil {
				best = n
				continue
			}
			if n.conns.Load() < best.conns.Load() ||
				(n.conns.Load() == best.conns.Load() && n.ID < best.ID) {
				best = n
			}
		}
		return best
	}

	if n := pick(true); n != nil {
		return n
	}
	if fallbackCross {
		return pick(false)
	}
	return nil
}
