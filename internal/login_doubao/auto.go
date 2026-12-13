// auto.go 豆包「自动获取登录态」流程（CDP 拉起浏览器 + 扫码登录）。
//
// 流程：
//
//	① 拉起一个**独立 profile** 的 Edge/Chrome（带 CDP 调试端口）
//	② 浏览器打开 www.doubao.com/chat/，用户在真实浏览器里正常登录（扫码）
//	③ workbuddy-api 经 CDP 轮询 Cookie，一旦出现核心会话字段即捕获
//	④ 验证凭据有效（能过上游只读接口）→ 落盘 → 关闭浏览器、清理临时 profile
//
// 为什么用独立 profile：
//   - 日常 profile 被浏览器独占锁（实测读不到 Cookie 库），且会污染用户登录态；
//   - 独立 profile 天然隔离，**多账号逐个添加互不干扰**。
//
// 为什么完成判据是「凭据验证通过」而非「Cookie 出现」：
//   doubao.com 对新访客也会下发 sessionid（游客会话）。见到 Cookie 就收工
//   会抓到游客凭据，后续所有请求都会被上游判为登录失效。
package logindoubao

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"workbuddy-api/internal/cdp"
	"workbuddy-api/internal/doubao"
)

// CookieDomain 匹配用域名片段。
const CookieDomain = "doubao.com"

// LoginTimeout 等待用户完成登录的最长时间。
const LoginTimeout = 10 * time.Minute

// AutoSession 一次自动登录会话。
type AutoSession struct {
	browser *cdp.Browser
	cancel  context.CancelFunc
	mu      sync.Mutex
	status  string // pending / success / failed / cancelled
	err     error
	result  Result

	// captured 已捕获到的 Cookie 字段名（供前端实时展示扫码进度）。
	captured []string
	// missingCore 尚缺的核心字段名。
	missingCore []string
	// startedAt 会话开始时刻（前端据此显示已等待时长）。
	startedAt time.Time
}

// Progress 返回登录进度（已捕获字段 / 尚缺核心字段 / 已等待秒数）。
//
// 为什么需要：登录要等用户扫码，**最长 10 分钟**。
// 只显示「请扫码」时用户无从判断是「还没扫」「扫了没生效」还是「已成功但前端没刷新」，
// 只能干等到超时。有了缺字段清单，用户一眼就能看出卡在哪。
func (s *AutoSession) Progress() (captured, missing []string, waited int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.captured...),
		append([]string(nil), s.missingCore...),
		int(time.Since(s.startedAt).Seconds())
}

// Status 当前状态。
func (s *AutoSession) Status() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status, s.err
}

// Result 成功时返回的账号信息。
func (s *AutoSession) Result() (Result, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status == "success" {
		return s.result, true
	}
	return Result{}, false
}

// setStatus 内部状态更新。
func (s *AutoSession) setStatus(status string, err error) {
	s.mu.Lock()
	s.status = status
	s.err = err
	s.mu.Unlock()
}

// AutoLogin 拉起浏览器并在后台等待登录完成。
//
// 返回的 AutoSession 立即可用（状态 pending）；调用方轮询 Status() 或 Result()。
// 登录成功后**自动落盘并关闭浏览器**。
//
// authDir 为凭证目录；onSaved 在落盘成功后回调（用于触发账号池重载），可为 nil。
func AutoLogin(authDir string, onSaved func(Result)) (*AutoSession, error) {
	ctx, cancel := context.WithTimeout(context.Background(), LoginTimeout+2*time.Minute)

	browser, err := cdp.Launch(ctx, cdp.Options{StartURL: LoginURL})
	if err != nil {
		cancel()
		return nil, err
	}

	s := &AutoSession{browser: browser, cancel: cancel, status: "pending", startedAt: time.Now()}

	go func() {
		defer cancel()
		defer func() {
			if cerr := browser.Close(); cerr != nil {
				log.Printf("豆包自动登录：关闭浏览器失败: %v", cerr)
			}
		}()

		log.Printf("豆包自动登录：已拉起浏览器（端口 %d），请在弹出的窗口中扫码登录…", browser.Port())

		deadline := time.Now().Add(LoginTimeout)
		var lastCookie string
		var lastErr error
		sawCookie := false

		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				s.setStatus("cancelled", nil)
				log.Printf("豆包自动登录：已取消")
				return
			default:
			}

			// 取当前 Cookie 串
			cookie, werr := currentCookie(ctx, browser)
			if werr != nil {
				lastErr = werr
			} else if cookie != "" && cookie != lastCookie {
				lastCookie = cookie
				sawCookie = true
				// Cookie 变了（首次出现或刷新）→ 尝试验证
				//
				// 只有**核心四项齐备**才值得试：Cookie 常常分批种下，
				// 过早验证会拿到「游客会话」并误报失败日志。
				s.setProgress(cookie)
				if !doubao.CookieReady(cookie) {
					// 诊断信息要能直接看出「缺哪几个」——
					// 只说「尚未齐备」时用户无从判断是没扫码还是扫码没成功。
					log.Printf("豆包自动登录：捕获到 Cookie（%s），但核心字段尚未齐备（缺 %s），继续等待…",
						describeCookie(cookie), describeMissing(cookie))
				} else {
					r, verr := Validate(cookie)
					if verr == nil {
						if _, serr := SaveAuth(authDir, r); serr != nil {
							s.setStatus("failed", fmt.Errorf("保存凭证失败：%w", serr))
							log.Printf("豆包自动登录：保存凭证失败: %v", serr)
							return
						}
						log.Printf("豆包自动登录：账号已添加 uid=%s", r.UID)
						s.mu.Lock()
						s.result = r
						s.status = "success"
						s.mu.Unlock()
						if onSaved != nil {
							onSaved(r)
						}
						return
					}
					lastErr = verr
					log.Printf("豆包自动登录：捕获到 Cookie 但尚未通过验证（%v），继续等待…", verr)
				}
			}

			select {
			case <-ctx.Done():
				s.setStatus("cancelled", nil)
				return
			case <-time.After(2 * time.Second):
			}
		}

		msg := "等待登录超时"
		switch {
		case sawCookie && lastErr != nil:
			msg = fmt.Sprintf("等待登录超时：检测到会话 Cookie，但未通过上游验证（%v）。请确认已在弹出的浏览器窗口中完成登录（扫码/手机号）", lastErr)
		case sawCookie:
			msg = "等待登录超时：检测到会话 Cookie（" + describeCookie(lastCookie) +
				"），但核心字段始终未齐备（缺 " + describeMissing(lastCookie) +
				"）。请确认已在弹出的浏览器窗口中完成登录（扫码/手机号）"
		case lastErr != nil:
			msg = fmt.Sprintf("等待登录超时：%v", lastErr)
		default:
			msg = "等待登录超时：请确认已在弹出的浏览器窗口中完成登录（扫码/手机号）"
		}
		s.setStatus("failed", errors.New(msg))
		log.Printf("豆包自动登录：%s", msg)
	}()

	return s, nil
}

// currentCookie 读一次当前 profile 的全部 doubao.com Cookie，拼成 Cookie 串。
//
// 只保留核心会话字段与必要的辅助字段（见 doubao.CoreCookieNames / AuxCookieNames），
// 避免把体积很大的分析类 Cookie 也写进凭据文件。
func currentCookie(ctx context.Context, browser *cdp.Browser) (string, error) {
	cookies, err := browser.AllCookies(ctx, CookieDomain)
	if err != nil {
		return "", err
	}
	keep := map[string]bool{}
	for _, n := range doubao.CoreCookieNames {
		keep[n] = true
	}
	for _, n := range doubao.AuxCookieNames {
		keep[n] = true
	}

	parts := make([]string, 0, len(cookies))
	for _, c := range cookies {
		if !strings.Contains(c.Domain, CookieDomain) {
			continue
		}
		if !keep[c.Name] {
			continue
		}
		v := strings.TrimSpace(c.Value)
		if v == "" {
			continue
		}
		parts = append(parts, c.Name+"="+v)
	}
	if len(parts) == 0 {
		return "", nil
	}
	return strings.Join(parts, "; "), nil
}

// Cancel 取消自动登录并关闭浏览器。
func (s *AutoSession) Cancel() {
	s.setStatus("cancelled", nil)
	s.cancel()
}

// describeCookie 列出 Cookie 串里已捕获到的字段名（不含值）。
//
// 只列名字不列值 —— 值是凭据，绝不能进日志。
func describeCookie(cookie string) string {
	if strings.TrimSpace(cookie) == "" {
		return "无"
	}
	var names []string
	for _, part := range strings.Split(cookie, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, _, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		names = append(names, strings.TrimSpace(name))
	}
	if len(names) == 0 {
		return "无"
	}
	return strings.Join(names, ",")
}

// describeMissing 列出缺失的核心字段名。
func describeMissing(cookie string) string {
	var missing []string
	for _, name := range doubao.CoreCookieNames {
		if doubao.ExtractCookieValue(cookie, name) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return "无"
	}
	return strings.Join(missing, ",")
}

// setProgress 记录当前捕获到的字段与尚缺的核心字段。
func (s *AutoSession) setProgress(cookie string) {
	s.mu.Lock()
	s.captured = cookieFieldNames(cookie)
	s.missingCore = missingCoreFields(cookie)
	s.mu.Unlock()
}

// cookieFieldNames 列出 Cookie 串里的字段名（不含值）。
func cookieFieldNames(cookie string) []string {
	var names []string
	for _, part := range strings.Split(cookie, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, _, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		names = append(names, strings.TrimSpace(name))
	}
	return names
}

// missingCoreFields 列出缺失的核心字段名。
func missingCoreFields(cookie string) []string {
	var missing []string
	for _, name := range doubao.CoreCookieNames {
		if doubao.ExtractCookieValue(cookie, name) == "" {
			missing = append(missing, name)
		}
	}
	return missing
}
