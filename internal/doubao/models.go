// models.go 豆包模型目录（静态表）。
//
// 豆包没有公开的模型列表接口（官方 App 是客户端硬编码的），故静态表即权威清单。
//
// 表内容移植自 dsh-doubao-signin 的 src/protocol.js（2026-11-19 实测读到的
// 豆包菜单清单 `/alice/slot/action_bar_v3/brief_list`），共 15 个云端模型。
//
// 每个模型带一个**形态四元组**（modeId / agentMode / convMode / effort）与
// extraParams（model_extra_params，要原样转发——它告诉服务端预留多少内存）。
// 客户端切换模型时这四个一起变；**只改一个会让上游按错的形态应答**。
//
// ⚠️ deepThink 字段：豆包的「深度思考」开关位。deepThink=0 关闭，
// 非 0 为开启（各模型取值不同：1/4/5/8/9）。它与 effort（思考档位）
// 是两个独立维度，不要混为一谈。
package doubao

import (
	"sort"
	"strings"

	"workbuddy-api/internal/provider"
)

// Profile 一个豆包模型的形态档案。
type Profile struct {
	// ItemKey 上线路由键（请求里的 model_item_key）。
	ItemKey string
	// Name 中文展示名。
	Name string
	// Desc 副标题（面板展示用）。
	Desc string
	// ModeID / AgentMode / ConvMode / Effort 形态四元组。
	ModeID   int
	AgentMode int
	ConvMode int
	Effort    int
	// DeepThink 深度思考开关位（0=关）。
	DeepThink int
	// Levels 该模型支持的思考档位（顺序即 UI 顺序）。
	Levels []int
	// ExtraParams model_extra_params，原样转发。
	ExtraParams map[string]any
	// ContextWindow 上下文窗口（token）。
	ContextWindow int64
}

// models 全部豆包云端模型（键为客户端可见的裸模型名）。
//
// ⚠️ 这是快照，上游新增模型不会自动出现——豆包无模型列表接口可拉。
// 用户想要新模型时只能等本表更新。
var models = map[string]Profile{
	"doubao": {
		ItemKey: "0", Name: "豆包", Desc: "豆包快速",
		ModeID: 1, AgentMode: 2, ConvMode: 1, Effort: 3, DeepThink: 0,
		ContextWindow: 131072,
	},
	"doubao-expert": {
		ItemKey: "3", Name: "豆包 专家", Desc: "豆包专家模式",
		ModeID: 1, AgentMode: 2, ConvMode: 1, Effort: 3, DeepThink: 1,
		Levels: []int{3, 4, 5}, ContextWindow: 131072,
	},
	"doubao-auto": {
		ItemKey: "9", Name: "豆包 自动", Desc: "豆包工作自动路由（会员额度）",
		ModeID: 3, AgentMode: 1, ConvMode: 3, Effort: 3, DeepThink: 9,
		Levels:     []int{3, 8, 5},
		ExtraParams: map[string]any{"total_window_size": "256000"},
		ContextWindow: 256000,
	},
	"doubao-2.1-lite": {
		ItemKey: "seed-lite-7b", Name: "豆包 2.1 Lite", Desc: "轻量（限时优惠 0.01x）",
		ModeID: 3, AgentMode: 1, ConvMode: 3, Effort: 3, DeepThink: 4,
		Levels:     []int{3, 4, 5},
		ExtraParams: map[string]any{"memory_profile": "256k", "total_window_size": "256000"},
		ContextWindow: 256000,
	},
	"doubao-2.1-pro": {
		ItemKey: "5", Name: "豆包 2.1 Pro", Desc: "豆包 2.1 Pro（0.65x）",
		ModeID: 3, AgentMode: 1, ConvMode: 3, Effort: 3, DeepThink: 5,
		Levels:     []int{3, 4, 5},
		ExtraParams: map[string]any{"total_window_size": "256000"},
		ContextWindow: 256000,
	},
	"deepseek-v4.1-flash": {
		ItemKey: "person-deepseek-v4-1-flash-261017", Name: "DeepSeek V4.1 Flash",
		Desc:      "豆包里的 DeepSeek（限时优惠 0.01x）",
		ModeID:    3, AgentMode: 1, ConvMode: 3, Effort: 3, DeepThink: 4,
		Levels:     []int{3, 4, 5, 6, 7},
		ExtraParams: map[string]any{"memory_profile": "300k_230", "total_window_size": "300000"},
		ContextWindow: 300000,
	},
	"qwen4-max": {
		ItemKey: "person-qwen4-max", Name: "Qwen 4 Max", Desc: "豆包里的 Qwen",
		ModeID: 3, AgentMode: 1, ConvMode: 3, Effort: 3, DeepThink: 4,
		Levels:     []int{3, 5, 6},
		ExtraParams: map[string]any{"memory_profile": "300k_230", "total_window_size": "300000"},
		ContextWindow: 300000,
	},
	"kimi-k3.1-pro": {
		ItemKey: "person-kimi-k3-1-pro-261111", Name: "Kimi K3.1 Pro", Desc: "豆包里的 Kimi（0.95x）",
		ModeID: 3, AgentMode: 1, ConvMode: 3, Effort: 3, DeepThink: 4,
		Levels:     []int{3, 4, 5, 6, 7},
		ExtraParams: map[string]any{"memory_profile": "300k_230", "total_window_size": "300000"},
		ContextWindow: 300000,
	},
	"kimi-k3.1-pro-highspeed": {
		ItemKey: "person-kimi-k3-1-pro-highspeed-261111", Name: "Kimi K3.1 Pro 高速", Desc: "豆包里的 Kimi 高速（1.44x）",
		ModeID: 3, AgentMode: 1, ConvMode: 3, Effort: 3, DeepThink: 4,
		Levels:     []int{3, 4, 5, 6, 7},
		ExtraParams: map[string]any{"memory_profile": "300k_230", "total_window_size": "300000"},
		ContextWindow: 300000,
	},
	"kimi-k3": {
		ItemKey: "person-kimi-k3-261111", Name: "Kimi K3", Desc: "豆包里的 Kimi（1.48x）",
		ModeID: 3, AgentMode: 1, ConvMode: 3, Effort: 3, DeepThink: 4,
		Levels:     []int{3, 4, 5, 6, 7},
		ExtraParams: map[string]any{"memory_profile": "300k_230", "total_window_size": "300000"},
		ContextWindow: 300000,
	},
	"glm-5.3": {
		ItemKey: "person-glm-5-3-261111", Name: "GLM 5.3", Desc: "豆包里的 GLM（0.80x）",
		ModeID: 3, AgentMode: 1, ConvMode: 3, Effort: 3, DeepThink: 8,
		Levels:     []int{3, 5, 7},
		ExtraParams: map[string]any{"memory_profile": "300k_230", "total_window_size": "300000"},
		ContextWindow: 300000,
	},
	"glm-5.3-flash": {
		ItemKey: "person-glm-5-3-flash-261111", Name: "GLM 5.3 Flash", Desc: "豆包里的 GLM 极速（0.08x）",
		ModeID: 3, AgentMode: 1, ConvMode: 3, Effort: 3, DeepThink: 8,
		Levels:     []int{3, 5, 7},
		ExtraParams: map[string]any{"memory_profile": "300k_230", "total_window_size": "300000"},
		ContextWindow: 300000,
	},
	"deepseek-v4-pro": {
		ItemKey: "person-deepseek-v4-pro-ga-260813", Name: "DeepSeek V4 Pro",
		Desc:      "豆包里的 DeepSeek Pro（0.46x）",
		ModeID:    3, AgentMode: 1, ConvMode: 3, Effort: 3, DeepThink: 4,
		Levels:     []int{3, 4, 5, 6, 7},
		ExtraParams: map[string]any{"memory_profile": "300k_230", "total_window_size": "300000"},
		ContextWindow: 300000,
	},
	"qwen3.8-max": {
		ItemKey: "person-qwen3-8-max", Name: "Qwen 3.8 Max", Desc: "豆包里的 Qwen 3.8",
		ModeID: 3, AgentMode: 1, ConvMode: 3, Effort: 3, DeepThink: 4,
		Levels:     []int{3, 5, 6},
		ExtraParams: map[string]any{"memory_profile": "300k_230", "total_window_size": "300000"},
		ContextWindow: 300000,
	},
	"qwen3.8-flash": {
		ItemKey: "person-qwen3-8-flash", Name: "Qwen 3.8 Flash", Desc: "豆包里的 Qwen 3.8 极速",
		ModeID: 3, AgentMode: 1, ConvMode: 3, Effort: 3, DeepThink: 4,
		Levels:     []int{3, 5, 6},
		ExtraParams: map[string]any{"memory_profile": "300k_230", "total_window_size": "300000"},
		ContextWindow: 300000,
	},
}

// modelAliases 旧名 → 新名（向后兼容，不出现在 /v1/models）。
var modelAliases = map[string]string{
	"doubao-pro-chat":  "doubao",
	"doubao-lite":      "doubao-2.1-lite",
	"doubao-work-auto": "doubao-auto",
	"doubao-smart":     "doubao-auto",
}

// IsSmartModel 判断模型名是否是智能路由虚拟模型。
//
// 注意：**别名为 "doubao-smart" 的旧名指向 doubao-auto**（上游真实模型），
// 而**规范名 "smart" 才是本渠道路由入口**。两者刻意不同，避免老配置
// 里的 "doubao-smart" 突然改变语义（那会让用户的账单口径突变）。
func IsSmartModel(model string) bool {
	return normalizeModel(model) == SmartModelName
}

// Lookup 按客户端模型名取形态档案。
//
// 处理顺序：
//  1. 剥掉 channel 前缀（doubao/xxx）与倍率后缀
//  2. 命中别名表 → 换成规范名
//  3. 查静态表
//
// 未知模型返回 false —— 上游对未知模型名会**静默回落到默认模型**，
// 不校验会让用户以为在用 A、实际扣 B 的额度，故本渠道做本地校验。
func Lookup(model string) (Profile, bool) {
	// 视觉模型（vision-xxx / vision-xxx@base）：解析出底层模型的形态档案。
	if _, base, ok := ParseVisionModel(model); ok {
		p, found := models[base]
		return p, found
	}
	// 智能路由入口：不是上游真实模型，但需要一个可用的形态档案
	// （兜底成免费对话面豆包 —— 实际请求时会被 routeSmart 的决策覆盖）。
	if IsSmartModel(model) {
		p, found := models["doubao"]
		return p, found
	}
	m := normalizeModel(model)
	if target, ok := modelAliases[m]; ok {
		m = target
	}
	p, ok := models[m]
	return p, ok
}

// normalizeModel 剥掉渠道前缀与倍率后缀，得到裸模型名。
func normalizeModel(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	// 剥倍率后缀 " (0.06x)"
	if i := strings.LastIndex(m, " ("); i >= 0 && strings.HasSuffix(m, ")") {
		m = strings.TrimSpace(m[:i])
	}
	return m
}

// KnownModel 报告模型名是否被本渠道支持（静态表 ∪ 别名表）。
func KnownModel(model string) bool {
	if IsSmartModel(model) {
		return true
	}
	if _, base, ok := ParseVisionModel(model); ok {
		_, found := models[base]
		return found
	}
	m := normalizeModel(model)
	if _, ok := modelAliases[m]; ok {
		return true
	}
	_, ok := models[m]
	return ok
}

// StaticModels 返回静态模型清单（顺序按展示序：豆包系在前，其余按名称）。
//
// ContextFromAPI=false —— 上下文窗口是快照值而非上游接口实时下发，
// 面板不应把它当权威容量展示。
func StaticModels() []provider.ModelInfo {
	names := make([]string, 0, len(models))
	for name := range models {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]provider.ModelInfo, 0, len(names)+1+len(VisionModes))
	// 智能路由入口排最前：用户首选它（省心 + 省额度）。
	out = append(out, provider.ModelInfo{
		ID:      SmartModelName,
		Name:    "豆包智能省流",
		ContextWindow: 256000,
		MaxTokens:     64000,
		// 静态表快照，非上游接口下发。
		ContextFromAPI:    false,
		SupportsImages:    false,
		SupportsReasoning: true,
		SupportsTools:     false,
	})
	// 视觉模型（豆包之眼）：8 种模式，走免费对话面模型（0x）。
	//
	// ⚠️ 这些模型**只接受图片 + 提示词**，不发纯文本对话请求 ——
	// 客户端拿它当普通对话模型用会收到「需要至少 1 张图片」的明确报错。
	for _, id := range sortedVisionModeIDs() {
		m := VisionModes[id]
		out = append(out, provider.ModelInfo{
			ID:      VisionModelName(id),
			Name:    "豆包之眼 · " + m.Label,
			ContextWindow: 131072,
			MaxTokens:     32768,
			ContextFromAPI:    false,
			SupportsImages:    true,
			SupportsReasoning: false,
			SupportsTools:     false,
		})
	}
	for _, name := range names {
		p := models[name]
		out = append(out, provider.ModelInfo{
			ID:                name,
			Name:              p.Name,
			ContextWindow:     p.ContextWindow,
			MaxTokens:         p.ContextWindow / 4,
			ContextFromAPI:    false,
			SupportsImages:    false,
			SupportsReasoning: p.DeepThink != 0,
			SupportsTools:     false,
		})
	}
	return out
}

// sortedVisionModeIDs 返回排序后的视觉模式 ID 列表。
func sortedVisionModeIDs() []string {
	ids := make([]string, 0, len(VisionModes))
	for id := range VisionModes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// StaticPricing 返回静态费率表。
//
// 豆包的倍率是**客户端展示用**的（"0.01x"/"0.46x"等，来自上游模型菜单的角标），
// 本渠道按 dsh-doubao-signin 实测抓到的角标固化到静态表。
//
// 豆包没有独立的费率 API（额度按"套餐积分"扣，不按 token 计费），
// 故这里给的是**相对倍率**，供面板展示用；不是绝对价格。
//
// Explicit=false —— 倍率来自展示快照而非上游计费接口，
// 面板不应把它当成"计费依据"。
func StaticPricing() []provider.ModelPricing {
	// 倍率来自 dsh-doubao-signin 的模型描述（上游菜单角标）。
	rates := map[string]float64{
		"doubao":                 0,
		"doubao-expert":          0,
		"doubao-auto":            0,
		"doubao-2.1-lite":        0.01,
		"doubao-2.1-pro":         0.65,
		"deepseek-v4.1-flash":    0.01,
		"qwen4-max":              0,
		"kimi-k3.1-pro":          0.95,
		"kimi-k3.1-pro-highspeed": 1.44,
		"kimi-k3":                1.48,
		"glm-5.3":                0.80,
		"glm-5.3-flash":          0.08,
		"deepseek-v4-pro":        0.46,
		"qwen3.8-max":            0,
		"qwen3.8-flash":          0,
		// 智能路由入口：实际倍率随决策而定，给 0 作下限展示。
		SmartModelName: 0,
	}
	// 视觉模型（豆包之眼）：走免费对话面模型，0x。
	for id := range VisionModes {
		rates[VisionModelName(id)] = 0
	}
	names := make([]string, 0, len(rates))
	for name := range rates {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]provider.ModelPricing, 0, len(names))
	for _, name := range names {
		rate := rates[name]
		explicit := rate > 0
		out = append(out, provider.ModelPricing{
			Model:   name,
			Channel: string(Kind),
			Rate:    rate,
			Explicit: &explicit,
		})
	}
	return out
}
