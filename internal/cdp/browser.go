// browser.go 拉起带调试端口的浏览器实例，并从 CDP 读回 Cookie。
//
// 设计取舍（2026-09-26 实测）：
//
//	为什么不直接读浏览器 Cookie 数据库：
//	  Edge/Chrome 运行时对 `User Data/<Profile>/Network/Cookies` 持独占锁，
//	  实测既不能读也不能复制（20 个进程在跑）；且 Cookie 值为 DPAPI + AES-GCM 加密。
//	  CDP 是唯一稳定路径。
//
//	为什么用独立 profile 而不是 InPrivate：
//	  独立 profile 天然完全隔离（Cookie/LocalStorage/缓存全独立），
//	  比 InPrivate 更适合「多账号逐个添加」——每个账号一个全新 profile，
//	  互不干扰，也绝不触碰用户真实浏览器的登录态。
package cdp

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// Cookie 一个浏览器 Cookie。
type Cookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Expires  float64 `json:"expires"`
	HTTPOnly bool    `json:"httpOnly"`
	Secure   bool    `json:"secure"`
}

// Browser 一个受控的浏览器实例。
type Browser struct {
	cmd     *exec.Cmd
	port    int
	profile string
	exe     string
	// keepProfile 关闭时不删除 profile 目录（隐身签到用持久 profile）。
	keepProfile bool
}

// Options 启动选项。
type Options struct {
	// ExePath 浏览器可执行文件路径；空则自动探测。
	ExePath string
	// ProfileDir 用户数据目录；空则创建临时目录。
	ProfileDir string
	// StartURL 启动后打开的地址。
	StartURL string
	// Port 调试端口；0 则自动选空闲端口。
	Port int

	// ── 隐身模式（反自动化检测）──
	//
	// 豆包的 bdms.js 会做一整套自动化检测（webdriver / incognito /
	// debugger / hook / consistent 等特征位）。要让它认为"这是真人浏览器"，
	// 启动参数必须与之匹配，否则签到请求会被风控拦（710010702）。

	// Stealth 开启隐身模式（无头 + 反自动化检测）。
	Stealth bool
	// Headless 无头运行（Stealth 时默认开启）。false 则用离屏窗口。
	Headless bool
	// ExtraArgs 额外命令行参数（覆盖前面的默认值）。
	ExtraArgs []string
	// KeepProfile 关闭时不清理 profile 目录（Close 时）。
	KeepProfile bool
}

// browserCandidates 按平台给出候选浏览器路径（优先 Edge，Windows 自带）。
//
// ⚠️ Windows 的探测必须覆盖**新版 Edge 安装布局**：
// 新版 Edge 装在 `Microsoft\EdgeCore\<版本>\msedge.exe`（版本号目录），
// 而**不是**传统的 `Microsoft\Edge\Application\msedge.exe`。
// 只探测传统路径时，新版 Edge 机器上会「明明装了却找不到浏览器」——
// 实测 2026-12-13 踩到：Edge 157 装在 EdgeCore 下，探测全部落空。
//
// 故这里除固定路径外，还扫一遍 `EdgeCore\*` 与 `Chrome\*` 的版本目录。
func browserCandidates() []string {
	switch runtime.GOOS {
	case "windows":
		local := os.Getenv("LOCALAPPDATA")
		pf := os.Getenv("ProgramFiles")
		pf86 := os.Getenv("ProgramFiles(x86)")
		out := []string{
			filepath.Join(pf86, `Microsoft\Edge\Application\msedge.exe`),
			filepath.Join(pf, `Microsoft\Edge\Application\msedge.exe`),
			filepath.Join(pf, `Google\Chrome\Application\chrome.exe`),
			filepath.Join(pf86, `Google\Chrome\Application\chrome.exe`),
			filepath.Join(local, `Google\Chrome\Application\chrome.exe`),
			filepath.Join(local, `Microsoft\Edge\Application\msedge.exe`),
			filepath.Join(local, `Chromium\Application\chrome.exe`),
		}
		// 新版布局：Microsoft\EdgeCore\<版本>\msedge.exe
		for _, root := range []string{pf86, pf} {
			if root == "" {
				continue
			}
			out = append(out, versionedBrowserCandidates(
				filepath.Join(root, `Microsoft\EdgeCore`), "msedge.exe")...)
		}
		return out
	case "darwin":
		return []string{
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		}
	default:
		return []string{
			"/usr/bin/microsoft-edge",
			"/usr/bin/google-chrome",
			"/usr/bin/chromium",
			"/usr/bin/chromium-browser",
		}
	}
}

// versionedBrowserCandidates 扫描「版本目录」布局下的浏览器可执行文件。
//
// dir 下形如 `<版本号>\msedge.exe`；按目录名倒序取（版本号大的优先）。
func versionedBrowserCandidates(dir, exeName string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		names = append(names, e.Name())
	}
	// 目录名形如 "157.0.4341.42"，倒序即新版本优先。
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, filepath.Join(dir, n, exeName))
	}
	return out
}

// FindBrowser 返回可用的浏览器路径。
func FindBrowser() (string, error) {
	for _, p := range browserCandidates() {
		if p == "" {
			continue
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("未找到 Edge/Chrome，请在设置中手动指定浏览器路径")
}

// freePort 选一个空闲 TCP 端口。
func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// Launch 拉起浏览器并等待 CDP 就绪。
func Launch(ctx context.Context, opts Options) (*Browser, error) {
	exe := opts.ExePath
	if exe == "" {
		var err error
		exe, err = FindBrowser()
		if err != nil {
			return nil, err
		}
	}

	port := opts.Port
	if port == 0 {
		var err error
		port, err = freePort()
		if err != nil {
			return nil, fmt.Errorf("cdp: 分配调试端口失败: %w", err)
		}
	}

	profile := opts.ProfileDir
	if profile == "" {
		var err error
		profile, err = os.MkdirTemp("", "wildwork-cdp-*")
		if err != nil {
			return nil, fmt.Errorf("cdp: 创建临时 profile 失败: %w", err)
		}
	}

	startURL := opts.StartURL
	if startURL == "" {
		startURL = "about:blank"
	}

	args := []string{
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir=" + profile,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-features=Translate,OptimizationHints",
	}
	if opts.Stealth {
		// ── 隐身模式参数（对齐 dsh-doubao-signin 的 buildStealthBrowserArgs）──
		//
		// 1. --headless=new：新版无头，不带旧版 headless 的渲染差异特征；
		//    非无头时把窗口移到屏幕外（-2400,-2400），避免用户看到窗口闪现。
		// 2. --disable-blink-features=AutomationControlled：抹掉
		//    navigator.webdriver —— bdms 的 t.webdriver 检测位。
		// 3. --window-size 与 --window-position：给出一个正常尺寸的视口。
		// 4. --lang=zh-CN：语言与 UA 声明自洽（bdms t.consistent）。
		headless := opts.Headless
		if !opts.Headless && opts.ExtraArgs == nil {
			headless = true
		}
		if headless {
			args = append(args, "--headless=new")
		} else {
			args = append(args, "--window-position=-2400,-2400")
		}
		args = append(args,
			"--disable-blink-features=AutomationControlled",
			"--window-size=1280,800",
			"--lang=zh-CN",
			"--disable-backgrounding-occluded-windows",
			"--disable-renderer-backgrounding",
		)
	}
	args = append(args, opts.ExtraArgs...)
	args = append(args, startURL)

	cmd := exec.CommandContext(ctx, exe, args...)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("cdp: 启动浏览器失败: %w", err)
	}

	b := &Browser{cmd: cmd, port: port, profile: profile, exe: exe, keepProfile: opts.KeepProfile}

	// 等 CDP 就绪（浏览器冷启动可能要几秒）
	if err := b.waitReady(ctx, 30*time.Second); err != nil {
		_ = b.Close()
		return nil, err
	}
	return b, nil
}

// waitReady 轮询 /json/version 直到 CDP 可用。
func (b *Browser) waitReady(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 3 * time.Second}
	url := fmt.Sprintf("http://127.0.0.1:%d/json/version", b.port)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(400 * time.Millisecond)
	}
	return fmt.Errorf("cdp: 浏览器调试端口 %d 未就绪（超时 %s）", b.port, timeout)
}

// Port 返回调试端口。
func (b *Browser) Port() int { return b.port }

// ProfileDir 返回使用的 profile 目录。
func (b *Browser) ProfileDir() string { return b.profile }

// Close 关闭浏览器并清理临时 profile。
func (b *Browser) Close() error {
	// 优先经 CDP 优雅关闭，避免留下进程
	if ws, err := DialWebSocket(b.browserWSURL(), 5*time.Second); err == nil {
		_, _ = ws.Call("Browser.close", nil, 3*time.Second)
		_ = ws.Close()
		time.Sleep(1500 * time.Millisecond)
	}
	if b.cmd != nil && b.cmd.Process != nil {
		_ = b.cmd.Process.Kill()
		_, _ = b.cmd.Process.Wait()
	}
	// 清理 profile（浏览器可能还持有句柄，失败不致命）
	// 隐身签到用持久 profile（bdms 的 t.incognito 检测位）——这种必须保留，
	// 否则每次都要重新"预热"浏览器特征，签到成功率显著下降。
	if b.keepProfile {
		return nil
	}
	for i := 0; i < 5; i++ {
		if err := os.RemoveAll(b.profile); err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	return nil
}

// browserWSURL 取浏览器级 WebSocket 地址。
func (b *Browser) browserWSURL() string {
	return fmt.Sprintf("ws://127.0.0.1:%d/devtools/browser", b.port)
}

// pageTarget 一个可调试的页面目标。
type pageTarget struct {
	Type              string `json:"type"`
	URL               string `json:"url"`
	WebSocketDebugger string `json:"webSocketDebuggerUrl"`
}

// listTargets 列出 CDP 目标。
func (b *Browser) listTargets(ctx context.Context) ([]pageTarget, error) {
	client := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("http://127.0.0.1:%d/json/list", b.port), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out []pageTarget
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// pageWSURL 找到匹配 hostFragment 的页面目标；找不到时退回任意页面。
func (b *Browser) pageWSURL(ctx context.Context, hostFragment string) (string, error) {
	targets, err := b.listTargets(ctx)
	if err != nil {
		return "", err
	}
	var fallback string
	for _, t := range targets {
		if t.Type != "page" || t.WebSocketDebugger == "" {
			continue
		}
		if fallback == "" {
			fallback = t.WebSocketDebugger
		}
		if hostFragment != "" && strings.Contains(t.URL, hostFragment) {
			return t.WebSocketDebugger, nil
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", fmt.Errorf("cdp: 未找到可调试页面")
}

// AllCookies 读取浏览器当前全部 Cookie（经 Network.getAllCookies）。
//
// hostFragment 用于挑选页面目标（CDP 的 Cookie 是浏览器级的，但需要借一个
// 页面会话发命令）；传目标域名可提高命中率。
func (b *Browser) AllCookies(ctx context.Context, hostFragment string) ([]Cookie, error) {
	wsURL, err := b.pageWSURL(ctx, hostFragment)
	if err != nil {
		return nil, err
	}
	ws, err := DialWebSocket(wsURL, 10*time.Second)
	if err != nil {
		return nil, err
	}
	defer ws.Close()

	if _, err := ws.Call("Network.enable", nil, 10*time.Second); err != nil {
		return nil, fmt.Errorf("cdp: Network.enable 失败: %w", err)
	}
	raw, err := ws.Call("Network.getAllCookies", nil, 15*time.Second)
	if err != nil {
		return nil, fmt.Errorf("cdp: 读取 Cookie 失败: %w", err)
	}
	var out struct {
		Cookies []Cookie `json:"cookies"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("cdp: 解析 Cookie 失败: %w", err)
	}
	return out.Cookies, nil
}

// WaitForCookie 轮询等待指定 Cookie 出现且非空。
//
// 这是「自动获取登录态」的核心：拉起浏览器后调用本方法，
// 用户登录完成的那一刻 Cookie 出现，方法即返回。
func (b *Browser) WaitForCookie(ctx context.Context, hostFragment, cookieName string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}
		cookies, err := b.AllCookies(ctx, hostFragment)
		if err != nil {
			lastErr = err
		} else {
			for _, c := range cookies {
				if c.Name == cookieName && strings.TrimSpace(c.Value) != "" &&
					(hostFragment == "" || strings.Contains(c.Domain, hostFragment)) {
					return c.Value, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(1500 * time.Millisecond):
		}
	}
	if lastErr != nil {
		return "", fmt.Errorf("等待登录超时（%s）；最后一次错误: %w", timeout, lastErr)
	}
	return "", fmt.Errorf("等待登录超时（%s）：未捕获到 %s", timeout, cookieName)
}
