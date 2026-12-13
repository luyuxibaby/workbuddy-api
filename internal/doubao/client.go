// client.go 豆包上游客户端，实现 provider.Upstream。
//
// 凭据形态：浏览器会话 Cookie（无 token、无 refresh 端点）。
// 故 RefreshToken 是空实现，登录态失效由 Classify 判为 ErrSessionDead。
//
// 请求形态：健康账号**不需要 a_bogus 签名**——带着自己的 device_id/fp/web_id
// 与有效会话 cookie，纯 HTTP POST 即可流式拿到回答（dsh-doubao-signin 2026-11 交叉实测）。
// 签名通道（借客户端页面 bdms.js 现场签名）只在风控拦截时才需要，
// 且那条路径需要真实浏览器，本渠道不实现（见 constants.go 的协议说明）。
package doubao

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/idle"
	"workbuddy-api/internal/provider"
)

// Client 上游 HTTP 客户端。Base 可覆盖以便测试。
type Client struct {
	// HTTP 用于**非流式**请求（额度查询 / 签到状态查询）。
	HTTP *http.Client

	// StreamHTTP 用于**对话流**（SSE）。
	//
	// ⚠️ **刻意不设 Client.Timeout**。Go 的 http.Client.Timeout 覆盖整个请求
	// 生命周期（含读 body），对流式响应意味着"长回答必被掐断"——
	// 且**没有终止帧**，客户端表现为"回答到一半停住"（见 AGENTS.md R35）。
	//
	// 流式的正确超时是 ResponseHeaderTimeout（等响应头）+ 流中空闲看门狗
	// （idle.Monitor）。只要上游在持续发数据，就不该被掐断。
	StreamHTTP *http.Client

	// IdleTimeout 聊天 SSE 流中空闲超时（StreamHTTP 无总时长上限，靠本字段兜底
	// 「上游中途卡死」）。<=0 表示禁用（测试用）。
	IdleTimeout time.Duration

	// Base 上游基址（测试可注入）。
	Base string

	// mu 保护 deviceID 的懒初始化（多账号并发首次请求）。
	mu sync.Mutex
	// deviceIDs 每个账号的派生设备标识（uid → device_id/web_id/fp）。
	deviceIDs map[string]*deviceIdentity
}

// deviceIdentity 一个账号的稳定设备身份。
type deviceIdentity struct {
	// DeviceID 设备号（空串表示未派生）。
	DeviceID string
	// WebID 稳定 web_id。
	WebID string
	// TeaUUID 稳定 tea_uuid。
	TeaUUID string
	// FP 风控指纹参数（字面量 "verify_" + device_id）。
	FP string
}

// New 生产默认客户端。
func New() *Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}
	tr := &http.Transport{
		// 自动读取环境变量中的代理配置（HTTP_PROXY / HTTPS_PROXY / NO_PROXY）。
		// 不设时 Go 默认行为就是 ProxyFromEnvironment，但显式 Transport 会覆盖默认值，
		// 故必须在这里补上——否则自建 Transport 的渠道永远不走代理。
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		TLSNextProto:          make(map[string]func(string, *tls.Conn) http.RoundTripper),
		TLSHandshakeTimeout:   10 * time.Second,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: requestTimeout,
	}
	return &Client{
		HTTP: &http.Client{Timeout: requestTimeout, Transport: tr},
		// 流式 client：**共用同一 Transport**（复用连接池），但不设 Client.Timeout。
		StreamHTTP:   &http.Client{Transport: tr},
		IdleTimeout:  streamIdleTimeout,
		Base:         Base,
		deviceIDs:    map[string]*deviceIdentity{},
	}
}

// NewWithBase 测试用：覆盖上游基址。
func NewWithBase(base string) *Client {
	c := New()
	c.Base = base
	return c
}

func (c *Client) base() string {
	if c.Base == "" {
		return Base
	}
	return c.Base
}

// ---------------------------------------------------------------------------
// Cookie 与身份
// ---------------------------------------------------------------------------

// cookieHeader 返回账号的会话 Cookie 头。
//
// 凭据本体存在 Auth.AccessToken 里（这是本仓的通用字段位）——
// 豆包没有 token 概念，用它承载 cookie 串。装载器见 auth.LoadDoubaoDir。
func cookieHeader(a *auth.Auth) string {
	if a == nil {
		return ""
	}
	return strings.TrimSpace(a.AccessTokenValue())
}

// cookieReadiness 评估 Cookie 是否够用。
type cookieReadiness struct {
	OK      bool
	HasCore bool
	Missing []string
}

// checkCookie 评估 Cookie 头是否具备直连条件。
//
// 核心四项（sessionid / sessionid_ss / sid_tt / uid_tt）缺任一 → 未登录；
// 辅助项缺失 → 风险高但可尝试（实测核心齐备时直连仍可成功）。
func checkCookie(cookie string) cookieReadiness {
	have := map[string]bool{}
	for _, part := range strings.Split(cookie, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, _, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		have[strings.TrimSpace(name)] = true
	}
	var missing []string
	for _, n := range CoreCookieNames {
		if !have[n] {
			missing = append(missing, n)
		}
	}
	hasCore := len(missing) == 0
	for _, n := range AuxCookieNames {
		if !have[n] {
			missing = append(missing, n)
		}
	}
	return cookieReadiness{OK: hasCore, HasCore: hasCore, Missing: missing}
}

// CookieReady 报告 Cookie 串是否具备直连条件（核心四项齐备）。
//
// 供登录编排包（internal/login_doubao）做前置校验，避免
// 「只有 sessionid」这类残缺 Cookie 被当成有效凭据保存。
func CookieReady(cookie string) bool {
	return checkCookie(cookie).OK
}

// ExtractCookieValue 从 Cookie 头取单个值。
func ExtractCookieValue(cookie, name string) string {
	for _, part := range strings.Split(cookie, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if ok && strings.TrimSpace(k) == name {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// identity 返回账号的稳定设备身份（按 uid 派生，同账号恒定）。
//
// 派生算法与 dsh-doubao-signin 的 deriveStableWebIds 一致：
// sha256("doubao-dev:" + uid) → 前 8 字节逐位取模拼 18 位 web_id（"76" 开头），
// 次 8 字节取 16 位 tea_uuid。
//
// device_id 为空：豆包健康账号的直连不验 device_id（仅风控严格时需要），
// 故这里不编造一个 —— 编造的 id 反而会触发 710022004。
func (c *Client) identity(a *auth.Auth) *deviceIdentity {
	uid := ""
	if a != nil {
		uid = a.UID
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.deviceIDs == nil {
		c.deviceIDs = map[string]*deviceIdentity{}
	}
	if id, ok := c.deviceIDs[uid]; ok {
		return id
	}
	id := deriveIdentity(uid)
	c.deviceIDs[uid] = id
	return id
}

// deriveIdentity 按 uid 派生稳定设备身份。
func deriveIdentity(uid string) *deviceIdentity {
	sum := sha256.Sum256([]byte("doubao-dev:" + uid))
	webID := "76"
	for _, b := range sum[:8] {
		webID += strconv.Itoa(int(b) % 10)
	}
	tea := make([]byte, 0, 16)
	for _, b := range sum[8:16] {
		tea = append(tea, byte('0'+b%10))
	}
	teaUUID := string(tea)
	return &deviceIdentity{
		WebID:   webID,
		TeaUUID: teaUUID,
		FP:      "",
	}
}

// buildCampaignQuery 构造活动/签到类接口的 query 参数。
//
// ⚠️ 对齐 dsh-doubao-signin 的 buildCampaignQuery（web 分支）。
// 缺这些参数时上游会按错的形态判定登录态 → 回 710012001。
func buildCampaignQuery(id *deviceIdentity) string {
	q := url.Values{}
	for k, v := range campaignCommonParams {
		q.Set(k, v)
	}
	if id != nil {
		q.Set("web_id", id.WebID)
		q.Set("tea_uuid", id.TeaUUID)
	}
	// _t 绕上游缓存。
	q.Set("_t", strconv.FormatInt(timeNowUnixMilli(), 10))
	return q.Encode()
}

// buildQuery 构造对话请求的 query 参数。
//
// 参数集对齐 dsh-doubao-signin 的 buildDirectQuery：
// 设备参数与 UA 必须整体自洽（风控比对「会话属于谁」与「请求自称是谁」）。
func buildQuery(id *deviceIdentity) string {
	q := url.Values{}
	q.Set("aid", ChatAid)
	q.Set("version_code", "20800")
	q.Set("language", "zh")
	q.Set("device_platform", "web")
	q.Set("doubao_device_platform", "web")
	q.Set("real_aid", ChatAid)
	q.Set("pkg_type", "release_version")
	q.Set("pc_version", DefaultPCVersion)
	q.Set("doubao_pc_version", DefaultPCVersion)
	q.Set("samantha_web", "1")
	q.Set("web_platform", "desktop")
	q.Set("use-olympus-account", "1")
	q.Set("web_tab_id", "0")
	q.Set("region", "CN")
	q.Set("sys_region", "CN")
	q.Set("device_id", id.DeviceID)
	q.Set("fp", id.FP)
	q.Set("web_id", id.WebID)
	q.Set("tea_uuid", id.TeaUUID)
	return q.Encode()
}

// ---------------------------------------------------------------------------
// 请求执行
// ---------------------------------------------------------------------------

// do 发一个非流式请求，返回状态码与响应体。
func (c *Client) do(ctx context.Context, method, path, cookie string, headers map[string]string, body []byte) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base()+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("user-agent", UA)
	req.Header.Set("accept", "application/json, text/plain, */*")
	req.Header.Set("origin", Origin)
	req.Header.Set("referer", Referer)
	if cookie != "" {
		req.Header.Set("cookie", cookie)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, nil
}

// ---------------------------------------------------------------------------
// provider.Upstream 实现
// ---------------------------------------------------------------------------

// RefreshToken 空实现：豆包凭据是 Cookie，**无 refresh 端点**。
//
// 返回 nil 表示"无需刷新"。登录态失效时上游回 710012001，
// 由 Classify 判为 ErrSessionDead → 账号冷却 → 用户重新扫码登录。
func (c *Client) RefreshToken(_ *auth.Auth) error { return nil }

// FetchModels 返回静态模型表（豆包无公开模型列表接口，静态表即权威清单）。
func (c *Client) FetchModels(_ *auth.Auth) ([]provider.ModelInfo, error) {
	return StaticModels(), nil
}

// FetchModelPricing 返回静态费率（豆包按套餐积分扣费，无费率 API）。
func (c *Client) FetchModelPricing(_ *auth.Auth) ([]provider.ModelPricing, error) {
	return StaticPricing(), nil
}

// UserResource 返回可用额度余额（豆包「额度」单位，非 token）。
func (c *Client) UserResource(a *auth.Auth) (int64, error) {
	items, err := c.fetchQuotaItems(a)
	if err != nil {
		return 0, err
	}
	usable, _ := provider.Summarize(items)
	return usable, nil
}

// UserResourceDetail 返回额度明细条目。
//
// 豆包额度端点返回窗口额度（套餐积分 / 活动赠送）与分类余额，
// 每条都带到期时间（window_type=4 的月度套餐带 start_time/end_time）。
func (c *Client) UserResourceDetail(a *auth.Auth) (int64, []provider.ResourceItem, error) {
	items, err := c.fetchQuotaItems(a)
	if err != nil {
		return 0, nil, err
	}
	usable, _ := provider.Summarize(items)
	return usable, items, nil
}

// DailyCheckin 豆包**不自动签到**。
//
// 原因（协议层实证）：纯网页会话直接调 checkin 领取端点一律回 710010702
// （服务端防猛点保护），且**会吃掉当天机会**——之后连桌面客户端也签不了。
//
// 故本渠道只做**只读状态查询**（见 CheckinStatusReport），
// 把「今天签了没 / 连续几天 / 值多少」展示给用户，领取动作交给用户
// 在豆包桌面端手动完成。
//
// 返回 nil（不报错）避免调度器把面板打成红色「签到失败」。
func (c *Client) DailyCheckin(_ *auth.Auth) error { return nil }

// CheckinStatusReport 只读查询签到状态。
//
// 这是本渠道签到能力的**全部**——不触碰领取端点。
func (c *Client) CheckinStatusReport(a *auth.Auth) (SigninState, error) {
	cookie := cookieHeader(a)
	if cookie == "" {
		return SigninState{}, &provider.Error{
			Kind: provider.ErrSessionDead, Status: 401, Msg: "豆包账号缺少会话 Cookie",
		}
	}
	body, _ := json.Marshal(map[string]any{"campaign_group_code": CampaignScene})

	// ⚠️ **必须带 query 参数**（对齐 dsh-doubao-signin 的 detailCampaignUrl）：
	// 缺 pc_version / doubao_pc_version / web_id 等时，服务端会按错的形态
	// 判定登录态 → 回 710012001「登录已过期」（**明明 Cookie 是好的**）。
	// 实测 2026-12-13：缺 query 时签到状态查询恒报「登录已过期」。
	query := buildCampaignQuery(c.identity(a))
	status, raw, err := c.do(context.Background(), http.MethodPost,
		EpCampaignDetail+"?"+query, cookie, map[string]string{
			"content-type": "application/json",
			"accept":       "application/json, text/plain, */*",
			"referer":      CampaignReferer,
			"user-agent":   SamanthaUA,
			// CSRF 令牌 + Agw-Js-Conv：活动接口的必备头
			// （对齐 dsh-doubao-signin 的 campaignHeaders）。
			"x-tt-passport-csrf-token": ExtractCookieValue(cookie, "passport_csrf_token"),
			"Agw-Js-Conv":               "str",
		}, body)
	if err != nil {
		return SigninState{}, err
	}

	var env struct {
		Code *int64  `json:"code"`
		Msg  string  `json:"msg"`
		Data any     `json:"data"`
	}
	_ = json.Unmarshal(raw, &env)

	if status == http.StatusUnauthorized || (env.Code != nil && *env.Code == ErrCodeLoginInvalid) {
		return SigninState{}, &provider.Error{
			Kind: provider.ErrSessionDead, Status: 401,
			Msg: "豆包登录已失效（Cookie 过期），请重新扫码登录",
		}
	}
	if status >= 400 {
		return SigninState{}, &provider.Error{
			Kind: Classify(status, string(raw)), Status: status,
			Msg: fmt.Sprintf("豆包签到状态查询 HTTP %d: %s", status, truncate(string(raw), 200)),
		}
	}
	// 业务错误码（HTTP 仍 200）：按 Classify 分类，
	// 让频控/风控也能进账号冷却状态机，而不是一律当客户端错误。
	if env.Code != nil && *env.Code != 0 {
		// code=2 = "campaign not found"：**该账号没有签到活动**。
		// 这不是错误 —— 个人版/免费账号本就没有「每日签到」任务
		// （实测 2026-12-13：usr_type=5 的账号查签到恒回 code=2）。
		// 直白告诉用户「这个账号没活动」，比抛「upstream none」有用得多。
		if *env.Code == 2 {
			return SigninState{}, &provider.Error{
				Kind: provider.ErrClient, Status: status,
				Msg: "该豆包账号没有签到活动（通常是个人版/未开通工作版订阅的账号）",
			}
		}
		return SigninState{}, &provider.Error{
			Kind: Classify(status, string(raw)), Status: status,
			Msg: fmt.Sprintf("豆包签到状态查询返回 code=%d: %s", *env.Code, env.Msg),
		}
	}
	return parseSigninState(env.Data), nil
}

// Classify 按 HTTP 状态码 + body 判定错误类别。
func (c *Client) Classify(status int, body string) provider.ErrKind {
	return Classify(status, body)
}

// Classify 错误分类（独立函数便于测试）。
//
// 豆包的业务错误码藏在响应体的 code / error_code 字段里（HTTP 仍是 200），
// 故必须**同时**看状态码与 body：
//
//   - 710012001 → ErrSessionDead（Cookie 过期，需重新扫码）
//   - 710022002 → ErrSoftRate（频控，换号重试有价值）
//   - 710022004 → ErrWafBlock（风控拦截，账号软冷却）
//   - 710010702 → ErrWafBlock（签到防猛点，账号软冷却）
//   - 710020202 → ErrBadParams（请求体形状错，请求级错误，不罚账号）
//   - 401 → ErrSessionDead
//   - 429 → ErrSoftRate
//   - 5xx → ErrServer
func Classify(status int, body string) provider.ErrKind {
	switch {
	case strings.Contains(body, strconv.Itoa(ErrCodeLoginInvalid)):
		return provider.ErrSessionDead
	case strings.Contains(body, strconv.Itoa(ErrCodeRiskBlocked)):
		return provider.ErrWafBlock
	case strings.Contains(body, strconv.Itoa(ErrCodeCheckinRiskBlocked)):
		return provider.ErrWafBlock
	case strings.Contains(body, strconv.Itoa(ErrCodeRateLimited)):
		return provider.ErrSoftRate
	case strings.Contains(body, strconv.Itoa(ErrCodeInvalidParam)):
		return provider.ErrBadParams
	}
	switch {
	case status == http.StatusUnauthorized:
		return provider.ErrSessionDead
	case status == http.StatusTooManyRequests:
		return provider.ErrSoftRate
	case status == http.StatusForbidden:
		return provider.ErrWafBlock
	case status >= 500:
		return provider.ErrServer
	case status >= 400:
		return provider.ErrClient
	default:
		return provider.ErrNone
	}
}

// ---------------------------------------------------------------------------
// 辅助
// ---------------------------------------------------------------------------

// envelopeCode 提取上游响应信封里的业务错误码。
//
// 豆包把业务错误藏在响应体的 code / error_code 字段里，**HTTP 仍是 200**。
// 故只看 HTTP 状态码会把「登录已失效」误当成「额度为 0」——
// 账号不会进冷却、面板显示 0 积分，用户完全看不出发生了什么。
//
// 返回 (code, ok)：ok=false 表示响应体没有业务码字段（正常成功响应）。
func envelopeCode(raw []byte) (int64, bool) {
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		return 0, false
	}
	for _, key := range []string{"code", "error_code", "err_no"} {
		v, ok := env[key]
		if !ok {
			continue
		}
		switch t := v.(type) {
		case float64:
			return int64(t), true
		case string:
			if n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64); err == nil {
				return n, true
			}
		}
	}
	return 0, false
}

// envelopeError 把业务错误码转成 provider.Error（供各端点统一处理）。
//
// code==0 或没有业务码 → 返回 nil（不是错误）。
func envelopeError(raw []byte, status int) error {
	code, ok := envelopeCode(raw)
	if !ok || code == 0 {
		return nil
	}
	kind := Classify(status, string(raw))
	return &provider.Error{
		Kind:   kind,
		Status: status,
		Msg:    fmt.Sprintf("豆包上游返回业务错误码 %d: %s", code, truncate(string(raw), 200)),
	}
}

// truncate 字符串截断（rune 安全）。
func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n])
}

// errNoCredential 凭据缺失。
var errNoCredential = errors.New("doubao: 缺少会话 Cookie")

// ensureCredential 检查凭据可用性，返回 Cookie 头。
func ensureCredential(a *auth.Auth) (string, error) {
	cookie := cookieHeader(a)
	if cookie == "" {
		return "", errNoCredential
	}
	return cookie, nil
}

// idleMonitor 给流式响应体套空闲看门狗。
func (c *Client) idleMonitor(rc io.ReadCloser, cancel context.CancelFunc) io.ReadCloser {
	return idle.Monitor(rc, c.IdleTimeout, cancel)
}
