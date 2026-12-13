// checkin_browser.go 豆包签到「无头隐身浏览器 + 官方 bdms.js 真签名」通道。
//
// # 为什么必须走真实浏览器（而不是裸 HTTP 调签到端点）
//
// 豆包的签到端点 `POST /alice/ug/campaign/landing/checkin` 有**服务端防猛点保护**：
// 裸 HTTP 直调一律回 710010702（ErrCodeCheckinRiskBlocked），而且
// **会吃掉当天的签到机会**——之后连豆包桌面客户端也签不了（不可回滚）。
//
// DSH（dsh-doubao-signin）打穿这条路的关键不是"换个签名算法"，而是：
// **让官方页面自己的 bdms.js 现场签名**，再由我们做真实 CDP 点击。
// 即：请求的 a_bogus / msToken 是豆包官方 SDK 生成的，
// 我们只是"像真人一样点那个按钮"。
//
// # 三条硬约束（错了必被风控拦）
//
//  1. **禁止 Runtime.enable** —— 会让 CDP 控制台对象可序列化，
//     bdms 的 t.debugger 检测位标红。
//  2. **零页面 JS 注入 / 零 XHR Monkey-Patch** —— bdms 的 t.hook 检测位。
//     故签到响应体只能用协议层 Network.getResponseBody 取。
//  3. **UA 与 Client Hints 必须自洽** —— bdms 的 t.consistent 检测位；
//     且 UA 必须带 `SamanthaDoubao/` 前缀（活动页前端有正则门禁）。
//
// 另外：持久化 profile（不每次新建临时目录）—— bdms 的 t.incognito 检测位；
// 复用 profile 也让浏览器特征"预热"，比冷启动更容易过风控。
//
// # 与「只读查询」的分工
//
//	CheckinStatusReport（quota.go）：裸 HTTP 只读查状态，**不碰领取端点**。
//	BrowserCheckin（本文件）：真签名 + 真实点击，**执行领取**。
//
// 两者共存：前者是日常展示（面板/胶囊），后者是用户显式触发的领取动作。
package doubao

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/cdp"
)

// 签到相关常量（对齐 dsh-doubao-signin 的实测值）。
const (
	// EpCheckin 签到领取端点（**只在浏览器里由官方页面调用**）。
	EpCheckin = "/alice/ug/campaign/landing/checkin"

	// CampaignPage 活动页（签到卡片所在页面）。
	CampaignPage = "https://www.doubao.com/pc/agent-explore?enter_method=fixed_entry"

	// MaxRiskAttemptsPerDay 单账号每日风控触发上限。
	// 超过就不再重试 —— 反复点只会让风控窗口越拉越长。
	MaxRiskAttemptsPerDay = 2

	// CheckinBrowserTimeout 整个签到流程的上限。
	CheckinBrowserTimeout = 60 * time.Second
)

// CheckinOutcome 签到结果。
type CheckinOutcome struct {
	// OK 是否成功（已签到也算成功）。
	OK bool
	// State 结果状态：signed / already / risk_blocked / unlogged / no_task /
	// not_ready / client_only / region_ban / no_browser / error。
	State string
	// Message 人类可读说明。
	Message string
	// Reward 本次获得的额度（signed 时有效）。
	Reward int64
	// Days 连续签到天数。
	Days int64
	// Code 上游业务错误码（风控拦截时为 710010702）。
	Code int64
	// RiskAttemptsToday 今日已触发的风控次数。
	RiskAttemptsToday int
}

// CheckinOptions 签到选项。
type CheckinOptions struct {
	// ProfileDir 持久化浏览器 profile 目录；空则按账号自动派生。
	ProfileDir string
	// StateDir 风控计数等状态文件目录；空则不持久化风控计数。
	StateDir string
	// BrowserPath 浏览器可执行文件路径；空则自动探测。
	BrowserPath string
	// Timeout 整体超时。
	Timeout time.Duration
	// Force 忽略当日风控计数强制重试（仍受服务端保护约束）。
	Force bool
}

// BrowserCheckin 用无头隐身浏览器 + 官方 bdms.js 真签名完成签到。
//
// 流程（对齐 dsh-doubao-signin 的 browserCheckinViaHeadless）：
//
//  1. 只读预检：已签 / 无任务 / 暂不可签 → 直接返回，不启动浏览器（省资源）。
//  2. 查当日风控计数，超上限则跳过。
//  3. 启动隐身无头浏览器（持久化 profile + 反自动化参数）。
//  4. UA 覆盖为 `...SamanthaDoubao/<ver>`，且 Client Hints 与真实浏览器版本自洽。
//  5. 同步**鉴权类** Cookie 到浏览器（跳过易失反爬 Cookie，
//     保留 profile 里由官方 SDK 维护的活体 msToken / ttwid / s_v_web_id）。
//  6. 打开活动页，等签到卡片出现（期间产生鼠标轨迹预热 bdms 行为特征）。
//  7. 平滑鼠标轨迹移动到按钮 → 真实点击。
//  8. 用协议层捕获的签到响应体判定成败（成功 / 已签 / 风控 / 登录失效）。
//  9. 响应体缺失时二次读 detail 复核。
func (c *Client) BrowserCheckin(a *auth.Auth, opts CheckinOptions) CheckinOutcome {
	cookie := cookieHeader(a)
	if cookie == "" {
		return CheckinOutcome{State: "no_cookie", Message: "豆包账号缺少会话 Cookie，请先扫码登录。"}
	}
	ready := checkCookie(cookie)
	if !ready.HasCore {
		return CheckinOutcome{
			State:  "no_cookie",
			Message: fmt.Sprintf("豆包会话 Cookie 缺核心字段（%s），请重新扫码登录",
				strings.Join(missingCore(ready.Missing), ", ")),
		}
	}

	uid := ExtractCookieValue(cookie, "uid_tt")
	if uid == "" {
		uid = ExtractCookieValue(cookie, "uid_tt_ss")
	}
	acctKey := uid
	if acctKey == "" {
		acctKey = "default"
	}

	// ── 1. 只读预检（不启动浏览器）──
	before, preErr := c.CheckinStatusReport(a)
	if preErr == nil {
		switch {
		case before.Checked:
			return CheckinOutcome{
				OK: true, State: "already", Days: before.Days, Reward: before.Reward,
				Message: fmt.Sprintf("今天已签到（连续 %d 天%s）。", before.Days, rewardSuffix(before.Reward)),
			}
		case !before.Found:
			return CheckinOutcome{
				State:  "no_task",
				Message: "当前账号没有每日签到任务（可能是工作版/企业账号），已跳过。",
			}
		case !before.Claimable:
			return CheckinOutcome{
				State:  "not_ready",
				Message: fmt.Sprintf("今日暂不可签到（状态=%d），已跳过以免误触限流。", before.Status),
			}
		}
	}

	// ── 2. 当日风控计数 ──
	riskPath := checkinRiskStatePath(opts.StateDir, acctKey)
	prior := readRiskAttempts(riskPath)
	if !opts.Force && prior >= MaxRiskAttemptsPerDay {
		return CheckinOutcome{
			State: "risk_blocked", Code: ErrCodeCheckinRiskBlocked,
			RiskAttemptsToday: prior,
			Message: fmt.Sprintf(
				"今日已触发 %d 次签到风控保护，已自动跳过（避免反复重试加重风控）。"+
					"建议明天再试，或在豆包桌面端手动领取。", prior),
		}
	}

	// ── 3. 启动隐身浏览器 ──
	exe := opts.BrowserPath
	if exe == "" {
		var err error
		exe, err = cdp.FindBrowser()
		if err != nil {
			return CheckinOutcome{State: "no_browser", Message: "本机未找到 Chrome 或 Edge，无法启动无头浏览器签到。" +
				"（可在设置里手动指定浏览器路径）"}
		}
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = CheckinBrowserTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	profile := opts.ProfileDir
	if profile == "" {
		profile = checkinProfileDir(opts.StateDir, acctKey)
	}
	if err := os.MkdirAll(profile, 0o755); err != nil {
		return CheckinOutcome{State: "error", Message: "创建浏览器 profile 目录失败: " + err.Error()}
	}

	browser, err := cdp.Launch(ctx, cdp.Options{
		ExePath:     exe,
		ProfileDir:  profile,
		StartURL:    "about:blank",
		Stealth:     true,
		Headless:    true,
		KeepProfile: true, // 持久 profile：bdms 的 t.incognito 检测位
	})
	if err != nil {
		return CheckinOutcome{State: "error", Message: "启动无头浏览器失败: " + err.Error()}
	}
	defer func() { _ = browser.Close() }()

	page, err := browser.OpenPage(ctx, "")
	if err != nil {
		return CheckinOutcome{State: "error", Message: "连接浏览器调试端口失败: " + err.Error()}
	}
	defer page.Close()

	// ── 4. UA 覆盖（与真实浏览器版本自洽）──
	rawUA, _ := page.BrowserVersion()
	if err := page.SetUserAgent(buildSamanthaUA(rawUA, DefaultPCVersion), matchedClientHints(rawUA)); err != nil {
		// UA 覆盖失败不致命（bdms 仍能跑），但值得记一笔。
		fmt.Printf("doubao: UA 覆盖失败（继续尝试）: %v\n", err)
	}

	// ── 5. 同步鉴权类 Cookie ──
	// 只同步登录态 Cookie，**不**覆盖 profile 里由官方 SDK 维护的活体
	// msToken / ttwid / s_v_web_id —— 那些是反爬签名的关键材料，
	// 用旧快照覆盖反而会让请求更容易被拦。
	for name, value := range filterAuthCookies(cookie) {
		_ = page.SetCookie(name, value, ".doubao.com", "/")
	}

	// ── 6. 打开活动页并等签到卡片 ──
	watcher := page.Watch(EpCheckin)
	if err := page.Navigate(CampaignPage, 20*time.Second); err != nil {
		return CheckinOutcome{State: "error", Message: "打开活动页失败: " + err.Error()}
	}

	card, ok := c.waitSigninCard(ctx, page)
	if !ok {
		switch card.State {
		case "region_ban":
			return CheckinOutcome{State: "region_ban",
				Message: "无头浏览器被豆包地区限制拦截（请关闭全局海外代理后重试）。"}
		case "client_only":
			return CheckinOutcome{State: "client_only",
				Message: "活动页提示仅支持在豆包电脑版参与。"}
		case "login_wall":
			return CheckinOutcome{State: "unlogged",
				Message: "豆包登录已过期（Cookie 失效），请重新扫码登录。"}
		}
		return CheckinOutcome{State: "error", Message: "无头浏览器等待活动页签到卡片超时。"}
	}
	if !card.CanSign {
		if card.Rewarded {
			return CheckinOutcome{OK: true, State: "already",
				Message: "今天已签到（无头浏览器页面已确认）。"}
		}
		return CheckinOutcome{State: "not_ready", Message: "无头浏览器页面未出现可点击的签到按钮。"}
	}

	// ── 7. 平滑轨迹 + 真实点击 ──
	// 等 bdms / webmssdk / UserLaunchCore 完全稳态再动，否则签名还没准备好。
	time.Sleep(600 * time.Millisecond)
	_ = page.MouseMove(260, 195)
	time.Sleep(300 * time.Millisecond)
	for _, pt := range cdp.HumanMouseTrail(260, 195, card.X, card.Y, 8) {
		_ = page.MouseMove(pt[0], pt[1])
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(120 * time.Millisecond)
	if err := page.MouseClick(card.X, card.Y); err != nil {
		return CheckinOutcome{State: "error", Message: "点击签到按钮失败: " + err.Error()}
	}

	// ── 8. 用协议层捕获的响应体判定成败 ──
	status, body, got := watcher.WaitResponse(EpCheckin, 12*time.Second)
	if got && strings.TrimSpace(body) != "" {
		var resp struct {
			Code *int64 `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				CheckedIn      bool  `json:"checked_in"`
				Idempotent     bool  `json:"idempotent"`
				RewardAmount   int64 `json:"reward_amount"`
				ContinuousDays int64 `json:"continuous_days"`
			} `json:"data"`
		}
		_ = json.Unmarshal([]byte(body), &resp)
		code := int64(0)
		if resp.Code != nil {
			code = *resp.Code
		}
		switch {
		case code == ErrCodeCheckinRiskBlocked:
			attempts := recordRiskAttempt(riskPath)
			return CheckinOutcome{
				State: "risk_blocked", Code: code, RiskAttemptsToday: attempts,
				Message: fmt.Sprintf(
					"豆包服务端拦截了本次签到（风控保护），今日已触发 %d 次。"+
						"请稍后再试或在豆包桌面端手动领取。", attempts),
			}
		case code == ErrCodeLoginInvalid:
			return CheckinOutcome{State: "unlogged", Code: code,
				Message: "豆包登录已过期（Cookie 失效），请重新扫码登录。"}
		case code == 0 && (resp.Data.CheckedIn || resp.Data.Idempotent):
			amt := resp.Data.RewardAmount
			if amt == 0 {
				amt = before.Reward
			}
			days := resp.Data.ContinuousDays
			if days == 0 {
				days = before.Days + 1
			}
			if resp.Data.Idempotent {
				return CheckinOutcome{OK: true, State: "already", Days: days, Reward: amt,
					Message: "今天已签到（无头隐身浏览器已确认）。"}
			}
			return CheckinOutcome{OK: true, State: "signed", Reward: amt, Days: days,
				Message: fmt.Sprintf("签到成功 +%d 额度%s（免豆包桌面客户端完成）。",
					amt, daysSuffix(days))}
		}
	}

	// ── 9. 响应体缺失 → 二次读 detail 复核 ──
	if after, err := c.CheckinStatusReport(a); err == nil && after.Checked {
		return CheckinOutcome{OK: true, State: "signed", Reward: after.Reward, Days: after.Days,
			Message: fmt.Sprintf("签到成功（复核确认）+%d 额度%s。", after.Reward, daysSuffix(after.Days))}
	}

	return CheckinOutcome{
		State:   "error",
		Message: fmt.Sprintf("签到请求已发出但未拿到明确结果（HTTP %d）", status),
	}
}

// signinCard 活动页签到卡片的探测结果。
type signinCard struct {
	// State 探测状态：ready / region_ban / client_only / login_wall / timeout。
	State string
	// CanSign 是否有可点击的签到按钮。
	CanSign bool
	// Rewarded 是否已显示已领取。
	Rewarded bool
	// X / Y 按钮中心坐标。
	X, Y float64
}

// waitSigninCard 轮询等待活动页签到卡片出现。
//
// 期间持续派发鼠标移动 —— bdms.js 采集 moveList / ubcode 行为特征，
// 页面加载期就产生自然指针轨迹，比加载完再补更自然。
func (c *Client) waitSigninCard(ctx context.Context, page *cdp.Page) (signinCard, bool) {
	deadline := time.Now().Add(35 * time.Second)
	step := 0
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return signinCard{State: "timeout"}, false
		default:
		}
		time.Sleep(700 * time.Millisecond)
		step++
		_ = page.MouseMove(float64(220+(step*47)%480), float64(170+(step*31)%300))

		raw, err := page.Evaluate(signinCardScript, 10*time.Second)
		if err != nil {
			continue
		}
		var parsed struct {
			Ready      bool    `json:"ready"`
			CanSign    bool    `json:"canSign"`
			Rewarded   bool    `json:"rewarded"`
			X          float64 `json:"x"`
			Y          float64 `json:"y"`
			RegionBan  bool    `json:"regionBan"`
			ClientOnly bool    `json:"clientOnly"`
			LoginWall  bool    `json:"loginWall"`
		}
		if json.Unmarshal([]byte(raw), &parsed) != nil {
			continue
		}
		switch {
		case parsed.RegionBan:
			return signinCard{State: "region_ban"}, false
		case parsed.ClientOnly:
			return signinCard{State: "client_only"}, false
		case parsed.LoginWall:
			return signinCard{State: "login_wall"}, false
		case parsed.Ready:
			return signinCard{
				State: "ready", CanSign: parsed.CanSign, Rewarded: parsed.Rewarded,
				X: parsed.X, Y: parsed.Y,
			}, true
		}
	}
	return signinCard{State: "timeout"}, false
}

// signinCardScript 在页面里探测签到卡片（**只读**，不改写页面行为）。
//
// ⚠️ 严禁在此注入 hook / 改写 fetch —— bdms 的 t.hook 检测位会标红。
const signinCardScript = `(() => {
  const text = (document.body?.innerText || '').trim();
  const card = document.querySelector('[data-reward-code="daily_signin"]');
  if (!card) {
    return JSON.stringify({
      ready: false,
      clientOnly: text.includes('仅支持在豆包电脑版参与'),
      regionBan: location.pathname.includes('region-ban'),
      loginWall: location.search.includes('loginSuccessBackUrl')
        || (Boolean(document.querySelector('[class*="login"], [class*="qrcode"]')) && text.length > 0),
    });
  }
  const btns = [...card.querySelectorAll('button, [role="button"]')];
  const signBtn = btns.find(b => /签到|领取/.test(b.innerText || '')
    && !b.disabled && b.getAttribute('aria-disabled') !== 'true');
  const rewarded = Boolean(card.querySelector('[class*="rewarded"]'))
    || (!signBtn && /每日签到/.test(card.innerText || ''));
  if (signBtn) {
    signBtn.scrollIntoView({ block: 'center', inline: 'center' });
    const r = signBtn.getBoundingClientRect();
    return JSON.stringify({
      ready: true, canSign: true, rewarded: false,
      x: r.left + r.width / 2, y: r.top + r.height / 2,
      label: signBtn.innerText.trim(),
    });
  }
  return JSON.stringify({ ready: true, canSign: false, rewarded });
})()`

// ---------------------------------------------------------------------------
// UA 与 Client Hints
// ---------------------------------------------------------------------------

// chromeVerRe 从 UA 里抠出 Chrome 完整版本号。
var chromeVerRe = regexp.MustCompile(`(?:Headless)?Chrome/([\d.]+)`)

// buildSamanthaUA 构造 SamanthaDoubao UA。
//
// 关键：Chrome 版本号必须用**浏览器真实版本**，不能写死 ——
// bdms 的 t.consistent 检测位会比对 UA 与 Client Hints 的版本是否一致，
// 写死一个与实际不符的版本号反而更容易被识别。
func buildSamanthaUA(rawBrowserUA, clientVersion string) string {
	ver := "131.0.0.0"
	if m := chromeVerRe.FindStringSubmatch(rawBrowserUA); len(m) == 2 && m[1] != "" {
		ver = m[1]
	}
	cv := strings.TrimSpace(clientVersion)
	if cv == "" {
		cv = DefaultPCVersion
	}
	return fmt.Sprintf(
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "+
			"(KHTML, like Gecko) Chrome/%s Safari/537.36 SamanthaDoubao/%s", ver, cv)
}

// matchedClientHints 构造与真实浏览器版本自洽的 Client Hints。
//
// brands / fullVersionList 的版本号必须与 UA 里的一致 —— 否则 t.consistent 标红。
func matchedClientHints(rawBrowserUA string) map[string]any {
	ver := "131.0.0.0"
	if m := chromeVerRe.FindStringSubmatch(rawBrowserUA); len(m) == 2 && m[1] != "" {
		ver = m[1]
	}
	major := ver
	if i := strings.Index(ver, "."); i > 0 {
		major = ver[:i]
	}
	return map[string]any{
		"brands": []any{
			map[string]any{"brand": "Not(A:Brand", "version": "99"},
			map[string]any{"brand": "Chromium", "version": major},
			map[string]any{"brand": "Google Chrome", "version": major},
		},
		"fullVersionList": []any{
			map[string]any{"brand": "Not(A:Brand", "version": "99.0.0.0"},
			map[string]any{"brand": "Chromium", "version": ver},
			map[string]any{"brand": "Google Chrome", "version": ver},
		},
		"fullVersion":    ver,
		"platform":       "Windows",
		"platformVersion": "15.0.0",
		"architecture":   "x86",
		"model":          "",
		"mobile":         false,
		"bitness":        "64",
		"wow64":          false,
	}
}

// ---------------------------------------------------------------------------
// Cookie 筛选
// ---------------------------------------------------------------------------

// authCookieAllowlist 允许同步到浏览器 profile 的鉴权类 Cookie。
//
// **不含** msToken / ttwid / s_v_web_id —— 这些是官方 SDK 维护的活体
// 反爬签名材料，用旧快照覆盖会让签名更容易失效。
var authCookieAllowlist = map[string]bool{
	"sessionid":                true,
	"sessionid_ss":             true,
	"sid_tt":                   true,
	"sid_guard":                true,
	"uid_tt":                   true,
	"uid_tt_ss":                true,
	"odin_tt":                  true,
	"passport_csrf_token":      true,
	"passport_csrf_token_default": true,
	"passport_auth_status":     true,
	"passport_auth_status_ss":  true,
	"store-region":             true,
	"store-region-src":         true,
	"sid_ucp_v1":               true,
	"ssid_ucp_v1":              true,
}

// filterAuthCookies 筛出需要同步到浏览器的鉴权类 Cookie。
func filterAuthCookies(cookieHeader string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(cookieHeader, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		value = strings.TrimSpace(value)
		if name == "" || value == "" {
			continue
		}
		if authCookieAllowlist[name] {
			out[name] = value
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// 风控计数与路径
// ---------------------------------------------------------------------------

// safeFileSegment 把账号标识转成安全的文件/目录名片段。
//
// 只保留字母数字与 - _，其余替换为 _（防止路径穿越）。
func safeFileSegment(s string) string {
	var sb strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			sb.WriteRune(r)
		default:
			sb.WriteByte('_')
		}
	}
	out := sb.String()
	if out == "" {
		out = "default"
	}
	return out
}

// checkinProfileDir 派生某账号的持久化浏览器 profile 目录。
//
// 每账号一个独立目录：避免多账号共用 profile 时 Cookie 互相覆盖
// （登录态串号会导致签到落到别的账号上）。
func checkinProfileDir(stateDir, acctKey string) string {
	root := stateDir
	if root == "" {
		root = filepath.Join(".", "data")
	}
	safe := safeFileSegment(acctKey)
	if safe == "" {
		safe = "default"
	}
	return filepath.Join(root, "doubao-browser", safe)
}

// checkinRiskStatePath 派生某账号的风控计数文件路径。
func checkinRiskStatePath(stateDir, acctKey string) string {
	if stateDir == "" {
		return ""
	}
	safe := safeFileSegment(acctKey)
	if safe == "" {
		safe = "default"
	}
	return filepath.Join(stateDir, "doubao-checkin-risk", safe+".json")
}

// riskState 风控计数状态。
type riskState struct {
	// Attempts 今日已触发的风控次数。
	Attempts int `json:"attempts"`
	// Date 计数归属日期（UTC+8 墙钟）。
	Date string `json:"date"`
}

// readRiskAttempts 读当日风控触发次数（非当天则视为 0）。
func readRiskAttempts(path string) int {
	if path == "" {
		return 0
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var st riskState
	if json.Unmarshal(raw, &st) != nil {
		return 0
	}
	if st.Date != todayUTC8() {
		return 0
	}
	return st.Attempts
}

// recordRiskAttempt 记录一次风控触发，返回累计次数。
func recordRiskAttempt(path string) int {
	if path == "" {
		return 1
	}
	n := readRiskAttempts(path) + 1
	st := riskState{Attempts: n, Date: todayUTC8()}
	if raw, err := json.MarshalIndent(st, "", "  "); err == nil {
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		_ = os.WriteFile(path, raw, 0o600)
	}
	return n
}

// todayUTC8 今天的 UTC+8 日期（豆包所有日期口径都是 UTC+8 墙钟）。
func todayUTC8() string { return time.Now().In(utc8).Format("2006-01-02") }

// rewardSuffix 额度的可读后缀。
func rewardSuffix(reward int64) string {
	if reward <= 0 {
		return ""
	}
	return fmt.Sprintf("，+%d 额度", reward)
}

// daysSuffix 连续天数的可读后缀。
func daysSuffix(days int64) string {
	if days <= 0 {
		return ""
	}
	return fmt.Sprintf("，连续 %d 天", days)
}
