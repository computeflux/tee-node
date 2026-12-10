package gateway

import "github.com/computeflux/tee-provider/tee-chain/runtime/store"

// ── Modality bitmask ────────────────────────────────────

const (
	ModalityText  uint8 = 1 << iota // 0x01
	ModalityImage                   // 0x02
	ModalityFile                    // 0x04
	ModalityAudio                   // 0x08
	ModalityVideo                   // 0x10
)

// ── Region bitmask ──────────────────────────────────────

// 用户可选择就近的提供者；一个 Provider 可服务多区域。
const (
	RegionAsiaEast     uint8 = 1 << iota // 0x01 亚太
	RegionAsiaSouth                      // 0x02 南亚
	RegionEurope                         // 0x04 欧洲
	RegionNorthAmerica                   // 0x08 北美
	RegionSouthAmerica                   // 0x10 南美
	RegionMiddleEast                     // 0x20 中东
	RegionAfrica                         // 0x40 非洲
	RegionOceania                        // 0x80 大洋洲
)

// ── LLM api Type / Route Type ────────────────────────────
const (
	OpenAI             uint16 = iota + 1 // 1
	Anthropic                            // 2
	Gemini                               // 3
	OpenAIResponsesApi                   // 4
)

// RouteType 路由类型（与模型 ProviderType 一致语义）
const (
	EdgeRoute       uint16 = 1 // 个人
	MiningPoolRoute uint16 = 2 // 节点
	TEERoute        uint16 = 3 // 隐私
)

// ── Route ────────────────────────────────────────────────
// ── Route ────────────────────────────────────────────────

// ModelRoute 模型路由：将同类型模型组合为一个路由入口，统一准入与负载均衡。
//
// 定价模式（2026-12 调整）：路由不再持有固定价格，只维护**价格区间**作为准入
// 约束——模型（供应商）价格必须落在区间内才允许进入路由；路由内模型的展示与
// 结算价格一律取模型自身（供应商）价格。模型调价越界会被自动摘除，价格回到
// 区间内自动恢复（见 router.go / model.go）。
// scale-codec-gen:generate
type ModelRoute struct {
	Name      string `json:"name" idx:"exact"`
	RouteType uint16 `json:"routeType" idx:"exact"` // 路由类型：个人/节点/隐私

	// 价格区间（准入约束，单位与模型价格一致：token/1M tokens）
	MinInPrice     uint64 `json:"minInPrice"`
	MaxInPrice     uint64 `json:"maxInPrice"`
	MinCachedPrice uint64 `json:"minCachedPrice"`
	MaxCachedPrice uint64 `json:"maxCachedPrice"`
	MinOutPrice    uint64 `json:"minOutPrice"`
	MaxOutPrice    uint64 `json:"maxOutPrice"`

	ModelIds   []uint64 `json:"modelIds"` // 路由内的模型 ID 列表
	IsActive   bool     `json:"isActive" idx:"exact"`
	IsOfficial bool     `json:"isOfficial"` // 官方路由，协议锁定不可删除
	CreatedAt  uint64   `json:"createdAt"`
}

// ModelRouteWithID 是路由带 ID 的查询结果。
// scale-codec-gen:generate
type ModelRouteWithID struct {
	ID   uint64     `json:"id"`
	Data ModelRoute `json:"data"`
}

// ── Route 准入申请 ───────────────────────────────────────

// RouteJoinStatus 路由准入申请状态
type RouteJoinStatus uint8

const (
	RouteJoinPending  RouteJoinStatus = 0 // 待审批
	RouteJoinApproved RouteJoinStatus = 1 // 已通过（模型已入路由）
	RouteJoinRejected RouteJoinStatus = 2 // 已拒绝
)

// RouteJoinApplication 用户申请加入路由的记录（审批制；管理员直接拉入也会落一条
// Approved 记录，保证准入全程可追溯）。
// scale-codec-gen:generate
type RouteJoinApplication struct {
	ModelID   uint64          `json:"modelId" idx:"exact"`
	RouteID   uint64          `json:"routeId" idx:"exact"`
	Applicant store.UniAddr   `json:"applicant"` // 申请人（模型 Owner）
	Status    RouteJoinStatus `json:"status" idx:"exact"`
	Reason    string          `json:"reason"`  // 申请理由 / 拒绝理由
	Handler   store.UniAddr   `json:"handler"` // 审批人（系统账户）
	CreatedAt uint64          `json:"createdAt"`
	HandledAt uint64          `json:"handledAt"` // 审批时间（未审批为 0）
}

// RouteJoinApplicationWithID 是准入申请带 ID 的查询结果（审批/拒绝需要 ID 定位）。
// scale-codec-gen:generate
type RouteJoinApplicationWithID struct {
	ID   uint64               `json:"id"`
	Data RouteJoinApplication `json:"data"`
}

// ── 价格来源标注 ─────────────────────────────────────────

// ModelPriceMeta 模型价格来源与更新时间标注。独立 store 存储（不改 ModelInfoV2
// 结构，避免存量数据无法解码）。价格源不可用时查询侧降级：无记录 → 回落
// 「chain（链上注册价）」+ 模型 CreatedAt（见 ResolvePriceMeta）。
// scale-codec-gen:generate
type ModelPriceMeta struct {
	Source    string `json:"source"`    // 价格来源："supplier" = 供应商链上定价
	UpdatedAt uint64 `json:"updatedAt"` // 最近一次价格更新时间（区块时间）
}

// PriceSourceSupplier 供应商定价来源标识。
const PriceSourceSupplier = "supplier"

// PriceSourceChain 降级来源标识：价格源不可用时回落为链上注册价。
const PriceSourceChain = "chain"

// ResolvePriceMeta 价格来源降级策略：meta 为 nil（价格源不可用/未标注）时，
// 回落为链上注册价 + 模型创建时间，保证前端始终能展示价格来源与更新时间。
func ResolvePriceMeta(meta *ModelPriceMeta, model ModelInfoV2) ModelPriceMeta {
	if meta != nil && meta.Source != "" {
		return *meta
	}
	return ModelPriceMeta{Source: PriceSourceChain, UpdatedAt: model.CreatedAt}
}

// ── Model ────────────────────────────────────────────────

// ModelInfo 独立注册的模型
// scale-codec-gen:generate
type ModelInfoV2 struct {
	Name            string        `json:"name" idx:"exact"`
	UpstreamName    string        `json:"upstreamName"` // 渠道模型名（发往上游的真实 model name）；空 = 回落用 Name
	Owner           store.UniAddr `json:"owner"`
	ProviderID      uint64        `json:"providerId" idx:"exact"`
	InputModalities uint8         `json:"inputModalities" idx:"exact"`
	ContextLength   uint64        `json:"contextLength"   idx:"range"`
	InPrice         uint64        `json:"inPrice"   idx:"range"`
	CachedPrice     uint64        `json:"cachedPrice"`
	OutPrice        uint64        `json:"outPrice"`
	Thinking        bool          `json:"thinking"`
	Meta            string        `json:"meta"`

	ModelType uint16 `json:"modelType"`

	// 路由归属（0 = 独立定价，>0 = 加入路由后价格由路由统一决定）
	RouteID uint64 `json:"routeId" idx:"exact"`

	// 供应商配置
	URIS string `json:"uri,omitempty"` // 自定义端点，为空则用供应商官方地址

	// 流控
	MaxConcurrency uint32 `json:"maxConcurrency"` // 最大并发数，0=不限制
	Balance        uint64 `json:"balance"`        // 调用余额，0=已耗尽

	// 信誉（来源：用户举报 + 系统抽检）
	ReputationScore uint32 `json:"reputationScore"` // 信誉分 0-10000（10000=完美）
	TotalAudits     uint64 `json:"totalAudits"`     // 累计检查次数
	PassedAudits    uint64 `json:"passedAudits"`    // 通过检查次数

	IsActive  bool   `json:"isActive" idx:"exact"`
	CreatedAt uint64 `json:"createdAt"`
}

// ModelInfoWithID 是 DataWithID[ModelInfo] 的非泛型版本，用于合约 metadata 兼容。
// scale-codec-gen:generate
type ModelInfoWithID struct {
	ID   uint64      `json:"id"`
	Data ModelInfoV2 `json:"data"`
}

// ProviderInfoWithID 是 DataWithID[ProviderInfo] 的非泛型版本，用于合约 metadata 兼容。
// scale-codec-gen:generate
type ProviderInfoWithID struct {
	ID   uint64       `json:"id"`
	Data ProviderInfo `json:"data"`
}

// scale-codec-gen:generate
type ModelInfoWithProvider struct {
	ID       uint64 `json:"id"`
	Model    ModelInfoV2
	Provider ProviderInfo
}

// ── Provider / Provider ──────────────────────────────────

// ProviderInfo 去中心化 AI 服务提供者
// scale-codec-gen:generate
type ProviderInfo struct {
	// ── 身份 ──
	Owner store.UniAddr `json:"owner"`

	// ── 品牌 ──
	Name        string `json:"name" idx:"exact"` // 提供者名称
	LogoURL     string `json:"logoUrl"`          // logo 图片 URL (IPFS / HTTPS)
	Description string `json:"description"`      // 介绍

	// ── 服务能力 ──
	ModelIds []uint64 `json:"modelIds"` // 支持的模型列表

	// ── 地域（用户就近选择） ──
	Region uint8 `json:"region" idx:"exact"` // 服务区域位掩码

	// ── 经济安全 ──
	Deposit uint64 `json:"deposit"` // 质押金（可被罚没）
	FeeRate uint32 `json:"feeRate"` // 额外费率（基点，如 100=1%）

	// ── 信誉 ──
	Priority      uint32 `json:"priority"`      // 调度优先级
	TotalRequests uint64 `json:"totalRequests"` // 累计服务次数
	SuccessRate   uint32 `json:"successRate"`   // 成功率（基点，9900=99%）
	AvgLatency    uint32 `json:"avgLatency"`    // 平均延迟（ms）
	UptimeSLA     uint32 `json:"uptimeSLA"`     // 承诺可用率（基点，9990=99.9%）

	// ── 状态 ──
	IsActive  bool   `json:"isActive" idx:"exact"`
	CreatedAt uint64 `json:"createdAt"`
}

// ── Provider Key（门限加密）──────────────────────────────

// EncryptedProviderKey 门限加密的模型上游 API Key。
//
// 链上只存这一份密文：key 本体用 DKG 群公钥 EncryptSecret 门限加密（DKG 公钥
// 跨 epoch 恒定，验证者集合固定）。绝不存明文、不存 DEK 等额外字段（链上数据
// 最小化）。解密在验证节点 enclave 内：经 DKG 门限重加密（P2P 汇聚 ≥ t 份份额）
// 批量还原明文密钥，放入 DEK LRU 缓存，后续请求直接命中。
// 设计见 docs/encryption-design.md §5。
// scale-codec-gen:generate
type EncryptedProviderKey struct {
	ModelID    uint64   `json:"modelId" idx:"exact"` // 所属模型
	ProviderID uint64   `json:"providerId" idx:"exact"`
	KeyID      uint64   `json:"keyId" idx:"exact"` // 全局唯一 key 序号（DEK LRU 的键）
	EncCmt     []byte   `json:"encCmt"`            // EncryptSecret 的 Schnorr 承诺 (rG)
	EncScrt    [][]byte `json:"encScrt"`           // EncryptSecret 的加密密钥切片 (rsG + K)
}

// ── API Key ──────────────────────────────────────────────

// APIKeyInfo 用户 API Key（仅存哈希，原始 key 绝不上链）
// TEE 提供方收到明文 key 后 blake2b 哈希，再以此查询链上记录
// scale-codec-gen:generate
type APIKeyInfo struct {
	OwnerKey  uint64        `json:"ownerKey" idx:"exact"` // blake2b(owner.V)[:8] 转 uint64，用于索引
	Owner     store.UniAddr `json:"owner"`
	KeyHash   []byte        `json:"keyHash"`   // blake2b(apiKey), 32 bytes
	RateLimit uint32        `json:"rateLimit"` // 每分钟最大请求数, 0=无限制
	IsActive  bool          `json:"isActive"`
	CreatedAt uint64        `json:"createdAt"`
}

// APIKeyInfo 用户 API Key（仅存哈希，原始 key 绝不上链）
// TEE 提供方收到明文 key 后 blake2b 哈希，再以此查询链上记录
// scale-codec-gen:generate
type APIKeyInfoV2 struct {
	OwnerKey  uint64        `json:"ownerKey" idx:"exact"` // blake2b(owner.V)[:8] 转 uint64，用于索引
	Prefix    string        `json:"prefix"`
	Owner     store.UniAddr `json:"owner"`
	KeyHash   []byte        `json:"keyHash"`   // blake2b(apiKey), 32 bytes
	RateLimit uint32        `json:"rateLimit"` // 每分钟最大请求数, 0=无限制
	IsActive  bool          `json:"isActive"`
	CreatedAt uint64        `json:"createdAt"`
}

// Settlement 单笔结算记录
// scale-codec-gen:generate
type Settlement struct {
	User        store.UniAddr `json:"user"`
	ModelID     uint64        `json:"modelId"`
	ProviderID  uint64        `json:"providerId"`
	TokenIn     uint64        `json:"TokenIn"`
	TokenOut    uint64        `json:"tokensOut"`
	CachedToken uint64        `json:"cachedToken"`
	Count       uint16        `json:"count"`     // 成功调用次数
	FailCount   uint16        `json:"failCount"` // 失败调用次数
	Nonce       []byte        `json:"nonce"`     // 16 bytes 随机 nonce，防重放
}

// Settlement 单笔结算记录。
// 结算价格一律取模型（供应商）价格；RouteID 为 Some 时仅作追溯，且不更新 Provider 信誉。
// scale-codec-gen:generate
type SettlementWithRoute struct {
	User        store.UniAddr        `json:"user"`
	RouteID     store.Option[uint64] `json:"routeId"`
	ProviderID  uint64               `json:"providerId"`
	ModelID     uint64               `json:"modelId"`
	TokenIn     uint64               `json:"TokenIn"`
	TokenOut    uint64               `json:"tokensOut"`
	CachedToken uint64               `json:"cachedToken"`
	Count       uint16               `json:"count"`     // 成功调用次数
	FailCount   uint16               `json:"failCount"` // 失败调用次数
	Nonce       []byte               `json:"nonce"`     // 16 bytes 随机 nonce，防重放
}

// ── DailyUsage ───────────────────────────────────────────

// ── RechargeHistory ──────────────────────────────────────

// RechargeRecord 单笔充值记录。
//
// ChainID + Nonce 是跨链充值的凭据：对应主链 Recharge 事件的 (链, 事件序号)，
// 据此可在主链上定位原始交易；本链侧则以 (User, 本记录在充值历史中的序号) 定位。
// 二者为 0 表示非跨链来源（本链内部放款）或 V33 之前的旧记录（链信息未知）。
// BlockHeight 为写入本记录时的侧链区块高度（V34 起），0 表示 V34 迁移前的旧记录。
// scale-codec-gen:generate
type RechargeRecord struct {
	User        store.UniAddr `json:"user" idx:"exact"`
	Amount      uint64        `json:"amount"`
	Time        int64         `json:"time"`
	ChainID     uint32        `json:"chainId"`     // 充值来源链 ID
	Nonce       uint64        `json:"nonce"`       // 来源链上的事件序号（与 ChainID 组合唯一）
	BlockHeight uint64        `json:"blockHeight"` // 侧链区块高度（V34 起，0 = 旧记录）
}

// TransferRecord 单笔转账记录
// scale-codec-gen:generate
type TransferRecord struct {
	From   store.UniAddr `json:"from"`
	To     store.UniAddr `json:"to"`
	Amount uint64        `json:"amount"`
	Time   int64         `json:"time"`
}

// ── SettlementHistory ────────────────────────────────────

// SettlementRecord 单笔结算记录（User 视角）
// BlockHeight 为写入本记录时的侧链区块高度（V34 起），0 表示 V34 迁移前的旧记录。
// scale-codec-gen:generate
type UserSettlementRecord struct {
	ProviderID  uint64 `json:"providerId"`
	ModelID     uint64 `json:"modelId"`
	TokenIn     uint64 `json:"TokenIn"`
	TokenOut    uint64 `json:"tokensOut"`
	CachedToken uint64 `json:"cachedToken"`
	Cost        uint64 `json:"cost"`
	Count       uint16 `json:"count"`
	Time        int64  `json:"time"`
	BlockHeight uint64 `json:"blockHeight"` // 侧链区块高度（V34 起，0 = 旧记录）
}

// SettlementRecord 单笔结算记录（Provider 视角）
// scale-codec-gen:generate
type ProviderSettlementRecord struct {
	User        store.UniAddr `json:"user" idx:"exact"`
	ModelID     uint64        `json:"modelId"`
	TokenIn     uint64        `json:"TokenIn"`
	TokenOut    uint64        `json:"tokensOut"`
	CachedToken uint64        `json:"cachedToken"`
	Cost        uint64        `json:"cost"`
	Count       uint16        `json:"count"`
	Time        int64         `json:"time"`
}

type WithdrawStatus uint8

const (
	WithdrawPending   WithdrawStatus = 0
	WithdrawCancelled WithdrawStatus = 1
	WithdrawDone      WithdrawStatus = 2
)

// scale-codec-gen:generate
type WithdrawApply struct {
	ChainID  uint32
	Contract []byte
	User     store.UniAddr
	Credit   store.U256
	Nonce    uint64
	Status   WithdrawStatus
}

// ── Reputation ────────────────────────────────────────────

// AuditTrigger 检查触发来源
const (
	AuditTriggerReport uint8 = 1 // 用户举报触发
	AuditTriggerRandom uint8 = 2 // 系统随机抽检
)

// ModelReport 用户举报记录
// scale-codec-gen:generate
type ModelReport struct {
	ModelID   uint64        `json:"modelId" idx:"exact"`
	Reporter  store.UniAddr `json:"reporter"`
	Reason    string        `json:"reason"`
	Resolved  bool          `json:"resolved" idx:"exact"` // 是否已处理
	CreatedAt uint64        `json:"createdAt"`
}

// ModelAudit 系统检查记录（用户举报后检查 / 随机抽检）
// scale-codec-gen:generate
type ModelAudit struct {
	ModelID   uint64 `json:"modelId" idx:"exact"`
	TriggerBy uint8  `json:"triggerBy"` // AuditTriggerReport / AuditTriggerRandom
	Passed    bool   `json:"passed"`
	Detail    string `json:"detail"` // 检查详情
	CreatedAt uint64 `json:"createdAt"`
}
