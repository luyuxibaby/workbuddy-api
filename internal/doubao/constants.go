// Package doubao 封装豆包（doubao.com）网页版上游协议，实现 provider.Upstream 接口。
//
// # 协议来源
//
// 本包的协议实现移植自 shuanglongdujian/dsh-doubao-signin（MIT，豆包 DSH 插件）。
// 关键结论均来自该项目 2026-11 的逐帧实测，本文件逐条注明，避免后来者"凭直觉改"。
//
// # 凭据形态
//
// 豆包**没有开放平台 API**，只有网页版私有接口。凭据是浏览器会话 Cookie
// （核心四项 sessionid / sessionid_ss / sid_tt / uid_tt，外加 passport_csrf_token
// 等辅助项），**无 refresh 端点**——过期只能重新扫码登录。
//
// 故本渠道的 RefreshToken 是**空实现**（返回 nil 表示"无需刷新"），
// 登录态失效时由 Classify 判为 ErrSessionDead，调度器冷却该账号。
//
// # 对话接口的关键点
//
//  1. 请求体必须是 **content_block 块结构**（block_type=10000 的 text_block）。
//     早先用 messages[].content 字符串 + completion_option 形态，上游一律回
//     710020202 common invalid param —— 它只认块结构。
//
//  2. **形态四元组必须整体一致**：mode_id / agent_mode / conversation_mode /
//     reasoning_effort。客户端切换模型时这四个一起变；只改一个会让上游按错的
//     形态应答，表现为"能连上但答非所问"或降级成普通对话面模型。
//
//  3. **五元组必须在三处一致**（conversation_init_ext / model_config /
//     aggregate_params）并镜像到 option / ext。服务端会读其中任意一份，
//     缺任何一个都会**静默降级**成普通对话面模型。
//
//  4. **流式正文是补丁式增量**，不是快照：
//     `{"patch_op":[{"patch_value":{"content_block":[{"block_type":10000,
//     "content":{"text_block":{"text":"好"}}}]}}]}`。
//     只认 `event_data.message.content` 的解析器在这种帧上返回空 ——
//     这正是"聊天没反应"的根因。block_type 10040 是思考容器。
//
//  5. **健康账号不需要 a_bogus 签名**：带着自己的 device_id/fp/web_id +
//     有效会话 cookie，纯 HTTP POST 即可流式拿到回答。签名通道（借客户端页面
//     bdms.js 现场签名）只在风控拦截时才需要。
//
//  6. **额度查询不消耗推理额度，只认 cookie 不验签名**（/alice/.../quota/summary/）。
//
//  7. **签到的领取动作有服务端风控**（710010702）：纯网页会话直接调 checkin
//     一律回 710010702，且会吃掉当天机会。本渠道**只做只读状态查询**，
//     领取交给用户在本插件/桌面端手动完成（见 docs 里的边界说明）。
package doubao

import (
	"time"

	"workbuddy-api/internal/provider"
)

// Kind 渠道标识，同时是模型名前缀（doubao/xxx）。
const Kind = provider.Doubao

// 上游站点与端点。
const (
	// Base 上游站点根。
	Base = "https://www.doubao.com"
	// Origin 上游校验 Origin/Referer。
	Origin = "https://www.doubao.com"
	// Referer 对话接口的 Referer。
	Referer = "https://www.doubao.com/chat/"

	// EpChat 对话（SSE）。只认 content_block 块结构。
	EpChat = "/chat/completion"
	// EpQuota 额度汇总（只读，不消耗推理额度，只认 cookie 不验签名）。
	EpQuota = "/alice/commerce/sale/subscription/quota/summary/"
	// EpCampaignDetail 活动任务面板（**只读**）。查签到资格与已签状态。
	EpCampaignDetail = "/alice/ug/campaign/v3/detail/"

	// EpBreakStream 停止服务端生成（取消生成时止损，避免继续消耗额度）。
	EpBreakStream = "/im/message/break_stream_msg"

	// CampaignReferer 活动页 Referer（签到/任务类接口用）。
	CampaignReferer = "https://www.doubao.com/pc/agent-explore?enter_method=fixed_entry"
)

// ChatAid 聊天车道的 aid（网页版）。
const ChatAid = "497858"

// DesktopAid 豆包电脑版 App ID（活动类接口在桌面端注册过设备时用）。
const DesktopAid = "582478"

// DefaultBotId 默认 agent bot id（对齐 dsh-doubao-signin 的 DEFAULT_BOT_ID）。
const DefaultBotId = "7338286299411103781"

// DefaultPCVersion 默认对齐当前桌面端版本（UA 与 pc_version 参数共用）。
const DefaultPCVersion = "2.38.16"

// UA 伪装桌面端（**必须与 query 里的 doubao_pc_version 自洽** ——
// 风控比对「会话属于谁」与「请求自称是谁」，设备参数与 UA 需整体一致）。
const UA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) DoubaoDesktop/" + DefaultPCVersion +
	" Chrome/147.0.7727.149 Safari/537.36"

// SamanthaUA 活动类接口（签到状态查询）用的桌面端 UA。
//
// ⚠️ 必须是 **SamanthaDoubao 前缀** —— 豆包活动页前端有
// `/SamanthaDoubao/` 正则门禁，普通 UA 会被活动页直接拒。
//
// ⚠️ 但**活动接口与对话接口用不同的 UA 体系**，别混用：
//   - 活动/签到类接口：Chrome/… + `SamanthaDoubao/<ver>`（本常量）
//   - 对话/额度类接口：`DoubaoDesktop/<ver>` + Chrome/…（见 UA）
//
// ⚠️ Chrome 版本号必须与实际浏览器**一致**（bdms 的 t.consistent 检测位）。
const SamanthaUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/147.0.7727.149 Safari/537.36 SamanthaDoubao/" + DefaultPCVersion

// 活动接口的公共 query 参数（对齐 dsh-doubao-signin 的 COMMON_PARAMS）。
//
// ⚠️ **必须带**：活动接口（campaign/v3/detail 等）缺 query 会被拒，
// 且缺 pc_version / doubao_pc_version 时服务端会按错的形态判定登录态
// → 回 710012001「登录已过期」（明明 Cookie 是好的）。
var campaignCommonParams = map[string]string{
	"version_code":          "20800",
	"language":              "zh",
	"device_platform":       "web",
	"doubao_device_platform": "web",
	"aid":                   ChatAid,
	"real_aid":              ChatAid,
	"pkg_type":              "release_version",
	"pc_version":            DefaultPCVersion,
	"doubao_pc_version":     DefaultPCVersion,
	"samantha_web":          "1",
	"web_platform":          "desktop",
	"use-olympus-account":   "1",
	"web_tab_id":            "0",
	"device_id":             "",
	"region":                "CN",
	"sys_region":            "CN",
}

// 核心会话 Cookie 名（缺任何一个都算未登录）。
var CoreCookieNames = []string{"sessionid", "sessionid_ss", "sid_tt", "uid_tt"}

// 辅助会话 Cookie 名（缺了直连风险高，但核心齐备仍可尝试）。
var AuxCookieNames = []string{
	"sid_guard", "ttwid", "odin_tt", "passport_csrf_token", "s_v_web_id",
}

// CampaignScene 签到任务所属活动组。
const CampaignScene = "pc_incentive_task_mvp_v3"

// SigninTaskKind 签到任务 kind。
const SigninTaskKind = "daily_signin"

// 上游业务错误码（来自 dsh-doubao-signin 的实测枚举）。
const (
	// ErrCodeLoginInvalid 登录态失效（Cookie 过期）。
	ErrCodeLoginInvalid = 710012001
	// ErrCodeInvalidParam 请求体被拒（协议形状变了）。
	ErrCodeInvalidParam = 710020202
	// ErrCodeRateLimited 上游访问频繁。
	ErrCodeRateLimited = 710022002
	// ErrCodeRiskBlocked 被风控拒绝（滑块验证 / 缺设备会话）。
	ErrCodeRiskBlocked = 710022004
	// ErrCodeCheckinRiskBlocked 签到防猛点保护触发。
	ErrCodeCheckinRiskBlocked = 710010702
)

// 超时。
const (
	// requestTimeout 非流式请求超时上限（额度/签到状态等一问一答接口）。
	requestTimeout = 30 * time.Second
	// streamIdleTimeout 流中空闲超时（StreamHTTP 无总时长上限，靠本字段兜底）。
	streamIdleTimeout = 120 * time.Second
)

// utc8 豆包所有日期口径都是 UTC+8 墙钟（每日 0 点翻日、额度到期日）。
var utc8 = time.FixedZone("UTC+8", 8*60*60)
