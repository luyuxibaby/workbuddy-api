// quota.go 豆包额度解析。
//
// 端点 `/alice/commerce/sale/subscription/quota/summary/` —— **只读**，
// 不消耗推理额度，只认 cookie 不验签名。
//
// # 结构（豆包 2026-11 改版后）
//
//	data.quota_remaining_amount          剩余总额（字符串带千分位 "3,921"），**权威字段**
//	data.quota_blance_usage[]             余额分类（category/title/total_amount/used_amount）
//	data.window_limit_section.window_limit_groups[].window_limits[]
//	                                     消耗窗口。window_type 4=月度套餐（带 start/end_time），
//	                                     3=活动赠送额度
//
// # 旧结构（2026-10 及以前，保留兼容）
//
//	顶层 window_limit_groups[].window_limits[]
//
// 金额字段可能是 "9,000" 这种带千分位的字符串，必须先去逗号再转数字。
package doubao

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/provider"
)

// quotaWindow 额度窗口。
type quotaWindow struct {
	// Type 窗口类型（3=活动赠送 / 4=套餐积分 / 1=5小时 / 2=周，均已下线仅留兼容）。
	Type int
	// Name 窗口名。
	Name string
	// Total 总额。
	Total int64
	// Used 已用。
	Used int64
	// Remaining 剩余。
	Remaining int64
	// ResetsAt 到期时刻（Unix 秒）；0 = 上游未下发。
	ResetsAt int64
}

// quotaSummary 额度汇总。
type quotaSummary struct {
	// Remaining 权威剩余总额。
	Remaining int64
	// Windows 额度窗口明细。
	Windows []quotaWindow
	// Balances 分类余额明细。
	Balances []quotaBalance
}

// quotaBalance 分类余额。
type quotaBalance struct {
	Category string
	Title    string
	Total    int64
	Used     int64
}

// fetchQuota 拉取并解析额度汇总。
func (c *Client) fetchQuota(a *auth.Auth) (*quotaSummary, error) {
	cookie, err := ensureCredential(a)
	if err != nil {
		return nil, err
	}
	status, raw, err := c.do(context.Background(), http.MethodPost,
		EpQuota+"?"+buildQuotaQuery(), cookie, map[string]string{
			"content-type": "application/json",
		}, []byte("{}"))
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, &provider.Error{
			Kind:   Classify(status, string(raw)),
			Status: status,
			Msg:    fmt.Sprintf("豆包额度端点 HTTP %d: %s", status, truncate(string(raw), 200)),
		}
	}
	// 业务错误码（HTTP 仍是 200）：登录失效等必须报错，
	// 否则会被当成「额度为 0」——账号不进冷却、面板显示 0，用户无从察觉。
	if err := envelopeError(raw, status); err != nil {
		return nil, err
	}
	return parseQuotaSummary(raw), nil
}

// buildQuotaQuery 构造额度端点的 query 参数。
//
// ⚠️ **必须带 query** —— 对齐 dsh-doubao-signin 的 getQuota：
// `?aid=497858&device_platform=web&_t=<时间戳>`。
// 缺 query 时上游返回 HTTP 200 + **空 data**，表现为「额度恒为 0」，
// 而账号其实是有额度的（实测 2026-12-13：面板显示 0 积分即此因）。
//
// `_t` 是时间戳，用于绕开上游缓存。
func buildQuotaQuery() string {
	q := url.Values{}
	q.Set("aid", ChatAid)
	q.Set("device_platform", "web")
	q.Set("_t", strconv.FormatInt(timeNowUnixMilli(), 10))
	return q.Encode()
}

// fetchQuotaItems 拉取额度并转成 provider.ResourceItem 列表。
func (c *Client) fetchQuotaItems(a *auth.Auth) ([]provider.ResourceItem, error) {
	sum, err := c.fetchQuota(a)
	if err != nil {
		return nil, err
	}
	return sum.toResourceItems(), nil
}

// toResourceItems 把额度汇总转成面板可显示的条目。
//
// 窗口条目带到期时间（ExpireAt，日期粒度 UTC+8），供临期统计与积分流水对账。
func (s *quotaSummary) toResourceItems() []provider.ResourceItem {
	var out []provider.ResourceItem
	for _, w := range s.Windows {
		item := provider.ResourceItem{
			Name:   w.Name,
			Total:  w.Total,
			Used:   w.Used,
			Remain: w.Remaining,
			Key:    fmt.Sprintf("window:%d:%s", w.Type, w.Name),
			Usable: true,
		}
		if w.ResetsAt > 0 {
			item.ExpireAt = time.Unix(w.ResetsAt, 0).In(utc8).Format("2006-01-02")
		}
		out = append(out, item)
	}
	// 没有窗口明细时回退到分类余额（上游只有 quota_blance_usage 的形态）。
	if len(out) == 0 {
		for _, b := range s.Balances {
			name := b.Title
			if name == "" {
				name = b.Category
			}
			if name == "" {
				name = "额度余额"
			}
			out = append(out, provider.ResourceItem{
				Name:   name,
				Total:  b.Total,
				Used:   b.Used,
				Remain: b.Total - b.Used,
				Key:    "balance:" + name,
				Usable: true,
			})
		}
	}
	return out
}

// parseQuotaSummary 解析上游额度 JSON。
//
// 结构可能有 data / result 包裹层；窗口可能在旧位置（顶层 window_limit_groups）
// 或新位置（window_limit_section / enterprise_window_limit_section /
// incentive_quota_section）。两处都认。
func parseQuotaSummary(payload []byte) *quotaSummary {
	var root map[string]any
	if err := json.Unmarshal(payload, &root); err != nil {
		return &quotaSummary{}
	}
	for _, key := range []string{"data", "result"} {
		if sub, ok := root[key].(map[string]any); ok && sub != nil {
			root = sub
		}
	}

	out := &quotaSummary{}

	// 权威剩余总额（字符串带千分位）。
	if v := numAny(root["quota_remaining_amount"]); v > 0 {
		out.Remaining = v
	}

	// 窗口明细。
	seen := map[string]bool{}
	groups := map[string]any{}
	if legacy, ok := root["window_limit_groups"].([]any); ok && len(legacy) > 0 {
		groups["legacy"] = legacy
	} else {
		for _, sec := range []string{"window_limit_section", "enterprise_window_limit_section", "incentive_quota_section"} {
			if secObj, ok := root[sec].(map[string]any); ok {
				if g, ok := secObj["window_limit_groups"].([]any); ok && len(g) > 0 {
					groups[sec] = g
				}
			}
		}
	}
	for _, gs := range groups {
		for _, gAny := range gs.([]any) {
			g, ok := gAny.(map[string]any)
			if !ok {
				continue
			}
			limits, ok := g["window_limits"].([]any)
			if !ok {
				continue
			}
			for _, lAny := range limits {
				w, ok := parseQuotaWindow(lAny, g)
				if !ok {
					continue
				}
				key := fmt.Sprintf("%d:%d:%d:%d", w.Type, w.Total, w.Used, w.ResetsAt)
				if seen[key] {
					continue
				}
				seen[key] = true
				out.Windows = append(out.Windows, w)
			}
		}
	}

	// 分类余额。
	if bal, ok := root["quota_blance_usage"].([]any); ok {
		for _, bAny := range bal {
			b, ok := bAny.(map[string]any)
			if !ok {
				continue
			}
			out.Balances = append(out.Balances, quotaBalance{
				Category: strAny(b["category"]),
				Title:    strAny(b["title"]),
				Total:    firstNum(b["total_amount"], b["total"]),
				Used:     firstNum(b["used_amount"], b["used"]),
			})
		}
	}

	// 窗口缺失时用权威总额兜底（面板要看到数字而不是空白）。
	if len(out.Windows) == 0 && out.Remaining > 0 {
		out.Windows = append(out.Windows, quotaWindow{
			Type: 4, Name: "额度余额", Total: out.Remaining, Remaining: out.Remaining,
		})
	}
	return out
}

// parseQuotaWindow 解析单个额度窗口。
func parseQuotaWindow(v any, group map[string]any) (quotaWindow, bool) {
	w, ok := v.(map[string]any)
	if !ok {
		return quotaWindow{}, false
	}
	wt := int(numAny(w["window_type"]))
	name := windowName(wt)
	if t := strAny(w["name"]); t != "" {
		name = t
	} else if t := strAny(group["name"]); t != "" {
		name = t
	}
	total := firstNum(w["total_amount"], w["total"], w["quota"])
	used := firstNum(w["used_amount"], w["used"])
	remaining := firstNum(w["remaining_amount"], w["remaining"])
	if remaining == 0 && total > 0 {
		remaining = total - used
	}
	resets := int64(0)
	for _, k := range []string{"end_time", "reset_time", "expire_time", "start_time"} {
		if v := numAny(w[k]); v > 0 {
			resets = v
			break
		}
	}
	// 时间戳可能是秒或毫秒：大于 1e11 视为毫秒。
	if resets > 1e11 {
		resets /= 1000
	}
	if total == 0 && remaining == 0 {
		return quotaWindow{}, false
	}
	return quotaWindow{
		Type: wt, Name: name, Total: total, Used: used, Remaining: remaining, ResetsAt: resets,
	}, true
}

// windowName 窗口类型 → 人类可读名。
func windowName(t int) string {
	switch t {
	case 1:
		return "5小时窗口"
	case 2:
		return "周额度"
	case 3:
		return "活动赠送额度"
	case 4:
		return "套餐积分"
	default:
		return "额度"
	}
}

// numAny 把任意数值形态（数字 / 带千分位字符串）转成 int64。
//
// 上游金额字段可能是 "9,000" 这种带千分位的字符串，必须先去逗号再转数字。
func numAny(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	case json.Number:
		i, _ := n.Int64()
		return i
	case string:
		s := strings.ReplaceAll(strings.TrimSpace(n), ",", "")
		s = strings.TrimSuffix(s, ".0")
		if s == "" {
			return 0
		}
		i, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0
		}
		return int64(i)
	}
	return 0
}

// firstNum 取第一个非零的数值。
func firstNum(vals ...any) int64 {
	for _, v := range vals {
		if n := numAny(v); n != 0 {
			return n
		}
	}
	return 0
}

// firstRewardSummary 从 reward_summaries 中取出可领额度。
// 上游有两种形态：数组（[]any）或单个对象（map[string]any），两者都要兼容。
func firstRewardSummary(v any) int64 {
	switch t := v.(type) {
	case []any:
		for _, item := range t {
			if n := firstRewardSummary(item); n != 0 {
				return n
			}
		}
	case map[string]any:
		if n := firstNum(t["reward_amount"], t["amount"], t["value"]); n != 0 {
			return n
		}
	}
	return 0
}

// strAny 取字符串值。
func strAny(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

// ---------------------------------------------------------------------------
// 签到状态（只读）
// ---------------------------------------------------------------------------

// SigninState 豆包签到状态（**只读查询的结果**，不含领取动作）。
type SigninState struct {
	// Found 是否找到签到任务。
	Found bool
	// Checked 今日是否已签。
	Checked bool
	// Claimable 今日是否可领取（服务端状态判定）。
	Claimable bool
	// Status 上游 task_status。
	Status int
	// Days 连续签到天数。
	Days int64
	// Reward 本次可领额度。
	Reward int64
	// LastDate 上次签到日期。
	LastDate string
	// Message 人类可读说明。
	Message string
}

// parseSigninState 从活动详情响应里读签到状态。
//
// 判定（对齐 dsh-doubao-signin 的 readSigninState / isSigninClaimable）：
//   - 找到 task_kind/campaign_code == daily_signin 的任务；
//   - checked_in_today == true → 已签；
//   - task_status == 2，或 (task_status == 1 且 reward_mode == 2) → 可领。
func parseSigninState(data any) SigninState {
	root, ok := data.(map[string]any)
	if !ok {
		return SigninState{Message: "豆包签到状态接口没有返回任务列表"}
	}
	tasks, ok := root["tasks"].([]any)
	if !ok {
		if cg, ok := root["campaign_group"].(map[string]any); ok {
			tasks, _ = cg["tasks"].([]any)
		}
	}

	var task map[string]any
	var withDaily int
	for _, tAny := range tasks {
		t, ok := tAny.(map[string]any)
		if !ok {
			continue
		}
		if dc, ok := t["daily_checkin"].(map[string]any); ok {
			withDaily++
			if task == nil {
				task = t
				_ = dc
			}
		}
		if strAny(t["task_kind"]) == SigninTaskKind || strAny(t["campaign_code"]) == SigninTaskKind {
			task = t
			break
		}
	}
	if task == nil {
		return SigninState{
			Message: "当前账号没有每日签到任务（通常是工作版/企业账号）",
		}
	}

	dc, _ := task["daily_checkin"].(map[string]any)
	if dc == nil {
		return SigninState{Found: true, Message: "签到任务缺少今日签到状态"}
	}
	checked, _ := dc["checked_in_today"].(bool)
	status := int(numAny(task["task_status"]))
	rewardMode := int(numAny(task["reward_mode"]))
	days := numAny(dc["continuous_days"])
	reward := numAny(mapGet(dc, "reward", "reward_amount"))
	if reward == 0 {
		reward = firstRewardSummary(task["reward_summaries"])
	}

	st := SigninState{
		Found:    true,
		Checked:  checked,
		Status:   status,
		Days:     days,
		Reward:   reward,
		LastDate: strAny(dc["last_checkin_date"]),
	}
	st.Claimable = !checked && (status == 2 || (status == 1 && rewardMode == 2))

	switch {
	case checked:
		st.Message = "今天已签到"
		if days > 0 {
			st.Message += fmt.Sprintf("，连续 %d 天", days)
		}
	case st.Claimable:
		st.Message = "今日可签"
		if reward > 0 {
			st.Message += fmt.Sprintf("（+%d 额度）", reward)
		}
		st.Message += "，请在豆包桌面端点击领取（网页会话直接领取会被服务端风控拦截）"
	default:
		st.Message = fmt.Sprintf("今日暂不可签（状态=%d）", status)
	}
	return st
}

// mapGet 从嵌套 map 取值（第二层）。
func mapGet(m map[string]any, outer, inner string) any {
	sub, ok := m[outer].(map[string]any)
	if !ok {
		return nil
	}
	return sub[inner]
}
