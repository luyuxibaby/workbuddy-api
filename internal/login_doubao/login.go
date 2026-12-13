// Package logindoubao 豆包（Doubao / www.doubao.com）登录编排。
//
// 豆包没有可编程的登录接口：没有 OAuth、没有 refresh 端点、也没有公开的 token。
// 唯一凭据是**浏览器会话 Cookie**，核心是 sessionid / sessionid_ss / sid_tt / uid_tt。
//
// 与智谱清言（internal/login_glm）同构，故沿用它的两条路径：
//
//	自动路径：拉起独立 profile 的 Edge/Chrome → 用户扫码登录 → CDP 轮询 Cookie
//	          → 验证凭据有效 → 落盘 auths/doubao-<uid>.json
//	手工路径：用户粘贴整条 Cookie 串（从 DevTools 里复制），验证后落盘
//
// 为什么用「凭据验证通过」而非「Cookie 出现」作为完成判据：
//   doubao.com 对新访客同样会下发 sessionid（游客会话），见到 Cookie 就收工
//   会抓到不可用的游客凭据。只有当该Cookie 能通过上游额度接口校验、
//   才说明是真实登录账号。
//
// 关于签到：豆包签到领取端点有服务端防猛点保护（710010702），纯网页会话直接
// 领取会「吃掉当天机会」——之后连桌面客户端也签不了。故本包**只做只读状态查询**，
// 领取动作交由用户在豆包桌面端手动完成（见 internal/doubao/quota.go）。
package logindoubao

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/doubao"
)

// LoginURL 用户需要在浏览器里打开的地址。
const LoginURL = "https://www.doubao.com/chat/"

// Result 登录成功后的账号信息。
type Result struct {
	// Cookie 是完整的 Cookie 串（name=value; name=value）。
	Cookie string
	// UID 是账号标识（从 Cookie 的 uid_tt 派生），用于文件名与账号展示。
	UID string
	// Nickname 是昵称（若能取到）。
	Nickname string
}

// Validate 用 Cookie 串验证凭据是否有效，并取回账号信息。
//
// 判据是「能通过上游只读接口拿到额度数据」——这既验证了 Cookie 有效，
// 又能把游客会话与真实账号区分开。
func Validate(cookie string) (Result, error) {
	cookie = strings.TrimSpace(cookie)
	if cookie == "" {
		return Result{}, fmt.Errorf("Cookie 不能为空")
	}
	// 前置检查只做**最宽松**的一项：至少要有 sessionid。
	// 四项核心是否齐备由上游判定（CookieReady 会把辅助项缺失也报出来，
	// 但辅助项缺失时直连仍可能成功——实测核心齐备即可）。
	// 这里刻意不用 CookieReady 做硬门槛：自动登录路径捕获到的 Cookie
	// 可能只在部分域下种下，硬门槛会把「等 Cookie 补齐」的窗口提前判死。
	if doubao.ExtractCookieValue(cookie, "sessionid") == "" {
		return Result{}, fmt.Errorf("Cookie 缺少 sessionid（至少需要 %s 之一）", strings.Join(doubao.CoreCookieNames, " / "))
	}

	uid := doubao.ExtractCookieValue(cookie, "uid_tt")
	if uid == "" {
		uid = doubao.ExtractCookieValue(cookie, "sessionid")
	}
	if uid == "" {
		return Result{}, fmt.Errorf("无法从 Cookie 中识别账号 ID")
	}

	// **权威判据**：走一次上游只读额度查询。
	// 能拿到数据 = 真实登录账号；被上游判登录失效 = 游客/过期 Cookie。
	a := &auth.Auth{Kind: "doubao", AccessToken: cookie, UID: uid}
	c := doubao.New()
	if _, _, err := c.UserResourceDetail(a); err != nil {
		return Result{}, fmt.Errorf("凭据验证失败：%w", err)
	}

	return Result{Cookie: cookie, UID: uid}, nil
}

// SaveAuth 以嵌套形原子写 auth 文件（与 internal/auth.Parse 读取格式一致），
// 文件名前缀 doubao- 以便 LoadDoubaoDir 识别。
//
// Cookie 串存放在 auth.accessToken 字段（通用凭据位），并经 EncryptSecret 加密，
// 与其它渠道的密钥处理保持一致。
func SaveAuth(authDir string, r Result) (string, error) {
	if r.UID == "" {
		return "", fmt.Errorf("missing uid in result")
	}
	doc := map[string]any{
		"auth": map[string]any{
			"accessToken": auth.EncryptSecret(r.Cookie),
			"domain":      "doubao.com",
			// expiresAt=0：豆包凭据无有效期概念，过期只表现为上游 710012001。
			// 写 0 会让 NeedsRefresh 恒为真，故这里给一个远期哨兵值，
			// 让调度器不会反复尝试「刷新」（本渠道 RefreshToken 是空实现）。
			"expiresAt": time.Now().Add(365 * 24 * time.Hour).Unix(),
		},
		"account": map[string]any{
			"uid":      r.UID,
			"nickname": r.Nickname,
		},
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		return "", err
	}
	fp := filepath.Join(authDir, "doubao-"+sanitizeUID(r.UID)+".json")
	// 覆盖前先备份旧凭据（对齐 auths/ 下其它渠道的 .bak 约定）。
	//
	// 豆包凭据只能靠扫码获取，重扫成本高；万一覆盖写坏了还能从 .bak 找回。
	// ⚠️ 加载器的 `doubao-*.json` glob **不匹配** .json.bak，
	// 故备份文件不会被误当成有效凭据加载。
	if old, err := os.ReadFile(fp); err == nil && len(old) > 0 {
		_ = os.WriteFile(fp+".bak", old, 0o600)
	}
	tmp := fp + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, fp); err != nil {
		return "", err
	}
	return fp, nil
}

// sanitizeUID 把 uid 里不适合做文件名的字符替换掉（uid 通常已是安全字符）。
func sanitizeUID(uid string) string {
	var sb strings.Builder
	for _, r := range uid {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			sb.WriteRune(r)
		default:
			sb.WriteByte('_')
		}
	}
	s := sb.String()
	if s == "" {
		s = fmt.Sprintf("%d", time.Now().Unix())
	}
	return s
}

// ValidateAndSave 手工路径：验证用户粘贴的 Cookie 串并落盘。
func ValidateAndSave(authDir, cookie string) (Result, error) {
	r, err := Validate(cookie)
	if err != nil {
		return Result{}, err
	}
	if _, err := SaveAuth(authDir, r); err != nil {
		return Result{}, err
	}
	return r, nil
}
