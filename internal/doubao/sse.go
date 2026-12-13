// sse.go 豆包 SSE ↔ OpenAI SSE 双向转换。
//
// # 上游帧格式（2026-11-25 实测抓帧）
//
// 豆包的正文**不是** `event_data.message.content`，而是**补丁式增量**：
//
//	event: STREAM_CHUNK
//	data: {"patch_op":[{"patch_object":1,"patch_type":1,
//	       "patch_value":{"content_block":[
//	         {"block_type":10000,"block_id":"...",
//	          "content":{"text_block":{"text":"好"}},
//	          "is_finish":false}]}}]}
//
// block_type 10000 = 正文；10040 = 思考容器（其子块是正文时另算）。
//
// 只认 `event_data.message.content` 的解析器在这种帧上**返回空** ——
// 这正是"聊天没反应"的根因（dsh-doubao-signin 协议层注释原文）。
//
// 另有一种直接块形态（STREAM_MSG_NOTIFY）：
//
//	data: {"content":{"content_block":[{"block_type":10000,
//	       "content":{"text_block":{"text":"你"}}}]}}
//
// 两种都要认。
//
// # 增量语义
//
// patch_op 里的文本是**增量**（每帧几个字），直接透传即可；
// 但 block 的 is_finish=true 时该块给的是**全文**，须按差额补发（防漏兜底）。
package doubao

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"workbuddy-api/internal/provider"
)

// ---------------------------------------------------------------------------
// 帧结构
// ---------------------------------------------------------------------------

// doubaoFrame 上游单帧（只声明本渠道关心的字段）。
type doubaoFrame struct {
	// PatchOp 补丁式增量（实测主形态）。
	PatchOp []patchOp `json:"patch_op"`
	// PatchOpAlt 驼峰变体。
	PatchOpAlt []patchOp `json:"patchOp"`
	// Content 直接块形态的容器。
	Content *contentHolder `json:"content"`
	// ContentBlock 直接块形态的顶层变体。
	ContentBlock []contentBlockDTO `json:"content_block"`
	// EventData 事件数据（次要形态）。
	EventData json.RawMessage `json:"event_data"`
	// EventDataAlt 驼峰变体。
	EventDataAlt json.RawMessage `json:"eventData"`
	// EventType 事件类型（2003/2004 表示结束）。
	EventType any `json:"event_type"`
}

// contentHolder 直接块形态的 content 容器。
type contentHolder struct {
	ContentBlock []contentBlockDTO `json:"content_block"`
}

// patchOp 一个补丁操作。
type patchOp struct {
	PatchValue *patchValue `json:"patch_value"`
	PatchValueAlt *patchValue `json:"patchValue"`
}

// patchValue 补丁值。
type patchValue struct {
	ContentBlock []contentBlockDTO `json:"content_block"`
	ContentBlockAlt []contentBlockDTO `json:"contentBlock"`
}

// contentBlockDTO 一个内容块。
type contentBlockDTO struct {
	BlockType   int            `json:"block_type"`
	BlockTypeAlt int           `json:"blockType"`
	BlockID     string         `json:"block_id"`
	BlockIDAlt  string         `json:"blockId"`
	ParentID    string         `json:"parent_id"`
	ParentIDAlt string         `json:"parentId"`
	IsFinish    bool           `json:"is_finish"`
	Content     map[string]any `json:"content"`
}

// blockType 返回块类型（兼容驼峰变体）。
func (b contentBlockDTO) blockType() int {
	if b.BlockType != 0 {
		return b.BlockType
	}
	return b.BlockTypeAlt
}

// blockID 返回块 ID（兼容驼峰变体）。
func (b contentBlockDTO) blockID() string {
	if b.BlockID != "" {
		return b.BlockID
	}
	return b.BlockIDAlt
}

// parentID 返回父块 ID（兼容驼峰变体）。
func (b contentBlockDTO) parentID() string {
	if b.ParentID != "" {
		return b.ParentID
	}
	return b.ParentIDAlt
}

// blockText 取出块里的正文文本。
func (b contentBlockDTO) blockText() string {
	if b.Content == nil {
		return ""
	}
	tb, ok := b.Content["text_block"]
	if !ok {
		tb, ok = b.Content["textBlock"]
		if !ok {
			return ""
		}
	}
	m, ok := tb.(map[string]any)
	if !ok {
		return ""
	}
	s, _ := m["text"].(string)
	return s
}

// ---------------------------------------------------------------------------
// 帧解析
// ---------------------------------------------------------------------------

// frameEvent 一帧解析后的结果。
type frameEvent struct {
	// Text 正文增量。
	Text string
	// Think 思考增量。
	Think string
	// Finished 该块是否为全文（需按差额补发）。
	Finished bool
	// Done 整轮结束。
	Done bool
	// Blocks 逐块结果（用于按块做差额补发）。
	Blocks []blockDelta
}

// blockDelta 单个块的文本增量。
type blockDelta struct {
	ID       string
	Text     string
	Think    string
	Finished bool
}

// parseDoubaoFrame 解析一帧上游 payload。
//
// 返回的 frameEvent 里 Blocks 按块分组：10040 思考容器本身、以及父块指向
// 已知思考容器的 10000 子块，都归入 Think；其余归入 Text。
func parseDoubaoFrame(payload []byte, thinkingIDs map[string]bool) frameEvent {
	var f doubaoFrame
	if err := json.Unmarshal(payload, &f); err != nil {
		// 无法解析的帧跳过（上游偶发心跳/空帧），不致命。
		return frameEvent{}
	}

	// ── 补丁式增量（实测主形态）──
	ops := f.PatchOp
	if len(ops) == 0 {
		ops = f.PatchOpAlt
	}
	if len(ops) > 0 {
		var ev frameEvent
		for _, op := range ops {
			value := op.PatchValue
			if value == nil {
				value = op.PatchValueAlt
			}
			if value == nil {
				continue
			}
			blocks := value.ContentBlock
			if len(blocks) == 0 {
				blocks = value.ContentBlockAlt
			}
			ev.Blocks = append(ev.Blocks, classifyBlocks(blocks, thinkingIDs)...)
		}
		return ev
	}

	// ── 直接块形态（STREAM_MSG_NOTIFY）──
	var direct []contentBlockDTO
	if f.Content != nil {
		direct = f.Content.ContentBlock
	}
	if len(direct) == 0 {
		direct = f.ContentBlock
	}
	if len(direct) > 0 {
		return frameEvent{Blocks: classifyBlocks(direct, thinkingIDs)}
	}

	// ── event_data 形态（次要）──
	data := f.EventData
	if len(data) == 0 {
		data = f.EventDataAlt
	}
	if len(data) > 0 {
		var msg struct {
			Content     any  `json:"content"`
			ContentType int  `json:"content_type"`
			IsFinish    bool `json:"is_finish"`
			FinishReason any `json:"finish_reason"`
		}
		if json.Unmarshal(data, &msg) == nil {
			if s, ok := msg.Content.(string); ok && s != "" {
				d := blockDelta{}
				if msg.ContentType == 2006 {
					// 2006 = 思考内容（reasoning_content）。
					d.Think = s
				} else {
					d.Text = s
				}
				return frameEvent{Blocks: []blockDelta{d}}
			}
			if msg.IsFinish || msg.FinishReason != nil {
				return frameEvent{Done: true}
			}
		}
	}

	// ── 事件类型 ──
	switch v := f.EventType.(type) {
	case float64:
		if v == 2003 || v == 2004 {
			return frameEvent{Done: true}
		}
	case string:
		if v == "done" || v == "finish" {
			return frameEvent{Done: true}
		}
	}
	return frameEvent{}
}

// classifyBlocks 把一组内容块分类为正文/思考，并记录已知的思考容器 ID。
//
// 判定规则（对齐 dsh-doubao-signin）：
//   - block_type 10040 → 思考容器，其 block_id 记入 thinkingIDs
//   - block_type 10000 且 parent_id 指向已知思考容器 → 思考子块
//   - 其余 10000 → 正文
func classifyBlocks(blocks []contentBlockDTO, thinkingIDs map[string]bool) []blockDelta {
	var out []blockDelta
	for _, b := range blocks {
		bt := b.blockType()
		bid := b.blockID()
		pid := b.parentID()

		if bt == 10040 && bid != "" {
			thinkingIDs[bid] = true
		}
		text := b.blockText()
		if text == "" {
			continue
		}
		d := blockDelta{ID: bid, Finished: b.IsFinish}
		if bt == 10040 || (pid != "" && thinkingIDs[pid]) {
			d.Think = text
		} else {
			d.Text = text
		}
		out = append(out, d)
	}
	return out
}

// ---------------------------------------------------------------------------
// 流内业务错误
// ---------------------------------------------------------------------------

// DoubaoStreamError 上游 SSE 流内的业务错误。
//
// 豆包会在流中途插一帧错误（HTTP 仍是 200，SSE 通道照常打开），
// 典型是 Cookie 过期（710012001）、风控（710022004）、频控（710022002）。
//
// 为什么必须单独识别：流式请求的 HTTP 200 与响应头在读到上游错误帧**之前**
// 就已发出，协议上无法在同一请求内换号重试。若把错误帧当普通帧忽略，
// 客户端只会看到「回答到一半就断了」——既不知道是登录过期还是被风控，
// 账号也不会被冷却，下次请求还会挑中这个坏号。
//
// 故按 AGENTS.md R40：发一帧 OpenAI 规范 error、**不补 [DONE]**，
// 并把错误返回调用方，由 handler 据此冷却/禁用账号。
type DoubaoStreamError struct {
	// Code 上游业务错误码（如 710012001）。
	Code int64
	// Msg 上游附带的错误描述（可能为空）。
	Msg string
}

// Error 实现 error。
func (e *DoubaoStreamError) Error() string {
	if e.Msg == "" {
		return fmt.Sprintf("doubao stream error code=%d", e.Code)
	}
	return fmt.Sprintf("doubao stream error code=%d msg=%s", e.Code, e.Msg)
}

// Kind 分类流内错误，驱动账号冷却状态机。
//
//	710012001 → ErrSessionDead（Cookie 过期，需重新扫码登录 → 禁用账号）
//	710022002 → ErrSoftRate（频控 → 软冷却，换号重试有价值）
//	710022004 → ErrWafBlock（风控 → 软冷却）
//	710020202 → ErrBadParams（请求体形状错 → 不罚账号）
func (e *DoubaoStreamError) Kind() provider.ErrKind {
	switch e.Code {
	case ErrCodeLoginInvalid:
		return provider.ErrSessionDead
	case ErrCodeRateLimited:
		return provider.ErrSoftRate
	case ErrCodeRiskBlocked, ErrCodeCheckinRiskBlocked:
		return provider.ErrWafBlock
	case ErrCodeInvalidParam:
		return provider.ErrBadParams
	}
	return provider.ErrClient
}

// extractFrameErrorCode 从一帧上游 payload 里提取业务错误码。
//
// 对齐 dsh-doubao-signin 的 extractUpstreamErrorCode：依次检查
// frame / frame.error / data / data.error / data.error_detail 里的
// `error_code`（任意正整数）或 `code`（710xxxxxx 形态）。
//
// data 取 event_data / eventData / data，且可能是**字符串**形态的 JSON
// （需再解析一层）。
//
// 返回 (code, msg, ok)：ok=false 表示本帧没有业务错误（正常帧）。
func extractFrameErrorCode(payload []byte) (int64, string, bool) {
	var frame map[string]any
	if err := json.Unmarshal(payload, &frame); err != nil {
		return 0, "", false
	}

	// 取 data：event_data / eventData / data，且兼容字符串形态的 JSON。
	var data any
	for _, key := range []string{"event_data", "eventData", "data"} {
		if v, ok := frame[key]; ok && v != nil {
			data = v
			break
		}
	}
	if s, ok := data.(string); ok {
		trimmed := strings.TrimSpace(s)
		if strings.HasPrefix(trimmed, "{") {
			var parsed any
			if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
				data = parsed
			} else {
				data = nil
			}
		} else {
			data = nil
		}
	}

	dataMap, _ := data.(map[string]any)
	errMap, _ := frame["error"].(map[string]any)
	var dataErrMap map[string]any
	if dataMap != nil {
		dataErrMap, _ = dataMap["error"].(map[string]any)
	}
	var dataErrDetail map[string]any
	if dataMap != nil {
		dataErrDetail, _ = dataMap["error_detail"].(map[string]any)
	}

	for _, details := range []map[string]any{frame, errMap, dataMap, dataErrMap, dataErrDetail} {
		if details == nil {
			continue
		}
		if code, ok := errorCodeFrom(details); ok {
			return code, errorMsgFrom(details), true
		}
	}
	return 0, "", false
}

// errorCodeFrom 从一个对象里取业务错误码。
func errorCodeFrom(obj map[string]any) (int64, bool) {
	// error_code：任意正整数。
	if v, ok := obj["error_code"]; ok {
		if n, ok := numericCode(v); ok && n > 0 {
			return n, true
		}
	}
	// code：仅 710xxxxxx 形态（避免把 HTTP 200 / 业务无关的 code 当错误）。
	if v, ok := obj["code"]; ok {
		if n, ok := numericCode(v); ok && n >= 710000000 && n <= 719999999 {
			return n, true
		}
	}
	return 0, false
}

// numericCode 把 JSON 里的数字或数字字符串转成 int64。
func numericCode(v any) (int64, bool) {
	switch t := v.(type) {
	case float64:
		return int64(t), true
	case json.Number:
		n, err := t.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		return n, err == nil
	}
	return 0, false
}

// errorMsgFrom 尽力取一段错误描述。
func errorMsgFrom(obj map[string]any) string {
	for _, key := range []string{"error_detail", "error", "message", "msg", "detail"} {
		v, ok := obj[key]
		if !ok {
			continue
		}
		switch t := v.(type) {
		case string:
			if strings.TrimSpace(t) != "" {
				return t
			}
		case map[string]any:
			for _, sub := range []string{"message", "msg", "detail", "text"} {
				if s, ok := t[sub].(string); ok && strings.TrimSpace(s) != "" {
					return s
				}
			}
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// SSE 行解析
// ---------------------------------------------------------------------------

// parseSSE 逐帧解析上游 SSE，把每帧 data 交给 onFrame。
// 兼容 `event:` 行与多行 data（以空行分帧）。
func parseSSE(r io.Reader, onFrame func([]byte) error) error {
	br := bufio.NewReaderSize(r, 256*1024)
	var dataBuf strings.Builder

	flush := func() error {
		if dataBuf.Len() == 0 {
			return nil
		}
		payload := dataBuf.String()
		dataBuf.Reset()
		return onFrame([]byte(payload))
	}

	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			switch {
			case trimmed == "":
				if ferr := flush(); ferr != nil {
					return ferr
				}
			case strings.HasPrefix(trimmed, "data:"):
				v := strings.TrimPrefix(trimmed, "data:")
				v = strings.TrimPrefix(v, " ")
				if dataBuf.Len() > 0 {
					dataBuf.WriteString("\n")
				}
				dataBuf.WriteString(v)
			default:
				// event:/id:/retry: 等忽略
			}
		}
		if err != nil {
			if err == io.EOF {
				return flush()
			}
			return err
		}
	}
}

// ---------------------------------------------------------------------------
// 流式转换
// ---------------------------------------------------------------------------

// streamConverter 维护「已发出的文本」，用于 is_finish 帧的差额补发兜底。
type streamConverter struct {
	model   string
	id      string
	created int64

	// sentText / sentThink 按块 ID 记录已发出的内容。
	sentText  map[string]string
	sentThink map[string]string

	// thinkingIDs 已识别的思考容器 ID（跨帧状态）。
	thinkingIDs map[string]bool

	// thinkGuard 重复思考循环保护（检测到复读后静音冗余思考，保留正文）。
	thinkGuard *ThinkingGuard
	// thinkSuppressed 复读保护已触发（思考不再转发，正文照常）。
	thinkSuppressed bool

	// conversationID / questionID 上游会话与提问 ID。
	// 客户端断连时据此发 break_stream_msg 止损（避免上游继续烧额度）。
	conversationID string
	questionID     string

	firstChunk bool
	finishSent bool
	usage      map[string]any

	// streamErr 流内业务错误（一旦置位，收尾不得再补 finish/[DONE]）。
	streamErr error
}

func newStreamConverter(model string) *streamConverter {
	return &streamConverter{
		model:       model,
		created:     time.Now().Unix(),
		sentText:    map[string]string{},
		sentThink:   map[string]string{},
		thinkingIDs: map[string]bool{},
		thinkGuard:  NewThinkingGuard(),
		firstChunk:  true,
	}
}

// writeChunk 写一帧 OpenAI SSE。
func (sc *streamConverter) writeChunk(w io.Writer, delta map[string]any, finishReason any) error {
	chunk := map[string]any{
		"id":      sc.id,
		"object":  "chat.completion.chunk",
		"created": sc.created,
		"model":   sc.model,
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         delta,
			"finish_reason": finishReason,
		}},
	}
	raw, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "data: %s\n\n", raw)
	return err
}

// writeOpenAIStreamError 写一帧 OpenAI 规范 error。
//
// 刻意**不补 [DONE]**：终止信号交给 error 帧，
// 避免客户端把失败当成正常收尾（AGENTS.md R40）。
func writeOpenAIStreamError(w io.Writer, flush func(), se *DoubaoStreamError) error {
	code := "upstream_error"
	if se.Kind() == provider.ErrSoftRate {
		code = "upstream_rate_limited"
	}
	frame := fmt.Sprintf(`{"error":{"message":%s,"type":"upstream_error","code":%s}}`,
		jsonEscape(se.Error()), jsonEscape(code))
	if _, err := fmt.Fprintf(w, "data: %s\n\n", frame); err != nil {
		return err
	}
	if flush != nil {
		flush()
	}
	return nil
}

// jsonEscape 把字符串转成 JSON 字面量。
func jsonEscape(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

// ensureRole 首次发内容前补一帧 role=assistant（OpenAI 客户端要求）。
func (sc *streamConverter) ensureRole(w io.Writer, flush func()) error {
	if !sc.firstChunk {
		return nil
	}
	sc.firstChunk = false
	if err := sc.writeChunk(w, map[string]any{"role": "assistant"}, nil); err != nil {
		return err
	}
	if flush != nil {
		flush()
	}
	return nil
}

// emitDelta 发送增量内容：直接透传并累加已发出记录。
func (sc *streamConverter) emitDelta(w io.Writer, flush func(), key, text, think string) error {
	if text == "" && think == "" {
		return nil
	}
	// ── 重复思考循环保护 ──
	//
	// 检测到复读后静音**思考**增量，但**不取消上游** —— 让模型有机会
	// 正常吐出最终正文（取消会丢掉正文，用户什么也拿不到）。
	// 正文增量照常转发。
	if think != "" && !sc.thinkSuppressed {
		if sc.thinkGuard.Observe(think) {
			sc.thinkSuppressed = true
			log.Printf("doubao: 检测到持续重复思考循环，已停止转发冗余思考（正文完整保留）")
			think = ""
		}
	}
	if text == "" && think == "" {
		return nil
	}
	if err := sc.ensureRole(w, flush); err != nil {
		return err
	}
	if think != "" {
		if err := sc.writeChunk(w, map[string]any{"reasoning_content": think}, nil); err != nil {
			return err
		}
		sc.sentThink[key] += think
		if flush != nil {
			flush()
		}
	}
	if text != "" {
		if err := sc.writeChunk(w, map[string]any{"content": text}, nil); err != nil {
			return err
		}
		sc.sentText[key] += text
		if flush != nil {
			flush()
		}
	}
	return nil
}

// emitDiff 发送全文与已发出内容的差额（is_finish 帧路径，防漏兜底）。
//
// 仅当全文确实以已发出内容为前缀且更长时才补发，避免结构变化导致错乱。
func (sc *streamConverter) emitDiff(w io.Writer, flush func(), key, text, think string) error {
	prevText := sc.sentText[key]
	prevThink := sc.sentThink[key]

	var dText, dThink string
	if len(text) > len(prevText) && strings.HasPrefix(text, prevText) {
		dText = text[len(prevText):]
	}
	if len(think) > len(prevThink) && strings.HasPrefix(think, prevThink) {
		dThink = think[len(prevThink):]
	}
	if dText == "" && dThink == "" {
		return nil
	}
	// 复读保护已触发时不补发思考全文（否则会把被静音的复读内容
	// 通过 is_finish 兜底路径整段灌回来，等于保护失效）。
	if sc.thinkSuppressed {
		dThink = ""
		if dText == "" {
			return nil
		}
	}
	if err := sc.ensureRole(w, flush); err != nil {
		return err
	}
	if dThink != "" {
		if err := sc.writeChunk(w, map[string]any{"reasoning_content": dThink}, nil); err != nil {
			return err
		}
		sc.sentThink[key] = think
		if flush != nil {
			flush()
		}
	}
	if dText != "" {
		if err := sc.writeChunk(w, map[string]any{"content": dText}, nil); err != nil {
			return err
		}
		sc.sentText[key] = text
		if flush != nil {
			flush()
		}
	}
	return nil
}

// handleFrame 处理一帧。
func (sc *streamConverter) handleFrame(w io.Writer, flush func(), payload []byte) error {
	// ── 先判流内业务错误（必须在内容解析之前）──
	//
	// 豆包会在流中途插错误帧；这类帧没有内容块，若先按普通帧解析会被静默忽略，
	// 流就会「正常收尾」——客户端以为回答结束，账号也不会被冷却（违反 R40）。
	if code, msg, ok := extractFrameErrorCode(payload); ok {
		se := &DoubaoStreamError{Code: code, Msg: msg}
		sc.streamErr = se
		if err := writeOpenAIStreamError(w, flush, se); err != nil {
			// 写失败（客户端已断开）时**仍返回业务错误**：
			// 调用方要据此冷却账号，若改成返回写错误就丢掉分类信息。
			log.Printf("doubao stream error frame write failed code=%d: %v", code, err)
		}
		return se
	}

	ev := parseDoubaoFrame(payload, sc.thinkingIDs)
	if sc.id == "" {
		sc.id = fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}

	// 捕获会话/提问 ID —— 客户端中途断连时据此停掉上游生成（止损）。
	if sc.conversationID == "" || sc.questionID == "" {
		cid, qid := extractStreamIDs(payload)
		if sc.conversationID == "" {
			sc.conversationID = cid
		}
		if sc.questionID == "" {
			sc.questionID = qid
		}
	}

	for _, d := range ev.Blocks {
		key := d.ID
		if key == "" {
			key = "#default"
		}
		var err error
		if d.Finished {
			err = sc.emitDiff(w, flush, key, d.Text, d.Think)
		} else {
			err = sc.emitDelta(w, flush, key, d.Text, d.Think)
		}
		if err != nil {
			return err
		}
	}

	if ev.Done && !sc.finishSent {
		sc.finishSent = true
		if err := sc.ensureRole(w, flush); err != nil {
			return err
		}
		if err := sc.writeChunk(w, map[string]any{}, "stop"); err != nil {
			return err
		}
		if flush != nil {
			flush()
		}
	}
	return nil
}

// Stream 实现 provider.Upstream：上游豆包 SSE → OpenAI SSE。
func (c *Client) Stream(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	fl, _ := w.(http.Flusher)
	flush := func() {
		if fl != nil {
			fl.Flush()
		}
	}

	sc := newStreamConverter(model)
	parseErr := parseSSE(r, func(payload []byte) error {
		return sc.handleFrame(w, flush, payload)
	})

	// ⚠️ 收尾必须**无条件执行**，即使上游中断（parseErr != nil）。
	// 直接 return 会让客户端永远等不到终止帧而挂住（见 AGENTS.md R36）。
	//
	// ⚠️ 但**流内业务错误除外**：那种情况下已发出 OpenAI error 帧，
	// 若再补 finish_reason:"stop" + [DONE]，就等于把失败伪装成正常收尾
	// （AGENTS.md R40，与 traework 的 SOLO 错误帧同一处置）。
	if sc.streamErr == nil {
		if !sc.finishSent {
			sc.finishSent = true
			if werr := sc.ensureRole(w, flush); werr != nil && parseErr == nil {
				parseErr = werr
			}
			if werr := sc.writeChunk(w, map[string]any{}, "stop"); werr != nil && parseErr == nil {
				parseErr = werr
			}
		}
		if _, werr := io.WriteString(w, "data: [DONE]\n\n"); werr != nil && parseErr == nil {
			parseErr = werr
		}
	}

	// ── 取消生成止损 ──
	//
	// 流**未正常完结**（客户端断连 / 上游中断 / 写下游失败）时，
	// 上游豆包仍会继续生成并继续扣额度。此时发 break_stream_msg 停掉它。
	//
	// 判据是「没走到正常收尾」：正常收尾时 finishSent 已置位且无错误。
	if !sc.finishSent || parseErr != nil {
		if acct := AuthOf(r); acct != nil {
			c.BreakStream(acct, sc.conversationID, sc.questionID)
		}
	}

	flush()
	return sc.usage, parseErr
}

// Aggregate 把上游豆包 SSE 收敛成单个 OpenAI 响应（非流式客户端用）。
//
// 规则同 Stream：增量帧累加，is_finish 帧以全文为准覆盖。
func (c *Client) Aggregate(r io.Reader, model string) (map[string]any, error) {
	var (
		id     string
		order  []string
		texts  = map[string]string{}
		thinks = map[string]string{}
		seen   = map[string]bool{}
	)
	thinkingIDs := map[string]bool{}

	err := parseSSE(r, func(payload []byte) error {
		// 非流式路径同样要识别流内业务错误：
		// 否则会返回一个「半截回答 + finish_reason=stop」的假成功响应。
		if code, msg, ok := extractFrameErrorCode(payload); ok {
			return &DoubaoStreamError{Code: code, Msg: msg}
		}
		ev := parseDoubaoFrame(payload, thinkingIDs)
		for _, d := range ev.Blocks {
			key := d.ID
			if key == "" {
				key = "#default"
			}
			if !seen[key] {
				seen[key] = true
				order = append(order, key)
			}
			if d.Finished {
				// is_finish 帧是该块权威全文，直接覆盖
				texts[key] = d.Text
				thinks[key] = d.Think
			} else {
				texts[key] += d.Text
				thinks[key] += d.Think
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if id == "" {
		id = fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}

	var fullText, fullThink strings.Builder
	for _, key := range order {
		if t := texts[key]; t != "" {
			if fullText.Len() > 0 {
				fullText.WriteString("\n")
			}
			fullText.WriteString(t)
		}
		if t := thinks[key]; t != "" {
			if fullThink.Len() > 0 {
				fullThink.WriteString("\n")
			}
			fullThink.WriteString(t)
		}
	}

	message := map[string]any{"role": "assistant", "content": fullText.String()}
	if fullThink.Len() > 0 {
		message["reasoning_content"] = fullThink.String()
	}
	return map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": "stop",
		}},
	}, nil
}
