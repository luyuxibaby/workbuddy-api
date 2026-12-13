// breakstream.go 取消生成止损：客户端断连时停掉上游继续消耗额度。
//
// # 问题
//
// 流式请求下，客户端随时可能断连（用户按 Ctrl+C、IDE 取消、
// 网络抖动）。但**上游豆包仍会继续生成** —— 生成中的回答照样扣额度，
// 用户却什么都拿不到。
//
// DSH 的处置：若服务端已确认提问（拿到了 conversation_id 与
// question_id）但流未正常完结，就发一条 `break_stream_msg` 让上游停下，
// 限时 3 秒。
//
// # 请求体
//
//	{
//	  "cmd": 2240,
//	  "uplink_body": {
//	    "break_stream_msg_uplink_body": {
//	      "reply_msg_id": "<question_id>",
//	      "message_id": "",
//	      "conversation_id": "<conversation_id>",
//	      "conversation_type": 3,
//	      "break_reason": 7
//	    }
//	  },
//	  "sequence_id": "<uuid>",
//	  "channel": 2,
//	  "version": "1"
//	}
//
// # 关键约束
//
//  - **必须拿到 conversation_id 与 question_id 才能止损** —— 只有服务端
//    确认了提问，停流才有意义（否则停的是个不存在的生成）。
//  - **止损通知绝不覆盖原始错误语义** —— 它是 best-effort 的旁路动作，
//    失败静默，绝不能让「止损失败」顶替「用户取消」这个真实原因。
//  - **限时 3 秒** —— 上游不响应时不能拖住客户端的断连回收。
package doubao

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"workbuddy-api/internal/auth"
)

// breakStreamTimeout 止损请求的超时（限时 3 秒，绝不拖住断连回收）。
const breakStreamTimeout = 3 * time.Second

// numericIDRe 数字形态的会话/消息 ID。
var numericIDRe = regexp.MustCompile(`^\d+$`)

// msgIDRe 消息 ID 形态（6 位以上数字）。
var msgIDRe = regexp.MustCompile(`^\d{6,}$`)

// authReader 携带凭据的流读取器。
//
// 为什么需要它：`provider.Upstream.Stream(w, r, model)` 的签名里
// **没有账号参数** —— 流式转发拿不到凭据，就发不出止损请求
//（break_stream_msg 需要 Cookie）。
//
// 不改接口（改接口要动所有渠道 + server 层），
// 改为在 ChatStream 返回时把凭据**裹进 reader**，
// Stream 里用类型断言取回。
type authReader struct {
	io.ReadCloser
	// auth 发起本次请求的账号凭据（可能为 nil）。
	auth *auth.Auth
}

// AuthOf 从 reader 里取回凭据；不是本渠道包装的 reader 则返回 nil。
func AuthOf(r io.Reader) *auth.Auth {
	if ar, ok := r.(*authReader); ok {
		return ar.auth
	}
	return nil
}

// extractStreamIDs 从一帧上游 payload 里提取 conversation_id 与 question_id。
//
// 提取规则（对齐 dsh-doubao-signin 的 extractConversationId / extractQuestionId）：
//
//	conversation_id:
//	  - ack_client_meta.conversation_id  ← 实际用的 /chat/completion 端点的
//	    SSE_ACK 帧（**这一帧没有 event_type**，必须无条件下探）
//	  - conversation_info.conversation_id
//	  - 顶层 conversation_id
//
//	question_id:
//	  - ack_client_meta.reply_msg_id / message_id / question_id
//	  - 顶层 reply_msg_id / question_id
//	  - message_meta.message_id
//
// 只接受**纯数字**的会话 ID 与 6 位以上的消息 ID（形态校验，
// 避免把随机字符串当 ID 发出去）。
func extractStreamIDs(payload []byte) (conversationID, questionID string) {
	var raw map[string]any
	if json.Unmarshal(payload, &raw) != nil {
		return "", ""
	}

	ack, _ := raw["ack_client_meta"].(map[string]any)
	info, _ := raw["conversation_info"].(map[string]any)
	msgMeta, _ := raw["message_meta"].(map[string]any)

	for _, cand := range []any{
		ack["conversation_id"],
		info["conversation_id"],
		raw["conversation_id"],
	} {
		if s, ok := cand.(string); ok && numericIDRe.MatchString(s) {
			conversationID = s
			break
		}
	}
	for _, cand := range []any{
		ack["reply_msg_id"],
		ack["message_id"],
		ack["question_id"],
		raw["reply_msg_id"],
		raw["question_id"],
		msgMeta["message_id"],
	} {
		if s, ok := cand.(string); ok && msgIDRe.MatchString(s) {
			questionID = s
			break
		}
	}
	return conversationID, questionID
}

// BreakStream 停掉上游正在进行的生成（best-effort）。
//
// 必须在客户端断连 / 请求被取消时调用，否则上游会继续烧额度。
// 拿不到 cid/qid 时直接返回（没什么可停的）。
func (c *Client) BreakStream(a *auth.Auth, conversationID, questionID string) {
	if a == nil || conversationID == "" || questionID == "" {
		return
	}
	cookie := cookieHeader(a)
	if cookie == "" {
		return
	}
	body, err := json.Marshal(map[string]any{
		"cmd": 2240,
		"uplink_body": map[string]any{
			"break_stream_msg_uplink_body": map[string]any{
				"reply_msg_id":    questionID,
				"message_id":      "",
				"conversation_id": conversationID,
				"conversation_type": 3,
				"break_reason":    7,
			},
		},
		"sequence_id": newUUID(),
		"channel":     2,
		"version":     "1",
	})
	if err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), breakStreamTimeout)
	defer cancel()

	// 用独立的短超时 client：止损请求绝不能被主 client 的长超时拖住，
	// 也不能因为主请求已取消而失败。
	hc := &http.Client{Timeout: breakStreamTimeout}
	if c.HTTP != nil && c.HTTP.Transport != nil {
		hc.Transport = c.HTTP.Transport
	}
	url := c.base() + EpBreakStream + "?" + buildQuery(c.identity(a))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		return
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("user-agent", UA)
	req.Header.Set("origin", Origin)
	req.Header.Set("referer", Referer)
	req.Header.Set("cookie", cookie)

	resp, err := hc.Do(req)
	if err != nil {
		// 止损失败静默：绝不让它顶替原始的取消/异常语义。
		return
	}
	_ = resp.Body.Close()
}
