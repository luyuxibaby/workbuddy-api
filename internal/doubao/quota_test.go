package doubao

import (
	"encoding/json"
	"strings"
	"testing"
)

// ===========================================================================
// 额度解析的两个高危点：
//  1. 金额字段可能是 "9,000" 这种**带千分位的字符串**（不是数字），
//     直接 strconv 会失败 → 面板额度恒 0。
//  2. 窗口明细可能在新位置（window_limit_section.window_limit_groups）
//     或旧位置（顶层 window_limit_groups），两处都要认。
// ===========================================================================

// TestNumAnyThousandSeparator 千分位字符串转数字。
func TestNumAnyThousandSeparator(t *testing.T) {
	cases := map[string]int64{
		"9,000":     9000,
		"1,234,567": 1234567,
		"0":         0,
		"":          0,
	}
	for in, want := range cases {
		if got := numAny(in); got != want {
			t.Errorf("numAny(%q) = %d, want %d", in, got, want)
		}
	}
	// 数字形态
	if got := numAny(float64(42)); got != 42 {
		t.Errorf("numAny(42.0) = %d, want 42", got)
	}
	// 其它类型返回 0
	if got := numAny(map[string]any{}); got != 0 {
		t.Errorf("numAny(map) = %d, want 0", got)
	}
}

// TestParseQuotaSummaryNewPosition 新结构：window_limit_section。
func TestParseQuotaSummaryNewPosition(t *testing.T) {
	payload := []byte(`{
	  "code": 0,
	  "data": {
	    "quota_remaining_amount": "9,000",
	    "window_limit_section": {
	      "window_limit_groups": [{
	        "name": "每日额度",
	        "window_limits": [{
	          "window_type": 1,
	          "total_amount": 10000,
	          "used_amount": 1000,
	          "remaining_amount": 9000,
	          "resets_at": 1767225600
	        }]
	      }]
	    }
	  }
	}`)
	s := parseQuotaSummary(payload)
	if s.Remaining != 9000 {
		t.Errorf("Remaining = %d, want 9000", s.Remaining)
	}
	if len(s.Windows) != 1 {
		t.Fatalf("Windows = %d, want 1: %+v", len(s.Windows), s.Windows)
	}
	w := s.Windows[0]
	if w.Total != 10000 || w.Used != 1000 || w.Remaining != 9000 {
		t.Errorf("窗口数值不对: %+v", w)
	}
	if w.Name != "每日额度" {
		t.Errorf("窗口名 = %q, want 每日额度", w.Name)
	}
}

// TestParseQuotaSummaryLegacyPosition 旧结构：顶层 window_limit_groups。
func TestParseQuotaSummaryLegacyPosition(t *testing.T) {
	payload := []byte(`{
	  "data": {
	    "quota_remaining_amount": 500,
	    "window_limit_groups": [{
	      "window_limits": [{"window_type": 2, "total_amount": 500, "used_amount": 0}]
	    }]
	  }
	}`)
	s := parseQuotaSummary(payload)
	if len(s.Windows) != 1 {
		t.Fatalf("旧结构窗口未解析: %+v", s.Windows)
	}
	if s.Windows[0].Type != 2 {
		t.Errorf("窗口类型 = %d, want 2", s.Windows[0].Type)
	}
}

// TestParseQuotaSummaryFallbackTotal 窗口缺失时用权威总额兜底
// （面板要看到数字而不是空白）。
func TestParseQuotaSummaryFallbackTotal(t *testing.T) {
	payload := []byte(`{"data":{"quota_remaining_amount":"1,200"}}`)
	s := parseQuotaSummary(payload)
	if len(s.Windows) != 1 {
		t.Fatalf("兜底窗口未生成: %+v", s.Windows)
	}
	if s.Windows[0].Remaining != 1200 {
		t.Errorf("兜底窗口额度 = %d, want 1200", s.Windows[0].Remaining)
	}
}

// TestParseQuotaSummaryBadJSON 坏 JSON 不 panic。
func TestParseQuotaSummaryBadJSON(t *testing.T) {
	s := parseQuotaSummary([]byte(`{bad`))
	if s == nil {
		t.Fatal("坏 JSON 返回 nil")
	}
	if len(s.Windows) != 0 {
		t.Errorf("坏 JSON 不应有窗口: %+v", s.Windows)
	}
}

// TestFirstRewardSummary reward_summaries 是**数组**形态，
// 直接当 map 断言会 panic（这是实现期真实踩过的坑）。
func TestFirstRewardSummary(t *testing.T) {
	// 数组形态
	v := []any{
		map[string]any{"reward_amount": float64(500)},
	}
	if got := firstRewardSummary(v); got != 500 {
		t.Errorf("数组形态 = %d, want 500", got)
	}
	// 单对象形态
	if got := firstRewardSummary(map[string]any{"reward_amount": float64(300)}); got != 300 {
		t.Errorf("对象形态 = %d, want 300", got)
	}
	// 空/未知形态不应 panic
	if got := firstRewardSummary(nil); got != 0 {
		t.Errorf("nil = %d, want 0", got)
	}
	if got := firstRewardSummary("string"); got != 0 {
		t.Errorf("string = %d, want 0", got)
	}
}

// TestParseSigninState 签到状态解析（只读）。
//
// 真实结构：data.tasks[] → 任务里有 daily_checkin 子对象
// （checked_in_today / continuous_days / last_checkin_date / reward.reward_amount）。
func TestParseSigninState(t *testing.T) {
	data := map[string]any{
		"tasks": []any{
			map[string]any{
				"task_kind":   "daily_signin",
				"task_status": float64(2),
				"reward_mode": float64(2),
				"daily_checkin": map[string]any{
					"checked_in_today":  false,
					"continuous_days":   float64(7),
					"last_checkin_date": "2026-12-13",
					"reward":            map[string]any{"reward_amount": float64(800)},
				},
				"reward_summaries": []any{
					map[string]any{"reward_amount": float64(800)},
				},
			},
		},
	}
	st := parseSigninState(data)
	if !st.Found {
		t.Fatal("应识别到签到任务")
	}
	if st.Checked {
		t.Error("checked_in_today=false 时不应判为已签")
	}
	if !st.Claimable {
		t.Error("task_status=2 且未签时应判为可领")
	}
	if st.Days != 7 {
		t.Errorf("连续天数 = %d, want 7", st.Days)
	}
	if st.Reward != 800 {
		t.Errorf("可领额度 = %d, want 800", st.Reward)
	}
	if st.LastDate != "2026-12-13" {
		t.Errorf("上次签到日 = %q", st.LastDate)
	}
	if st.Message == "" {
		t.Error("应有可读说明")
	}
}

// TestParseSigninStateChecked 已签到场景。
func TestParseSigninStateChecked(t *testing.T) {
	data := map[string]any{
		"tasks": []any{
			map[string]any{
				"task_kind":   "daily_signin",
				"task_status": float64(2),
				"daily_checkin": map[string]any{
					"checked_in_today": true,
					"continuous_days":  float64(3),
				},
			},
		},
	}
	st := parseSigninState(data)
	if !st.Checked {
		t.Error("checked_in_today=true 时应判为已签")
	}
	if st.Claimable {
		t.Error("已签到时不应判为可领")
	}
}

// TestParseSigninStateNoTask 无签到任务（工作版/企业账号）。
func TestParseSigninStateNoTask(t *testing.T) {
	st := parseSigninState(map[string]any{"tasks": []any{}})
	if st.Found {
		t.Error("无任务时 Found 应为 false")
	}
	if st.Message == "" {
		t.Error("无任务时也应给出说明")
	}
}

// TestClassifyErrors 错误码分类。
func TestClassifyErrors(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   string
	}{
		{200, `{"code":0}`, "none"},
		{401, `{"code":710012001}`, "session_dead"},
		{400, `{"code":710020202}`, "bad_params"},
		{429, `{"code":710022002}`, "soft_rate"},
		{200, `{"code":710022004}`, "waf_block"},
	}
	for _, c := range cases {
		got := Classify(c.status, c.body).String()
		if got != c.want {
			t.Errorf("Classify(%d, %s) = %s, want %s", c.status, c.body, got, c.want)
		}
	}
}

// TestExtractCookieValue 从 Cookie 串取值。
func TestExtractCookieValue(t *testing.T) {
	cookie := "sessionid=abc123; sessionid_ss=def456; sid_tt=ghi789; uid_tt=uid-42"
	if got := ExtractCookieValue(cookie, "sessionid"); got != "abc123" {
		t.Errorf("sessionid = %q, want abc123", got)
	}
	if got := ExtractCookieValue(cookie, "uid_tt"); got != "uid-42" {
		t.Errorf("uid_tt = %q, want uid-42", got)
	}
	if got := ExtractCookieValue(cookie, "notexist"); got != "" {
		t.Errorf("不存在应返回空串, got %q", got)
	}
}

// TestCheckCookieReadiness Cookie 完整性判定。
//
// 判据：核心四项（sessionid/sessionid_ss/sid_tt/uid_tt）**齐备**才算就绪；
// 辅助项缺失只记进 Missing（风险高但可尝试），不影响 OK。
func TestCheckCookieReadiness(t *testing.T) {
	// 缺核心字段
	r := checkCookie("foo=bar")
	if r.OK {
		t.Error("缺核心字段时不应判为就绪")
	}
	if len(r.Missing) == 0 {
		t.Error("应列出缺失的核心字段")
	}
	// 核心齐备 → 就绪（即使辅助项缺失）
	r = checkCookie("sessionid=a; sessionid_ss=b; sid_tt=c; uid_tt=d")
	if !r.OK || !r.HasCore {
		t.Errorf("核心齐备时应判为就绪: %+v", r)
	}
	// 缺一项核心 → 未就绪
	r = checkCookie("sessionid=a; sessionid_ss=b; sid_tt=c")
	if r.OK {
		t.Error("缺一项核心字段时不应判为就绪")
	}
}

// TestStaticPricing 费率表应覆盖全部模型。
func TestStaticPricing(t *testing.T) {
	prices := StaticPricing()
	models := StaticModels()
	if len(prices) != len(models) {
		t.Errorf("费率表 %d 条，模型表 %d 条，数量应一致", len(prices), len(models))
	}
	for _, p := range prices {
		if p.Model == "" {
			t.Error("费率条目缺模型名")
		}
	}
}

// TestStaticModelsAreBareNames 静态模型表返回**裸名**（无 channel 前缀）——
// 前缀由 server 层 buildModelEntry 统一拼（k.String() + "/" + mi.ID）。
// 这里锁死这一点，避免有人误加前缀导致 /v1/models 出现 "doubao/doubao/x"。
func TestStaticModelsAreBareNames(t *testing.T) {
	for _, m := range StaticModels() {
		if strings.Contains(m.ID, "/") {
			t.Errorf("模型名 %q 不应含 channel 前缀", m.ID)
		}
	}
}

// TestJSONMarshalSanity 确保关键结构可序列化（防 json tag 写错）。
func TestJSONMarshalSanity(t *testing.T) {
	p, _ := Lookup("doubao")
	raw, err := buildChatBody("doubao", p, []any{
		map[string]any{"role": "user", "content": "x"},
	}, false, "")
	if err != nil {
		t.Fatalf("buildChatBody: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("请求体不是合法 JSON: %v", err)
	}
	for _, key := range []string{"messages", "option", "client_meta"} {
		if _, ok := doc[key]; !ok {
			t.Errorf("请求体缺字段 %s", key)
		}
	}
}
