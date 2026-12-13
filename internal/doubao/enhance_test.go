package doubao

import (
	"encoding/json"
	"strings"
	"testing"
)

// ===========================================================================
// 智能省流路由
// ===========================================================================

// TestSelectSmartModel 各意图的选型结果。
func TestSelectSmartModel(t *testing.T) {
	cases := []struct {
		name      string
		msgs      []any
		hasTools  bool
		lowCredit bool
		wantModel string
		wantTier  string
	}{
		{
			name: "代码任务选高质量档",
			msgs: []any{map[string]any{
				"role": "user", "content": "帮我看看这段 Python 代码为什么报错",
			}},
			wantModel: "deepseek-v4-pro", wantTier: TierBalanced,
		},
		{
			name: "深度推理选高质量档",
			msgs: []any{map[string]any{
				"role": "user", "content": "深度分析一下这个架构设计的权衡",
			}},
			wantModel: "deepseek-v4-pro", wantTier: TierBalanced,
		},
		{
			name: "工具调用选高质量档",
			msgs: []any{map[string]any{
				"role": "user", "content": "帮我查一下今天的天气",
			}},
			hasTools:  true,
			wantModel: "deepseek-v4-pro", wantTier: TierBalanced,
		},
		{
			name: "低额度时降档到超省流",
			msgs: []any{map[string]any{
				"role": "user", "content": "帮我重构这个函数",
			}},
			lowCredit: true,
			wantModel: "deepseek-v4.1-flash", wantTier: TierEconomical,
		},
		{
			name: "短平快问答走免费档",
			msgs: []any{map[string]any{
				"role": "user", "content": "你好",
			}},
			wantModel: "doubao", wantTier: TierFree,
		},
		{
			name: "翻译走免费档",
			msgs: []any{map[string]any{
				"role": "user", "content": "翻译成英文",
			}},
			wantModel: "doubao", wantTier: TierFree,
		},
		{
			name: "中长文本走专家模式",
			msgs: []any{map[string]any{
				"role": "user", "content": strings.Repeat("请详细阐述一下这个方案的设计取舍与实现路径。", 12),
			}},
			wantModel: "doubao-expert", wantTier: TierFree,
		},
		{
			name: "低额度中长文本降档",
			msgs: []any{map[string]any{
				"role": "user", "content": strings.Repeat("请详细阐述一下这个方案的设计取舍与实现路径。", 12),
			}},
			lowCredit: true,
			wantModel: "doubao-2.1-lite", wantTier: TierEconomical,
		},
	}

	for _, c := range cases {
		d := SelectSmartModel(SmartRouteParams{
			Messages:       c.msgs,
			HasTools:       c.hasTools,
			ConserveCredits: c.lowCredit,
		})
		if d.Model != c.wantModel {
			t.Errorf("%s: model = %q, want %q（理由: %s）", c.name, d.Model, c.wantModel, d.Reason)
		}
		if d.Tier != c.wantTier {
			t.Errorf("%s: tier = %q, want %q", c.name, d.Tier, c.wantTier)
		}
		if d.Reason == "" {
			t.Errorf("%s: 缺选型理由", c.name)
		}
	}
}

// TestSelectSmartModelLongContext 超长上下文切 300K 长窗。
func TestSelectSmartModelLongContext(t *testing.T) {
	long := strings.Repeat("x", 45000)
	d := SelectSmartModel(SmartRouteParams{
		Messages: []any{map[string]any{"role": "user", "content": long}},
	})
	if d.Model != "qwen4-max" {
		t.Errorf("长上下文 model = %q, want qwen4-max", d.Model)
	}
	if d.Tier != TierLongContext {
		t.Errorf("长上下文 tier = %q, want %q", d.Tier, TierLongContext)
	}

	// 低额度时长上下文降到 0.01x 档的 300K 模型。
	d2 := SelectSmartModel(SmartRouteParams{
		Messages:        []any{map[string]any{"role": "user", "content": long}},
		ConserveCredits: true,
	})
	if d2.Model != "deepseek-v4.1-flash" {
		t.Errorf("低额度长上下文 model = %q, want deepseek-v4.1-flash", d2.Model)
	}
}

// TestSelectSmartModelQuotaWatermark 低额度水位判定。
func TestSelectSmartModelQuotaWatermark(t *testing.T) {
	msgs := []any{map[string]any{"role": "user", "content": "帮我重构这段代码"}}

	// 额度充足 → 高质量档。
	d := SelectSmartModel(SmartRouteParams{Messages: msgs, RemainingCredits: 100000})
	if d.Model != "deepseek-v4-pro" {
		t.Errorf("额度充足 model = %q, want deepseek-v4-pro", d.Model)
	}

	// 额度低于底线 → 降档。
	d2 := SelectSmartModel(SmartRouteParams{
		Messages: msgs, RemainingCredits: 100, MinCreditsToKeep: 500,
	})
	if d2.Model != "deepseek-v4.1-flash" {
		t.Errorf("低额度 model = %q, want deepseek-v4.1-flash", d2.Model)
	}
}

// TestSmartModelIsKnown smart 必须能被 Lookup 解析。
func TestSmartModelIsKnown(t *testing.T) {
	if !IsSmartModel("doubao/smart") {
		t.Error("doubao/smart 应识别为智能路由模型")
	}
	if !KnownModel("doubao/smart") {
		t.Error("doubao/smart 应是已知模型")
	}
	if _, ok := Lookup("doubao/smart"); !ok {
		t.Error("Lookup(doubao/smart) 应有形态档案")
	}
	// 旧名 doubao-smart 仍指向上游真实模型 doubao-auto（语义不变）。
	if p, ok := Lookup("doubao/doubao-smart"); !ok || p.ItemKey != models["doubao-auto"].ItemKey {
		t.Error("旧名 doubao-smart 应仍指向 doubao-auto（不得改变语义）")
	}
}

// ===========================================================================
// 重复思考循环保护
// ===========================================================================

// TestThinkingGuardDetectsLoop 复读应被检出。
func TestThinkingGuardDetectsLoop(t *testing.T) {
	g := NewThinkingGuard()
	// 构造一段复读内容：同样的 45 行反复出现。
	line := "步骤 1：检查输入参数的类型与范围，确认边界条件是否覆盖。"
	hit := false
	for i := 0; i < 60 && !hit; i++ {
		chunk := strings.Repeat(line+"\n", 45)
		hit = g.Observe(chunk)
	}
	if !hit {
		t.Error("复读内容应被检出")
	}
	if !g.Detected() {
		t.Error("Detected() 应为 true")
	}
	// 检出后锁定：后续 observe 不再触发。
	if g.Observe("再观察一次") {
		t.Error("检出后不应重复触发")
	}
}

// TestThinkingGuardNormalThinking 正常长推理不应误判。
func TestThinkingGuardNormalThinking(t *testing.T) {
	g := NewThinkingGuard()
	hit := false
	for i := 0; i < 60 && !hit; i++ {
		// 每行内容都不同 —— 正常推理。
		chunk := ""
		for j := 0; j < 45; j++ {
			chunk += "分析维度 " + itoa(i*45+j) + "：考虑并发与一致性的取舍\n"
		}
		hit = g.Observe(chunk)
	}
	if hit {
		t.Error("正常推理不应被判为复读循环")
	}
}

// TestThinkingGuardShortText 短文本不触发。
func TestThinkingGuardShortText(t *testing.T) {
	g := NewThinkingGuard()
	if g.Observe("简单一句话") {
		t.Error("短文本不应触发复读保护")
	}
}

// ===========================================================================
// 视觉（豆包之眼）
// ===========================================================================

// TestVisionModes 8 种模式齐全。
func TestVisionModes(t *testing.T) {
	want := []string{"general", "ocr", "ui", "debug", "diff", "reverse_prompt", "translate", "extract_json"}
	if len(VisionModes) != len(want) {
		t.Fatalf("视觉模式数 = %d, want %d", len(VisionModes), len(want))
	}
	for _, id := range want {
		m, ok := VisionModes[id]
		if !ok {
			t.Errorf("缺视觉模式 %s", id)
			continue
		}
		if m.SystemHint == "" {
			t.Errorf("视觉模式 %s 缺提示词", id)
		}
	}
}

// TestParseVisionModel 模型名解析。
func TestParseVisionModel(t *testing.T) {
	mode, base, ok := ParseVisionModel("doubao/vision-ocr")
	if !ok || mode != "ocr" || base != "doubao" {
		t.Errorf("解析 = (%q,%q,%v), want (ocr,doubao,true)", mode, base, ok)
	}
	mode, base, ok = ParseVisionModel("doubao/vision-diff@doubao-expert")
	if !ok || mode != "diff" || base != "doubao-expert" {
		t.Errorf("解析 = (%q,%q,%v), want (diff,doubao-expert,true)", mode, base, ok)
	}
	if _, _, ok := ParseVisionModel("doubao/deepseek-v4-pro"); ok {
		t.Error("普通模型不应被解析为视觉模型")
	}
	// 视觉模型必须能被 Lookup / KnownModel 识别。
	if !KnownModel("doubao/vision-ocr") {
		t.Error("doubao/vision-ocr 应是已知模型")
	}
}

// TestBuildVisionPrompt 提示词组装。
func TestBuildVisionPrompt(t *testing.T) {
	mode, text := BuildVisionPrompt("ocr", "提取这张表", 1)
	if mode != "ocr" {
		t.Errorf("mode = %q, want ocr", mode)
	}
	if !strings.Contains(text, "逐字逐行高精度提取") {
		t.Errorf("应含 ocr 模式提示词: %s", text)
	}
	if !strings.Contains(text, "提取这张表") {
		t.Errorf("应含用户问题: %s", text)
	}

	// 多图时应说明图片数量。
	_, text2 := BuildVisionPrompt("diff", "", 3)
	if !strings.Contains(text2, "3 张图片") {
		t.Errorf("多图时应说明数量: %s", text2)
	}
}

// TestBuildChatBodyWithImages 图片块结构（10052，独立 message）。
func TestBuildChatBodyWithImages(t *testing.T) {
	imgs := []VisionImage{
		{URI: "uri-1", CDNURL: "https://cdn/1.png", Name: "a.png", Format: "png", Width: 100, Height: 200},
	}
	p := models["doubao"]
	payload, err := buildChatBodyWithImages("doubao", p, "看这张图", imgs)
	if err != nil {
		t.Fatalf("buildChatBodyWithImages: %v", err)
	}
	var req chatRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		t.Fatalf("解析请求体失败: %v", err)
	}
	if len(req.Messages) != 2 {
		t.Fatalf("消息数 = %d, want 2（附件独立成一条 message）", len(req.Messages))
	}
	imgMsg := req.Messages[0]
	if len(imgMsg.ContentBlock) != 1 {
		t.Fatalf("附件消息块数 = %d, want 1", len(imgMsg.ContentBlock))
	}
	blk := imgMsg.ContentBlock[0]
	if blk.BlockType != blockTypeImage {
		t.Errorf("block_type = %d, want %d", blk.BlockType, blockTypeImage)
	}
	// JSON round-trip 后 attachment_block 是 map 结构（Content 是 map[string]any）。
	abMap, ok := blk.Content["attachment_block"].(map[string]any)
	if !ok {
		t.Fatalf("attachment_block 结构不对: %+v", blk.Content)
	}
	atts, ok := abMap["attachments"].([]any)
	if !ok || len(atts) != 1 {
		t.Fatalf("attachments 结构不对: %+v", abMap)
	}
	att, _ := atts[0].(map[string]any)
	imgMap, _ := att["image"].(map[string]any)
	if imgMap["uri"] != "uri-1" {
		t.Errorf("uri = %v, want uri-1", imgMap["uri"])
	}
	ori, _ := imgMap["image_ori"].(map[string]any)
	if ori["url"] != "https://cdn/1.png" {
		t.Errorf("cdn url = %v", ori["url"])
	}
	if ori["width"].(float64) != 100 || ori["height"].(float64) != 200 {
		t.Errorf("尺寸不对: %v x %v", ori["width"], ori["height"])
	}
	// 文本块在第二条消息里。
	txtMsg := req.Messages[1]
	if len(txtMsg.ContentBlock) != 1 || txtMsg.ContentBlock[0].BlockType != blockTypeText {
		t.Errorf("文本消息块不对: %+v", txtMsg.ContentBlock)
	}
}

// TestHasImageContent 检测消息里的图片。
func TestHasImageContent(t *testing.T) {
	withImg := []any{map[string]any{
		"role": "user",
		"content": []any{
			map[string]any{"type": "text", "text": "看图"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://x/1.png"}},
		},
	}}
	if !hasImageContent(withImg) {
		t.Error("应识别出图片")
	}
	plain := []any{map[string]any{"role": "user", "content": "你好"}}
	if hasImageContent(plain) {
		t.Error("纯文本不应识别出图片")
	}
}

// TestImageURLOf 两种图片形态都能取到 URL。
func TestImageURLOf(t *testing.T) {
	a := map[string]any{
		"type": "image_url", "image_url": map[string]any{"url": "https://x/1.png"},
	}
	if got := imageURLOf(a); got != "https://x/1.png" {
		t.Errorf("image_url 对象形态 = %q", got)
	}
	b := map[string]any{"type": "input_image", "image_url": "https://x/2.png"}
	if got := imageURLOf(b); got != "https://x/2.png" {
		t.Errorf("input_image 形态 = %q", got)
	}
}

// ===========================================================================
// 取消生成止损
// ===========================================================================

// TestExtractStreamIDs 会话/提问 ID 提取。
func TestExtractStreamIDs(t *testing.T) {
	// SSE_ACK 帧（无 event_type，必须无条件下探 ack_client_meta）。
	cid, qid := extractStreamIDs([]byte(`{"ack_client_meta":{"conversation_id":"90000000000000001","reply_msg_id":"123456789"}}`))
	if cid != "90000000000000001" {
		t.Errorf("cid = %q", cid)
	}
	if qid != "123456789" {
		t.Errorf("qid = %q", qid)
	}

	// 顶层形态。
	cid2, _ := extractStreamIDs([]byte(`{"conversation_id":"123456"}`))
	if cid2 != "123456" {
		t.Errorf("顶层 cid = %q", cid2)
	}

	// 非数字 ID 不认（形态校验）。
	cid3, qid3 := extractStreamIDs([]byte(`{"conversation_id":"abc","question_id":"xyz"}`))
	if cid3 != "" || qid3 != "" {
		t.Errorf("非数字 ID 不应被接受: %q / %q", cid3, qid3)
	}

	// 短数字不是合法消息 ID。
	_, qid4 := extractStreamIDs([]byte(`{"question_id":"123"}`))
	if qid4 != "" {
		t.Errorf("过短的消息 ID 不应被接受: %q", qid4)
	}
}

// ===========================================================================
// 签到真签名：UA 与 Cookie 筛选
// ===========================================================================

// TestBuildSamanthaUA UA 必须带真实 Chrome 版本 + SamanthaDoubao 前缀。
func TestBuildSamanthaUA(t *testing.T) {
	ua := buildSamanthaUA("Mozilla/5.0 Chrome/147.0.7727.149 Safari/537.36", "2.38.16")
	if !strings.Contains(ua, "Chrome/147.0.7727.149") {
		t.Errorf("UA 应含真实 Chrome 版本: %s", ua)
	}
	if !strings.Contains(ua, "SamanthaDoubao/2.38.16") {
		t.Errorf("UA 应含 SamanthaDoubao 前缀: %s", ua)
	}
	// 版本号取不到时兜底。
	ua2 := buildSamanthaUA("", "2.38.16")
	if !strings.Contains(ua2, "SamanthaDoubao/2.38.16") {
		t.Errorf("兜底 UA 缺 SamanthaDoubao: %s", ua2)
	}
}

// TestMatchedClientHints Client Hints 版本须与 UA 一致。
func TestMatchedClientHints(t *testing.T) {
	md := matchedClientHints("Mozilla/5.0 Chrome/147.0.7727.149 Safari/537.36")
	brands, _ := md["brands"].([]any)
	if len(brands) == 0 {
		t.Fatal("缺 brands")
	}
	b0, _ := brands[1].(map[string]any)
	if b0["version"] != "147" {
		t.Errorf("brands major = %v, want 147", b0["version"])
	}
	if md["fullVersion"] != "147.0.7727.149" {
		t.Errorf("fullVersion = %v", md["fullVersion"])
	}
}

// TestFilterAuthCookies 只同步鉴权类 Cookie，不覆盖活体反爬 Cookie。
func TestFilterAuthCookies(t *testing.T) {
	cookie := "sessionid=a; sessionid_ss=b; sid_tt=c; uid_tt=d; ttwid=live-ttwid; " +
		"s_v_web_id=live-webid; msToken=live-mstoken; passport_csrf_token=e"
	got := filterAuthCookies(cookie)
	for _, want := range []string{"sessionid", "sessionid_ss", "sid_tt", "uid_tt", "passport_csrf_token"} {
		if _, ok := got[want]; !ok {
			t.Errorf("应同步 %s", want)
		}
	}
	// 活体反爬 Cookie 不能被旧快照覆盖。
	for _, unwanted := range []string{"ttwid", "s_v_web_id", "msToken"} {
		if _, ok := got[unwanted]; ok {
			t.Errorf("不应同步活体反爬 Cookie %s", unwanted)
		}
	}
}

// TestRiskAttemptCounting 风控计数按 UTC+8 归日。
func TestRiskAttemptCounting(t *testing.T) {
	path := t.TempDir() + "/risk.json"
	if n := readRiskAttempts(path); n != 0 {
		t.Errorf("初始计数 = %d, want 0", n)
	}
	if n := recordRiskAttempt(path); n != 1 {
		t.Errorf("首次记录 = %d, want 1", n)
	}
	if n := recordRiskAttempt(path); n != 2 {
		t.Errorf("二次记录 = %d, want 2", n)
	}
	if n := readRiskAttempts(path); n != 2 {
		t.Errorf("读取计数 = %d, want 2", n)
	}
}

// TestSafeFileSegment 账号标识转安全路径片段。
func TestSafeFileSegment(t *testing.T) {
	if got := safeFileSegment("../../etc/passwd"); strings.Contains(got, "/") || strings.Contains(got, "..") {
		t.Errorf("未净化路径片段: %q", got)
	}
	if got := safeFileSegment(""); got != "default" {
		t.Errorf("空串应兜底为 default, got %q", got)
	}
}

// ===========================================================================
// 额度/活动接口的 query 参数（修复「额度恒为 0」「误报登录过期」）
// ===========================================================================

// TestBuildQuotaQuery 额度端点必须带 aid/device_platform/_t。
//
// 缺 query 时上游返回 HTTP 200 + **空 data** → 额度恒为 0（面板显示 0 积分），
// 且登录校验会误判「凭据有效」—— 实测 2026-12-13。
func TestBuildQuotaQuery(t *testing.T) {
	q := buildQuotaQuery()
	for _, key := range []string{"aid=", "device_platform=", "_t="} {
		if !strings.Contains(q, key) {
			t.Errorf("额度 query 缺 %q: %s", key, q)
		}
	}
	if !strings.Contains(q, "aid="+ChatAid) {
		t.Errorf("额度 query 的 aid 不对: %s", q)
	}
}

// TestBuildCampaignQuery 活动端点必须带完整公共参数。
//
// 缺 pc_version / doubao_pc_version / web_id 等时，服务端按错的形态判定登录态
// → 回 710012001「登录已过期」（明明 Cookie 是好的）—— 实测 2026-12-13。
func TestBuildCampaignQuery(t *testing.T) {
	q := buildCampaignQuery(&deviceIdentity{WebID: "76abc", TeaUUID: "0123456789abcdef"})
	for _, key := range []string{
		"aid=", "real_aid=", "version_code=", "language=", "device_platform=",
		"doubao_device_platform=", "pc_version=", "doubao_pc_version=",
		"samantha_web=", "web_platform=", "web_id=", "tea_uuid=", "_t=",
	} {
		if !strings.Contains(q, key) {
			t.Errorf("活动 query 缺 %q: %s", key, q)
		}
	}
	if !strings.Contains(q, "web_id=76abc") {
		t.Errorf("活动 query 的 web_id 不对: %s", q)
	}
}

// TestSamanthaUAHasPrefix 活动接口 UA 必须带 SamanthaDoubao 前缀。
func TestSamanthaUAHasPrefix(t *testing.T) {
	if !strings.Contains(SamanthaUA, "SamanthaDoubao/") {
		t.Errorf("活动 UA 缺 SamanthaDoubao 前缀: %s", SamanthaUA)
	}
}

// TestQuotaSummaryFromRealResponse 用真实上游响应验证额度解析。
//
// 回归背景（2026-12-13）：额度端点缺 query → 返回 HTTP 200 + 空 data
// → 面板恒显示 0 积分。补上 query 后真实响应形如本用例。
func TestQuotaSummaryFromRealResponse(t *testing.T) {
	raw := `{"data":{
	  "current_subscription":{"display":{"product_name":"个人订阅","short_name":"免费体验"},"status":3},
	  "enterprise_window_limit_section":{"entitlement_count":0,"window_limit_groups":[]},
	  "incentive_quota_section":{"entitlement_count":4,"window_limit_groups":[
	    {"feature_group":"doubao_activity_reward_quota","feature_group_name":"活动赠送额度",
	     "window_limits":[{"end_time":1798481017221,"item_type":0,"total_amount":"7,400","used_amount":"0","window_type":3}]}]},
	  "member_info":{"hasActiveSubscription":true,"usr_type":1},
	  "quota_blance_usage":[{"category":1,"title":"套餐","total_amount":"7,200","used_amount":"0"},
	                        {"category":3,"title":"赠送","total_amount":"7,400","used_amount":"0"}],
	  "quota_remaining_amount":"14,600",
	  "window_limit_section":{"entitlement_count":0,"window_limit_groups":[
	    {"feature_group":"monthly_quota","window_limits":[
	      {"end_time":1798480701396,"item_type":1,"total_amount":"7,200","used_amount":"0","window_type":4}]}]}
	},"code":0,"msg":"","message":""}`

	s := parseQuotaSummary([]byte(raw))
	if s.Remaining != 14600 {
		t.Errorf("Remaining = %d, want 14600", s.Remaining)
	}
	if len(s.Windows) != 2 {
		t.Fatalf("窗口数 = %d, want 2（套餐 + 活动赠送）: %+v", len(s.Windows), s.Windows)
	}
	// 套餐积分（type=4）与活动赠送额度（type=3）都要在，且带到期时间。
	var sawMonthly, sawGift bool
	for _, w := range s.Windows {
		if w.Type == 4 && w.Total == 7200 && w.ResetsAt == 1798480701 {
			sawMonthly = true
		}
		if w.Type == 3 && w.Total == 7400 && w.ResetsAt == 1798481017 {
			sawGift = true
		}
	}
	if !sawMonthly {
		t.Errorf("缺套餐积分窗口: %+v", s.Windows)
	}
	if !sawGift {
		t.Errorf("缺活动赠送额度窗口: %+v", s.Windows)
	}
	// 分类余额也要读到（DSH 的 quota_blance_usage）。
	if len(s.Balances) != 2 {
		t.Errorf("分类余额数 = %d, want 2: %+v", len(s.Balances), s.Balances)
	}
	// 转成 ResourceItem 后要带到期日（供「7 天内临期」提醒）。
	items := s.toResourceItems()
	if len(items) == 0 {
		t.Fatal("toResourceItems 为空")
	}
	var sawExpire bool
	for _, it := range items {
		if it.ExpireAt != "" {
			sawExpire = true
		}
	}
	if !sawExpire {
		t.Errorf("条目缺到期日（临期提醒会失效）: %+v", items)
	}
}

// TestQuotaSummaryEmptyForFreeAccount 无额度账号（usr_type=5）不应报错，额度为 0。
//
// 实测：个人版免费账号返回 window_limit_section:{} 且无 quota_remaining_amount。
// 这时返回 0 是**正确**的（账号本来就没工作额度），不是解析失败。
func TestQuotaSummaryEmptyForFreeAccount(t *testing.T) {
	raw := `{"data":{"current_subscription":{"display":{"short_name":"免费体验"}},
	  "enterprise_window_limit_section":{"entitlement_count":0,"window_limit_groups":[]},
	  "member_info":{"hasActiveSubscription":false,"usr_type":5},
	  "switch_data":{"show_consumption":true},
	  "window_limit_section":{}},"code":0,"msg":"","message":""}`
	s := parseQuotaSummary([]byte(raw))
	if s.Remaining != 0 {
		t.Errorf("Remaining = %d, want 0", s.Remaining)
	}
	if len(s.Windows) != 0 {
		t.Errorf("窗口数 = %d, want 0: %+v", len(s.Windows), s.Windows)
	}
}
