// smart.go 智能省流路由：把「选哪个模型」的决策从用户手里拿走。
//
// # 动机
//
// 豆包有 15 个云端模型，倍率从 0x（免费）到 1.48x（Kimi K3）不等。
// 让用户每次自己挑既费脑又费额度 —— DSH 的动机也一样（见其
// src/smart-router.js 的文件头注释）。
//
// 本渠道路由 `doubao/smart` 虚拟模型：用户只写这一个名字，
// 由我们按「意图 + 上下文长度 + 工具调用 + 剩余额度水位」自动选底层模型。
//
// # 决策规则（对齐 dsh-doubao-signin 的 selectSmartModel）
//
//	1. 上下文 > 40K 字符 → 300K 长窗模型（qwen4-max / deepseek-v4.1-flash）
//	2. 代码 / 深度推理 / 有工具调用 → deepseek-v4-pro (0.46x)
//	3. 短平快问答 / 翻译 / 润色 → doubao (0x 免费对话面)
//	4. 其余中长文本 → doubao-expert (0x) / doubao-2.1-lite (0.01x)
//
// 低额度水位（省流模式）时一律降档到 0.01x 档。
//
// # 为什么放在渠道内而不是 gateway 层
//
// 选型逻辑依赖「豆包自己的模型表与倍率」，放在渠道内才能直接读
// models 表；放 gateway 层则要把豆包的知识复制出去。
package doubao

import (
	"regexp"
	"strconv"
	"strings"

	"workbuddy-api/internal/auth"
)

// SmartModelName 智能路由虚拟模型名。
//
// 它**不是**上游真实模型，只是一个路由入口。
// 客户端请求 doubao/smart 时，实际发给上游的是决策结果。
const SmartModelName = "smart"

// 智能路由决策档位。
const (
	// TierFree 0x 免费档。
	TierFree = "free"
	// TierEconomical 0.01x 超省流档。
	TierEconomical = "economical"
	// TierBalanced 高质量档。
	TierBalanced = "balanced"
	// TierLongContext 300K 长窗档。
	TierLongContext = "long_context"
)

// SmartDecision 智能路由决策结果。
type SmartDecision struct {
	// Model 选中的底层模型裸名。
	Model string
	// Reason 选型理由（展示用）。
	Reason string
	// Tier 档位。
	Tier string
	// EstimatedRate 倍率描述（如 "0x" / "0.01x" / "0.46x"）。
	EstimatedRate string
}

// 意图识别正则（对齐 dsh-doubao-signin 的 smart-router.js）。
var (
	// codeRe 代码 / 排错意图。
	codeRe = regexp.MustCompile("(?i)```|\\b(?:function|const|class|import|export|SELECT|INSERT|async|await|TypeError|ReferenceError|SyntaxError|stack trace|npm|git|docker|python|rust|golang|typescript)\\b|报错|堆栈|重构|代码|脚本|函数|接口|数据库|正则|算法|调试|bug")
	// reasoningRe 深度推理意图。
	reasoningRe = regexp.MustCompile(`(?i)推导|证明|深度分析|架构设计|权衡|对比分析|系统设计|数学|公式|策略规划|逐步思考|step by step|trade-?off|architecture`)
	// simpleRe 轻量日常意图。
	simpleRe = regexp.MustCompile(`(?i)^(?:你好|嗨|在吗|谢谢|翻译|总结|润色|改写|解释一下|什么是|hi|hello|thanks|translate)\b`)
)

// SmartRouteParams 智能路由入参。
type SmartRouteParams struct {
	// Messages 客户端消息列表（OpenAI 形状）。
	Messages []any
	// HasTools 是否有工具调用。
	HasTools bool
	// RemainingCredits 账号剩余额度（<=0 表示未知）。
	RemainingCredits int64
	// MinCreditsToKeep 期望保留的额度底线。
	MinCreditsToKeep int64
	// ConserveCredits 强制省流模式。
	ConserveCredits bool
}

// SelectSmartModel 按意图/上下文/额度水位选择底层模型。
//
// 返回的 Model 是**裸名**（如 "deepseek-v4-pro"），调用方需自行补渠道前缀。
func SelectSmartModel(p SmartRouteParams) SmartDecision {
	totalChars, lastUser := extractTotalChars(p.Messages)

	// 低额度判定：显式省流，或余额已低于「保留底线 + 200」。
	lowCredit := p.ConserveCredits ||
		(p.RemainingCredits > 0 &&
			p.RemainingCredits <= maxInt64(200, p.MinCreditsToKeep+200))

	// ── 1. 超长上下文 → 300K 长窗模型 ──
	if totalChars > 40000 {
		if lowCredit {
			return SmartDecision{
				Model: "deepseek-v4.1-flash", Tier: TierEconomical, EstimatedRate: "0.01x",
				Reason: "上下文约 " + kiloChars(totalChars) + " 字符且启用省流模式，选 300K 超省流 DeepSeek V4.1 Flash",
			}
		}
		return SmartDecision{
			Model: "qwen4-max", Tier: TierLongContext, EstimatedRate: "standard",
			Reason: "上下文约 " + kiloChars(totalChars) + " 字符，自动切至 300K 长窗 Qwen 4 Max",
		}
	}

	// ── 2. 代码 / 深度推理 / 工具调用 ──
	if p.HasTools || codeRe.MatchString(lastUser) || reasoningRe.MatchString(lastUser) {
		if lowCredit {
			return SmartDecision{
				Model: "deepseek-v4.1-flash", Tier: TierEconomical, EstimatedRate: "0.01x",
				Reason: "检测到代码/推理/工具任务且当前处于低额度省流模式，选用 0.01x 高性价比 DeepSeek V4.1 Flash",
			}
		}
		return SmartDecision{
			Model: "deepseek-v4-pro", Tier: TierBalanced, EstimatedRate: "0.46x",
			Reason: "检测到代码/深度推理/工具调用任务且额度充足，选用 0.46x 高质量 DeepSeek V4 Pro",
		}
	}

	// ── 3. 短平快问答 / 翻译 / 润色 ──
	if len(lastUser) <= 240 || simpleRe.MatchString(lastUser) {
		return SmartDecision{
			Model: "doubao", Tier: TierFree, EstimatedRate: "0x",
			Reason: "轻量日常问答/翻译，直走免费对话面豆包模型（零工作额度消耗）",
		}
	}

	// ── 4. 一般中长文本 ──
	if lowCredit {
		return SmartDecision{
			Model: "doubao-2.1-lite", Tier: TierEconomical, EstimatedRate: "0.01x",
			Reason: "中长文本任务且处于省流模式，选用 0.01x 豆包 2.1 Lite",
		}
	}
	return SmartDecision{
		Model: "doubao-expert", Tier: TierFree, EstimatedRate: "0x",
		Reason: "通用中长文本任务，选用免费对话面豆包专家模式（支持思考深度）",
	}
}

// routeSmart 为某账号做智能选型（含额度水位查询）。
//
// 额度查询走只读接口（不消耗推理额度）。查失败不影响选型 ——
// 拿不到水位就按「额度充足」处理（宁可选高质量，也别因探测失败
// 把用户降档到 0.01x）。
func (c *Client) routeSmart(a *auth.Auth, messages []any) SmartDecision {
	params := SmartRouteParams{Messages: messages}
	if a != nil {
		if remain, err := c.UserResource(a); err == nil {
			params.RemainingCredits = remain
		}
	}
	return SelectSmartModel(params)
}

// extractTotalChars 统计消息总字符数并取最后一条用户消息。
func extractTotalChars(messages []any) (int, string) {
	total := 0
	lastUser := ""
	for _, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		txt := extractText(m["content"])
		total += len(txt)
		if role, _ := m["role"].(string); role == "user" && strings.TrimSpace(txt) != "" {
			lastUser = strings.TrimSpace(txt)
		}
	}
	return total, lastUser
}

// kiloChars 把字符数格式化成 "12K" 形态。
func kiloChars(n int) string {
	return strconv.Itoa(n/1000) + "K"
}

// maxInt64 取两数较大者。
func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
