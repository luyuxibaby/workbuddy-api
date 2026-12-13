// chat.go OpenAI 请求 → 豆包请求的转换。
//
// # 请求体形态（**只认 content_block 块结构**）
//
// 早先用 `messages[].content` 字符串 + `completion_option` 形态，
// 豆包网关一律回 710020202 common invalid param —— 它只认块结构。
//
// 块结构形如：
//
//	{"messages":[{"local_message_id":"<uuid>","message_status":0,
//	  "content_block":[
//	    {"block_type":10000,"content":{"text_block":{"text":"你好"}},
//	     "block_id":"<uuid>","parent_id":"","meta_info":{},"append_fields":[]}
//	  ]}]}
//
// # 形态四元组与五元组的一致性约束（**最易踩坑**）
//
// 形态四元组 = mode_id / agent_mode / conversation_mode / reasoning_effort。
// 客户端切换模型时这四个**一起**变；只改一个会让上游按错的形态应答。
//
// 五元组 = model_item_key + reasoning_effort + mode_id + conversation_mode +
// agent_mode，必须在**三处**一致：
//
//	option.conversation_init_ext  { model_item_key, reasoning_effort, mode_id }
//	option.model_config           { model_item_key, reasoning_effort(number), model_extra_params }
//	option.aggregate_params       { model_item_key, reasoning_effort, conversation_mode, mode_id, agent_mode }
//
// 并镜像到 option / ext。服务端会读其中**任意一份**，缺任何一个都会
// **静默降级**成普通对话面模型 —— 这正是"工作模型出了点问题"的根因。
//
// # 会话处理
//
// 豆包**服务端记住历史**：有 conversation_id 时只发最后一个 assistant 回复
// 之后的增量消息；无会话时压平全部历史（配合无痕模式）。
package doubao

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/provider"
)

// newUUID 生成一个 UUID v4 形态的随机标识（local_message_id / block_id 用）。
//
// 用 crypto/rand 而非 time+计数器：这些 id 会被上游当作幂等键，
// 重复的 id 可能导致上一轮的块被复用。
func newUUID() string {
	var b [16]byte
	if _, err := randRead(b[:]); err != nil {
		// crypto/rand 失败是极罕见事件（OS 熵源故障）；退化为时间戳派生的
		// 伪随机串仍能保证同一请求内唯一（幂等键的要求）。
		return fmt.Sprintf("%d-%d", timeNowNano(), len(b))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// textBlock 正文块类型。
const blockTypeText = 10000

// doubaoMessage 豆包消息。
type doubaoMessage struct {
	LocalMessageID string        `json:"local_message_id"`
	ContentBlock   []contentBlock `json:"content_block"`
	MessageStatus  int           `json:"message_status"`
}

// contentBlock 内容块。
type contentBlock struct {
	BlockType   int            `json:"block_type"`
	Content     map[string]any `json:"content"`
	BlockID     string         `json:"block_id"`
	ParentID    string         `json:"parent_id"`
	MetaInfo    map[string]any `json:"meta_info,omitempty"`
	AppendFields []any         `json:"append_fields"`
	ExtraInfo   map[string]any `json:"extra_info,omitempty"`
}

// chatRequest 豆包对话请求体。
type chatRequest struct {
	ConversationID string           `json:"conversation_id"`
	ClientMeta     clientMeta       `json:"client_meta"`
	Messages       []doubaoMessage  `json:"messages"`
	Option         chatOption       `json:"option"`
	UserContext    []any            `json:"user_context"`
	Ext            map[string]any   `json:"ext"`
}

// clientMeta 客户端元信息。
type clientMeta struct {
	LocalConversationID string `json:"local_conversation_id"`
	ConversationID      string `json:"conversation_id"`
	BotID               string `json:"bot_id"`
	LastSectionID       string `json:"last_section_id"`
	LastMessageIndex    any    `json:"last_message_index"`
}

// chatOption 对话选项（五元组三处一致性所在）。
type chatOption struct {
	AgentMode       int                    `json:"agent_mode"`
	NeedDeepThink   int                    `json:"need_deep_think"`
	SceneType       int                    `json:"scene_type"`
	NeedCreateConv  bool                   `json:"need_create_conversation"`
	ConvInitOption  map[string]any         `json:"conversation_init_option"`
	ConvInitExt     map[string]any         `json:"conversation_init_ext"`
	SSERecvOptions  map[string]any         `json:"sse_recv_event_options"`
	SupportLazy     bool                   `json:"support_lazy_fetch_stream"`
	IsOldUser       bool                   `json:"is_old_user"`
	MentionSkill    string                 `json:"mention_skill_list"`
	MentionPlugin   string                 `json:"mention_plugin_list"`
	MentionExt      string                 `json:"mention_ext"`
	ModelConfig     map[string]any         `json:"model_config"`
	AggregateParams map[string]any         `json:"aggregate_params"`
	RecoveryOption  map[string]any         `json:"recovery_option"`
	ConversationMode int                   `json:"conversation_mode"`
	UniqueKey       string                 `json:"unique_key"`
}

// buildChatBody 由客户端请求构造豆包请求体。
//
// model 为客户端请求的原始模型名（含 channel/ 前缀，server 层已剥离的也有）。
// profile 为模型形态档案。
func buildChatBody(model string, p Profile, messages []any, hasConversation bool, conversationID string) ([]byte, error) {
	prompt, err := flattenMessages(messages)
	if err != nil {
		return nil, err
	}

	blocks := []contentBlock{{
		BlockType: blockTypeText,
		Content: map[string]any{
			"text_block": map[string]any{
				"text":         prompt,
				"icon_url":     "",
				"icon_url_dark": "",
				"summary":      "",
			},
			"pc_event_block": "",
		},
		BlockID:      newUUID(),
		ParentID:     "",
		MetaInfo:     map[string]any{},
		AppendFields: []any{},
		ExtraInfo:    map[string]any{},
	}}

	effort := strconv.Itoa(p.Effort)
	convID := ""
	if hasConversation {
		convID = conversationID
	}

	req := chatRequest{
		ConversationID: convID,
		ClientMeta: clientMeta{
			LocalConversationID: "local_" + strings.ReplaceAll(newUUID(), "-", "")[:16],
			ConversationID:      convID,
			BotID:               DefaultBotId,
			LastSectionID:       "",
			LastMessageIndex:    nil,
		},
		Messages: []doubaoMessage{{
			LocalMessageID: newUUID(),
			ContentBlock:   blocks,
			MessageStatus:  0,
		}},
		Option: chatOption{
			AgentMode:      p.AgentMode,
			NeedDeepThink:  p.DeepThink,
			SceneType:      0,
			NeedCreateConv: !hasConversation,
			ConvInitOption: map[string]any{"need_ack_conversation": true},
			ConvInitExt: map[string]any{
				"model_item_key":   p.ItemKey,
				"reasoning_effort": effort,
				"mode_id":          strconv.Itoa(p.ModeID),
			},
			SSERecvOptions: map[string]any{"support_chunk_delta": true},
			SupportLazy:    true,
			IsOldUser:      true,
			MentionSkill:   "[]",
			MentionPlugin:  "[]",
			MentionExt:     "[{}]",
			ModelConfig: map[string]any{
				"model_item_key":    p.ItemKey,
				"model_extra_params": p.ExtraParams,
				// effort 在 model_config 里是 number，另两处是 string
				"reasoning_effort": p.Effort,
			},
			AggregateParams: map[string]any{
				"mention_skill_list": "[]",
				"mention_plugin_list": "[]",
				"mention_ext":         "[{}]",
				"conversation_mode":   strconv.Itoa(p.ConvMode),
				"mode_id":             strconv.Itoa(p.ModeID),
				"model_item_key":      p.ItemKey,
				"agent_mode":          strconv.Itoa(p.AgentMode),
				"reasoning_effort":    effort,
				"provider_id":         "",
			},
			RecoveryOption: map[string]any{
				"is_recovery":             false,
				"req_create_time_sec":     timeNowUnix(),
				"append_sse_event_scene": 0,
			},
			ConversationMode: p.ConvMode,
			UniqueKey:        newUUID(),
		},
		UserContext: []any{},
		Ext: map[string]any{
			"agent_mode":                 strconv.Itoa(p.AgentMode),
			"use_deep_think":             strconv.Itoa(p.DeepThink),
			"sub_conv_firstmet_type":     "1",
			"collection_id":              "",
			"is_finish":                  "1",
			"conversation_init_option":   "{\"need_ack_conversation\":true}",
			"commerce_credit_config_enable": "0",
		},
	}
	return json.Marshal(req)
}

// buildChatPayload 构造豆包请求体（含视觉分支）。
//
// 视觉分支：消息里带 image_url 时，先把图片下载并上传到豆包，
// 再组装成 10052 附件块（独立成一条 message，排在文本之前）。
func (c *Client) buildChatPayload(a *auth.Auth, model string, p Profile, messages []any) ([]byte, error) {
	// 视觉模式：从模型名解析（vision-ocr / vision-ui …）。
	mode, baseModel, isVision := ParseVisionModel(model)
	if isVision {
		if bp, ok := models[baseModel]; ok {
			p = bp
		}
		imgs, question, err := c.collectImages(a, messages)
		if err != nil {
			return nil, err
		}
		if len(imgs) == 0 {
			return nil, &provider.Error{
				Kind: provider.ErrBadParams, Status: 400,
				Msg: fmt.Sprintf("doubao: 模型 %q 需要至少 1 张图片（messages 里带 image_url 即可）", model),
			}
		}
		_, prompt := BuildVisionPrompt(mode, question, len(imgs))
		return buildChatBodyWithImages(model, p, prompt, imgs)
	}

	// 非视觉分支：若客户端仍带了图片，提示用视觉模型（避免静默丢图）。
	if hasImageContent(messages) {
		return nil, &provider.Error{
			Kind: provider.ErrBadParams, Status: 400,
			Msg: fmt.Sprintf("doubao: 模型 %q 不支持图片输入，请改用 doubao/%s（豆包之眼）",
				model, VisionModelName("general")),
		}
	}
	return buildChatBody(model, p, messages, false, "")
}

// hasImageContent 报告消息里是否含图片。
func hasImageContent(messages []any) bool {
	for _, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		parts, ok := m["content"].([]any)
		if !ok {
			continue
		}
		for _, item := range parts {
			p, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch t, _ := p["type"].(string); t {
			case "image_url", "input_image":
				return true
			}
		}
	}
	return false
}

// collectImages 从消息里收集图片 URL 与用户问题文本。
func (c *Client) collectImages(a *auth.Auth, messages []any) ([]VisionImage, string, error) {
	var urls []string
	var question strings.Builder
	for _, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		parts, ok := m["content"].([]any)
		if !ok {
			if s, ok := m["content"].(string); ok && role == "user" {
				question.WriteString(s)
				question.WriteString("\n")
			}
			continue
		}
		for _, item := range parts {
			p, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch t, _ := p["type"].(string); t {
			case "image_url", "input_image":
				if u := imageURLOf(p); u != "" {
					urls = append(urls, u)
				}
			case "text", "input_text":
				if s, _ := p["text"].(string); s != "" && role != "system" {
					question.WriteString(s)
					question.WriteString("\n")
				}
			}
		}
	}
	if len(urls) == 0 {
		return nil, "", nil
	}
	if len(urls) > VisionMaxImages {
		return nil, "", fmt.Errorf("单次最多分析 %d 张图片（当前 %d 张），请分批调用",
			VisionMaxImages, len(urls))
	}

	ctx := context.Background()
	out := make([]VisionImage, 0, len(urls))
	for i, u := range urls {
		data, name, err := c.ImageSourceFromURL(ctx, u)
		if err != nil {
			return nil, "", fmt.Errorf("获取第 %d 张图片失败: %w", i+1, err)
		}
		img, err := c.UploadImage(a, data, name)
		if err != nil {
			return nil, "", fmt.Errorf("上传第 %d 张图片失败: %w", i+1, err)
		}
		out = append(out, img)
	}
	return out, strings.TrimSpace(question.String()), nil
}

// imageURLOf 从内容块里取图片 URL。
//
// 兼容两种形态：
//
//	{"type":"image_url","image_url":{"url":"..."}}
//	{"type":"input_image","image_url":"..."}
func imageURLOf(p map[string]any) string {
	if iu, ok := p["image_url"].(map[string]any); ok {
		if s, _ := iu["url"].(string); s != "" {
			return s
		}
	}
	if s, ok := p["image_url"].(string); ok && s != "" {
		return s
	}
	if s, ok := p["url"].(string); ok && s != "" {
		return s
	}
	return ""
}

// buildChatBodyWithImages 构造带图片附件的豆包请求体。
//
// ⚠️ 附件块必须**独立成一条 message**（不能与文本块同 message）——
// dsh 的实测结论：同 message 时服务端会回显附件但**实际忽略**它。
func buildChatBodyWithImages(model string, p Profile, prompt string, imgs []VisionImage) ([]byte, error) {
	base, err := buildChatBody(model, p, []any{map[string]any{
		"role":    "user",
		"content": prompt,
	}}, false, "")
	if err != nil {
		return nil, err
	}
	var req chatRequest
	if err := json.Unmarshal(base, &req); err != nil {
		return nil, err
	}

	// 附件 message（在前）。
	blocks := make([]contentBlock, 0, len(imgs))
	for _, img := range imgs {
		blocks = append(blocks, buildImageBlock(img))
	}
	imgMsg := doubaoMessage{
		LocalMessageID: newUUID(),
		ContentBlock:   blocks,
		MessageStatus:  0,
	}
	// 文本 message（在后）。
	txtMsg := doubaoMessage{
		LocalMessageID: newUUID(),
		ContentBlock: []contentBlock{{
			BlockType: blockTypeText,
			Content: map[string]any{
				"text_block": map[string]any{
					"text": prompt, "icon_url": "", "icon_url_dark": "", "summary": "",
				},
				"pc_event_block": "",
			},
			BlockID:      newUUID(),
			ParentID:     "",
			MetaInfo:     map[string]any{},
			AppendFields: []any{},
			ExtraInfo:    map[string]any{},
		}},
		MessageStatus: 0,
	}
	req.Messages = []doubaoMessage{imgMsg, txtMsg}
	return json.Marshal(req)
}

// flattenMessages 把 OpenAI 消息列表压平成单个 prompt 文本。
//
// 豆包的 content_block 结构**一个消息只放一个 text_block**，
// 且历史由服务端记住（新会话时压平全部历史）。
//
// 角色标记沿用各渠道惯例（<|user|> / <|assistant|> / <|system|>）。
func flattenMessages(msgs []any) (string, error) {
	var sb strings.Builder
	for _, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		text := extractText(m["content"])
		if text == "" {
			continue
		}
		switch role {
		case "system":
			sb.WriteString("<|system|>\n")
		case "assistant":
			sb.WriteString("<|assistant|>\n")
		default:
			sb.WriteString("<|user|>\n")
		}
		sb.WriteString(text)
		sb.WriteString("\n")
	}
	if sb.Len() == 0 {
		return "", fmt.Errorf("doubao: 请求没有可用的文本消息")
	}
	return sb.String(), nil
}

// extractText 从 OpenAI content 提取纯文本（content 可能是字符串或分段数组）。
func extractText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var sb strings.Builder
		for _, item := range c {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := m["type"].(string); t != "text" {
				continue
			}
			if s, _ := m["text"].(string); s != "" {
				sb.WriteString(s)
				sb.WriteString("\n")
			}
		}
		return sb.String()
	}
	return ""
}

// newJSONRequest 构造一个带豆包标准头部的 JSON POST 请求。
func newJSONRequest(ctx context.Context, url string, payload []byte, cookie string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("user-agent", UA)
	req.Header.Set("accept", "text/event-stream, application/json;q=0.9, */*;q=0.8")
	req.Header.Set("accept-language", "zh-CN,zh;q=0.9")
	req.Header.Set("origin", Origin)
	req.Header.Set("referer", Referer)
	req.Header.Set("cookie", cookie)
	return req, nil
}

// ChatStream 把客户端 OpenAI 请求转成豆包格式并转发，返回上游 SSE 流。
func (c *Client) ChatStream(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
	ctx, cancel := context.WithCancel(context.Background())

	cookie, err := ensureCredential(a)
	if err != nil {
		cancel()
		return nil, 0, nil, err
	}
	ready := checkCookie(cookie)
	if !ready.OK {
		cancel()
		return nil, 0, nil, &provider.Error{
			Kind: provider.ErrSessionDead, Status: 401,
			Msg: fmt.Sprintf("豆包会话 Cookie 缺核心字段（%s），请重新扫码登录",
				strings.Join(missingCore(ready.Missing), ", ")),
		}
	}

	var req struct {
		Model    string `json:"model"`
		Messages []any  `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		cancel()
		return nil, 0, nil, fmt.Errorf("doubao: 解析请求体失败: %w", err)
	}

	p, ok := Lookup(req.Model)
	if !ok && !IsSmartModel(req.Model) {
		cancel()
		return nil, 0, nil, &provider.Error{
			Kind: provider.ErrBadParams, Status: 400,
			Msg: fmt.Sprintf("doubao: 不支持的模型 %q", normalizeModel(req.Model)),
		}
	}

	// ── 智能路由（doubao/smart）──
	//
	// 虚拟模型不是上游真实模型，须先决策出底层模型再构造请求体。
	// 决策依据含「剩余额度水位」，故放在这里（能拿到账号的额度），
	// 而不是放进 Lookup —— 那是纯函数、不该发网络请求。
	if IsSmartModel(req.Model) {
		decision := c.routeSmart(a, req.Messages)
		target, found := models[decision.Model]
		if !found {
			// 决策出的模型不在静态表 —— 理论上不会发生（决策只用表内模型名），
			// 但兜底成免费对话面模型，绝不因内部问题让请求失败。
			target = models["doubao"]
		}
		p = target
	}

	payload, err := c.buildChatPayload(a, req.Model, p, req.Messages)
	if err != nil {
		cancel()
		return nil, 0, nil, err
	}

	url := c.base() + EpChat + "?" + buildQuery(c.identity(a))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		cancel()
		return nil, 0, nil, err
	}
	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("user-agent", UA)
	httpReq.Header.Set("accept", "text/event-stream, application/json;q=0.9, */*;q=0.8")
	httpReq.Header.Set("accept-language", "zh-CN,zh;q=0.9")
	httpReq.Header.Set("origin", Origin)
	httpReq.Header.Set("referer", Referer)
	httpReq.Header.Set("cookie", cookie)

	// ⚠️ 流式请求必须用 StreamHTTP（**无 Client.Timeout**），
	// 否则长回答会被整体超时掐断且无终止帧（见 AGENTS.md R35）。
	hc := c.HTTP
	if c.StreamHTTP != nil {
		hc = c.StreamHTTP
	}
	resp, err := hc.Do(httpReq)
	if err != nil {
		cancel()
		return nil, 0, nil, err
	}
	if resp.StatusCode >= 400 {
		cancel()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		return nil, resp.StatusCode, raw, nil
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "text/event-stream") {
		cancel()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		// 上游把业务错误码放在 JSON body 里（HTTP 仍 200），此时
		// Content-Type 不是 text/event-stream。必须读 body 判错误码，
		// 否则「登录失效」会被当成 502 传输错误，账号不进冷却。
		if code, ok := envelopeCode(raw); ok && code != 0 {
			return nil, http.StatusBadRequest, raw, nil
		}
		return nil, http.StatusBadGateway, raw, nil
	}
	// 成功分支：cancel 所有权交给 idle.Monitor（其 Close 会 cancel）。
	//
	// 包一层 authReader 把凭据带进 Stream —— 流式转发中断时需要凭据
	// 发 break_stream_msg 止损（provider.Upstream.Stream 签名里没有账号）。
	return &authReader{
		ReadCloser: c.idleMonitor(resp.Body, cancel),
		auth:       a,
	}, resp.StatusCode, nil, nil
}

// missingCore 从缺失列表里筛出核心字段（用于错误提示）。
func missingCore(missing []string) []string {
	var out []string
	for _, name := range CoreCookieNames {
		for _, m := range missing {
			if m == name {
				out = append(out, name)
				break
			}
		}
	}
	return out
}
