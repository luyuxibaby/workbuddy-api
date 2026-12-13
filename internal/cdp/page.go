// page.go 页面级 CDP 会话：隐身签到所需的交互能力。
//
// # 为什么需要独立于 browser.go
//
// internal/cdp/browser.go 提供的是「拉起浏览器 + 读 Cookie」（登录编排用）。
// 隐身签到要的是另一组能力：
//
//  1. **网络响应捕获**（Network.requestWillBeSent / responseReceived /
//     loadingFinished + getResponseBody）——签到接口的响应体是判定成败的
//     **唯一权威依据**（成功 / 已签 / 风控拦截 / 登录失效都在响应体里）。
//  2. **真实鼠标事件**（Input.dispatchMouseEvent）——bdms.js 采集
//     moveList / ubcode 行为特征，程序化点击没有轨迹会被判为机器人。
//  3. **UA 覆盖**（Emulation.setUserAgentOverride）——UA 与
//     userAgentMetadata 必须自洽（bdms 的 t.consistent 检测位）。
//  4. **页面求值**（Runtime.evaluate）——定位签到按钮、读页面状态。
//
// # 三条硬约束（都是反风控实证，错了必被拦）
//
//  1. **禁止调用 Runtime.enable**：它会让 CDP 控制台对象可序列化，
//     bdms 的 t.debugger 检测位会标红。
//  2. **禁止页面 JS 注入 / XHR Monkey-Patch**：bdms 的 t.hook 检测位。
//     故响应体只能用协议层的 getResponseBody 取，不能在页面里 hook fetch。
//  3. **UA 必须带 SamanthaDoubao 前缀**：活动页前端有正则门禁，
//     且 bdms 的 t.consistent 要求 UA 与 Client Hints 版本一致。
package cdp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Page 页面级 CDP 会话。
type Page struct {
	ws *WebSocket

	// netWatcher 收集网络请求/响应，供调用方判定接口结果。
	netWatcher *NetWatcher
}

// NetWatcher 网络事件收集器。
//
// 用法：先 Watch(urlSubstring) 订阅，再触发页面操作，
// 最后用 WaitResponse(substring, timeout) 取回匹配响应的状态码与正文。
type NetWatcher struct {
	mu       sync.Mutex
	requests map[string]*watchedReq
	// order 记录请求到达顺序（用于「取最后一个匹配」）。
	order []string
}

type watchedReq struct {
	url    string
	status int
	body   string
	done   bool
}

// Watch 返回一个网络事件收集器（订阅匹配 urlSubstring 的请求）。
func (p *Page) Watch(urlSubstring string) *NetWatcher {
	nw := &NetWatcher{
		requests: map[string]*watchedReq{},
	}
	p.netWatcher = nw

	p.ws.OnEvent(func(method string, params json.RawMessage) {
		switch method {
		case "Network.requestWillBeSent":
			var e struct {
				RequestID string `json:"requestId"`
				Request   struct {
					URL string `json:"url"`
				} `json:"request"`
			}
			if json.Unmarshal(params, &e) != nil {
				return
			}
			if !strings.Contains(e.Request.URL, urlSubstring) {
				return
			}
			nw.mu.Lock()
			nw.requests[e.RequestID] = &watchedReq{url: e.Request.URL}
			nw.order = append(nw.order, e.RequestID)
			nw.mu.Unlock()

		case "Network.responseReceived":
			var e struct {
				RequestID string `json:"requestId"`
				Response  struct {
					Status int `json:"status"`
				} `json:"response"`
			}
			if json.Unmarshal(params, &e) != nil {
				return
			}
			nw.mu.Lock()
			if rec, ok := nw.requests[e.RequestID]; ok {
				rec.status = e.Response.Status
			}
			nw.mu.Unlock()

		case "Network.loadingFinished":
			var e struct {
				RequestID string `json:"requestId"`
			}
			if json.Unmarshal(params, &e) != nil {
				return
			}
			nw.mu.Lock()
			rec, ok := nw.requests[e.RequestID]
			nw.mu.Unlock()
			if !ok {
				return
			}
			// 取响应体：协议层取值，不在页面里注入 JS（避免 t.hook）。
			raw, err := p.ws.Call("Network.getResponseBody",
				map[string]any{"requestId": e.RequestID}, 8*time.Second)
			if err != nil {
				nw.mu.Lock()
				rec.done = true
				nw.mu.Unlock()
				return
			}
			var body struct {
				Body          string `json:"body"`
				Base64Encoded bool   `json:"base64Encoded"`
			}
			if json.Unmarshal(raw, &body) != nil {
				return
			}
			text := body.Body
			if body.Base64Encoded {
				if dec, err := base64.StdEncoding.DecodeString(body.Body); err == nil {
					text = string(dec)
				}
			}
			nw.mu.Lock()
			rec.body = text
			rec.done = true
			nw.mu.Unlock()
		}
	})
	return nw
}

// WaitResponse 等待匹配子串的请求完成并返回其状态码与响应体。
//
// 取**最后一个**匹配的请求：签到页面可能先探后签，取首个会拿到预检。
func (nw *NetWatcher) WaitResponse(substr string, timeout time.Duration) (int, string, bool) {
	deadline := time.Now().Add(timeout)
	for {
		nw.mu.Lock()
		var pick *watchedReq
		for i := len(nw.order) - 1; i >= 0; i-- {
			rec, ok := nw.requests[nw.order[i]]
			if ok && rec.done {
				pick = rec
				break
			}
		}
		nw.mu.Unlock()
		if pick != nil {
			return pick.status, pick.body, true
		}
		if time.Now().After(deadline) {
			return 0, "", false
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// OpenPage 打开一个页面会话（连到匹配 hostFragment 的页面目标）。
//
// hostFragment 传 "" 时用任意页面目标。
func (b *Browser) OpenPage(ctx context.Context, hostFragment string) (*Page, error) {
	wsURL, err := b.pageWSURL(ctx, hostFragment)
	if err != nil {
		return nil, err
	}
	ws, err := DialWebSocket(wsURL, 10*time.Second)
	if err != nil {
		return nil, err
	}
	p := &Page{ws: ws}
	// Network.enable 是必须的（否则收不到网络事件）。
	if _, err := ws.Call("Network.enable", nil, 10*time.Second); err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("cdp: Network.enable 失败: %w", err)
	}
	if _, err := ws.Call("Page.enable", nil, 10*time.Second); err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("cdp: Page.enable 失败: %w", err)
	}
	return p, nil
}

// SetUserAgent 覆盖 UA 与 Client Hints。
//
// userAgentMetadata 必须与 UA 的浏览器版本**自洽**——bdms 的 t.consistent
// 检测位会比对两者，不一致会标红。nil 表示不覆盖 metadata。
func (p *Page) SetUserAgent(userAgent string, metadata map[string]any) error {
	params := map[string]any{"userAgent": userAgent}
	if metadata != nil {
		params["userAgentMetadata"] = metadata
	}
	_, err := p.ws.Call("Emulation.setUserAgentOverride", params, 10*time.Second)
	return err
}

// Navigate 跳转页面。
func (p *Page) Navigate(url string, timeout time.Duration) error {
	_, err := p.ws.Call("Page.navigate", map[string]any{"url": url}, timeout)
	return err
}

// Evaluate 在页面里求值并取回 JSON 结果。
//
// ⚠️ 只用于**读**页面状态与定位元素坐标，**不得**用它改写页面行为
// （注入 hook / 改 fetch 会被 bdms 的 t.hook 检测）。
func (p *Page) Evaluate(expression string, timeout time.Duration) (string, error) {
	raw, err := p.ws.Call("Runtime.evaluate", map[string]any{
		"expression":    expression,
		"returnByValue": true,
		"awaitPromise":  true,
	}, timeout)
	if err != nil {
		return "", err
	}
	var e struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return "", err
	}
	if e.ExceptionDetails != nil {
		return "", fmt.Errorf("cdp: 页面求值异常: %s", e.ExceptionDetails.Text)
	}
	switch v := e.Result.Value.(type) {
	case string:
		return v, nil
	case nil:
		return "", nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
}

// MouseMove 派发一次鼠标移动。
func (p *Page) MouseMove(x, y float64) error {
	_, err := p.ws.Call("Input.dispatchMouseEvent", map[string]any{
		"type": "mouseMoved", "x": x, "y": y,
	}, 5*time.Second)
	return err
}

// MouseClick 在 (x,y) 处派发一次完整点击（按下 + 抬起）。
func (p *Page) MouseClick(x, y float64) error {
	if _, err := p.ws.Call("Input.dispatchMouseEvent", map[string]any{
		"type": "mousePressed", "x": x, "y": y, "button": "left", "clickCount": 1,
	}, 5*time.Second); err != nil {
		return err
	}
	time.Sleep(75 * time.Millisecond)
	_, err := p.ws.Call("Input.dispatchMouseEvent", map[string]any{
		"type": "mouseReleased", "x": x, "y": y, "button": "left", "clickCount": 1,
	}, 5*time.Second)
	return err
}

// SetCookie 写一个 Cookie 到浏览器。
func (p *Page) SetCookie(name, value, domain, path string) error {
	_, err := p.ws.Call("Network.setCookie", map[string]any{
		"name":   name,
		"value":  value,
		"domain": domain,
		"path":   path,
		"secure": true,
	}, 8*time.Second)
	return err
}

// BrowserVersion 取浏览器真实版本信息（UA 覆盖要用）。
func (p *Page) BrowserVersion() (string, error) {
	raw, err := p.ws.Call("Browser.getVersion", nil, 8*time.Second)
	if err != nil {
		return "", err
	}
	var e struct {
		UserAgent string `json:"userAgent"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return "", err
	}
	return e.UserAgent, nil
}

// Screenshot 截取当前页面（PNG）。
//
// format 为 "" 时按视口大小截，另有 "full" 表示整页。
func (p *Page) Screenshot(format string) ([]byte, error) {
	params := map[string]any{}
	switch format {
	case "full":
		params["captureBeyondViewport"] = true
		params["format"] = "png"
	default:
		params["format"] = "png"
	}
	raw, err := p.ws.Call("Page.captureScreenshot", params, 30*time.Second)
	if err != nil {
		return nil, err
	}
	var e struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, err
	}
	if e.Data == "" {
		return nil, fmt.Errorf("cdp: 截图返回空数据")
	}
	return base64.StdEncoding.DecodeString(e.Data)
}

// Close 关闭页面会话。
func (p *Page) Close() error { return p.ws.Close() }

// ---------------------------------------------------------------------------
// 鼠标轨迹
// ---------------------------------------------------------------------------

// HumanMouseTrail 生成一条从 (fromX,fromY) 到 (toX,toY) 的平滑人类轨迹。
//
// 为什么需要：bdms.js 采集 moveList（鼠标移动序列）与 ubcode（行为特征），
// 程序化点击没有中间轨迹会被判为机器人。真人移动是**缓入缓出**的，
// 且带轻微抖动，不是直线。
//
// 步数越多越像真人，但耗时也越长 —— 每步间隔约 50ms。
func HumanMouseTrail(fromX, fromY, toX, toY float64, steps int) [][2]float64 {
	if steps < 2 {
		steps = 8
	}
	out := make([][2]float64, 0, steps)
	for i := 1; i <= steps; i++ {
		t := float64(i) / float64(steps)
		// 缓入缓出（ease-in-out）
		e := t * t * (3 - 2*t)
		x := fromX + (toX-fromX)*e
		y := fromY + (toY-fromY)*e
		// 轻微抖动（确定性伪随机：避免每次轨迹完全一致反而像脚本）。
		// 用 i 的哈希做确定性扰动，幅度控制在 2px 内。
		jx := float64((i*37)%7-3) * 0.7
		jy := float64((i*53)%7-3) * 0.7
		out = append(out, [2]float64{x + jx, y + jy})
	}
	return out
}
