// thinking_guard.go 重复思考循环保护。
//
// # 问题
//
// 深度思考模型（deepThink != 0）有时会陷入**持续复读**：同一段推理
// 反复输出几十遍才吐正文。行为上表现为：
//
//   - 用户看到思考内容刷屏（同一段话重复 N 次）；
//   - **额度被白白烧掉**（推理 token 照常计费）。
//
// # 处置
//
// 检测到复读后，**只停止向下游转发重复的思考片段**，**不取消上游生成** ——
// 让模型有机会正常吐出最终正文或工具调用。
//
// 这与「取消请求」有本质区别：取消会丢掉正文，用户什么也拿不到。
//
// # 检测算法（对齐 dsh-doubao-signin 的 createThinkingLoopGuard）
//
// 在**滑动尾部窗口**（默认 3000 字符）里统计「去重后非空行的字符占比」：
//
//	ratio = distinctChars / totalChars
//
// 复读时同一批行反复出现 → 去重后占比极低（< 0.35）。
//
// 判定需同时满足三个条件（避免误伤正常的长推理）：
//
//	1. 窗口内非空行数 >= 40
//	2. 去重字符占比 < 0.35
//	3. 连续满足上述条件的累计字符数 >= 2000
//
// 三个条件缺一不可：只靠 1+2 会在正常推理（大量重复的代码片段）时误判；
// 只靠 3 会在短文本复读时漏判。
package doubao

import (
	"strings"
)

// 思考循环保护的默认阈值（对齐 dsh-doubao-signin 的 hardening.js）。
const (
	// ThinkWindowChars 滑动窗口字符数。
	ThinkWindowChars = 3000
	// ThinkMaxDistinctRatio 去重字符占比上限（低于此值判为复读）。
	ThinkMaxDistinctRatio = 0.35
	// ThinkMinLines 窗口内最少非空行数。
	ThinkMinLines = 40
	// ThinkMinLoopChars 连续满足条件的累计字符数下限。
	ThinkMinLoopChars = 2000
)

// ThinkingGuard 重复思考检测器。
//
// 零值不可用，请用 NewThinkingGuard 构造。
type ThinkingGuard struct {
	// windowChars 滑动窗口大小。
	windowChars int
	// maxRatio 去重字符占比上限。
	maxRatio float64
	// minLines 最少非空行数。
	minLines int
	// minLoopChars 连续满足条件的累计字符数下限。
	minLoopChars int

	// tail 当前滑动窗口内容（只保留末尾 windowChars 个**字符**）。
	tail []rune
	// observedChars 累计观察到的思考字符数（诊断用）。
	observedChars int
	// runChars 连续满足「疑似复读」条件的累计字符数。
	runChars int
	// detected 是否已判定为复读循环。
	detected bool
}

// NewThinkingGuard 构造检测器。
func NewThinkingGuard() *ThinkingGuard {
	return &ThinkingGuard{
		windowChars:  ThinkWindowChars,
		maxRatio:     ThinkMaxDistinctRatio,
		minLines:     ThinkMinLines,
		minLoopChars: ThinkMinLoopChars,
	}
}

// Observe 观察一段思考增量，返回 true 表示**本次判定为复读循环**。
//
// 判定一次后即锁定（detected 置位），后续 observe 恒返回 false ——
// 保护只触发一次，且触发后不再向下游转发思考。
//
// ⚠️ 长度一律按**字符（rune）**计，与 dsh-doubao-signin 的 JS 实现对齐
// （JS 字符串长度是 UTF-16 code unit 数）。若误用字节数，中文思考行
// （一行 ~84 字节）会让 3000 字的窗口只装下 ~36 行，永远达不到
// minLines=40 的门槛 —— 复读检测会**静默失效**。
func (g *ThinkingGuard) Observe(delta string) bool {
	if g == nil || g.detected {
		return false
	}
	piece := delta
	if piece == "" {
		return false
	}
	runes := []rune(piece)
	g.observedChars += len(runes)
	g.tail = append(g.tail, runes...)
	if len(g.tail) > g.windowChars {
		g.tail = g.tail[len(g.tail)-g.windowChars:]
	}

	lines := splitNonEmptyLines(string(g.tail))
	if len(lines) < g.minLines {
		g.runChars = 0
		return false
	}
	seen := map[string]bool{}
	totalChars := 0
	distinctChars := 0
	for _, l := range lines {
		totalChars += len([]rune(l))
		if !seen[l] {
			seen[l] = true
			distinctChars += len([]rune(l))
		}
	}
	ratio := 1.0
	if totalChars > 0 {
		ratio = float64(distinctChars) / float64(totalChars)
	}
	if ratio >= g.maxRatio {
		// 当前窗口看起来正常 → 重置连续计数。
		g.runChars = 0
		return false
	}

	g.runChars += len(runes)
	if g.runChars < g.minLoopChars {
		return false
	}
	g.detected = true
	return true
}

// Detected 报告是否已判定为复读循环。
func (g *ThinkingGuard) Detected() bool { return g != nil && g.detected }

// splitNonEmptyLines 切分并去掉空行（保留原始行内容，不 trim 内部空格）。
func splitNonEmptyLines(s string) []string {
	raw := strings.Split(s, "\n")
	out := make([]string, 0, len(raw))
	for _, l := range raw {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		out = append(out, l)
	}
	return out
}
