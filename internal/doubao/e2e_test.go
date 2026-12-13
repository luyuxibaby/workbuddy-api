package doubao

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"workbuddy-api/internal/auth"
)

// ===========================================================================
// 端到端：用 httptest 假上游跑通「OpenAI 请求 → 豆包请求体 → 豆包 SSE →
// OpenAI SSE」全链路，验证几件光看代码看不出来的事：
//
//  1. 假上游收到的**确实是 content_block 结构**（不是字符串 content）；
//  2. 五元组三处一致（上游少一处会静默降级，故在服务端侧断言）；
//  3. 出口是 OpenAI 规范的 SSE（role 首帧 + content 增量 + finish_reason）。
// ===========================================================================

// fakeUpstream 假豆包上游。
type fakeUpstream struct {
	srv *httptest.Server
	// 收到的对话请求体（最后一次）。
	gotBody map[string]any
	// 收到的 Cookie 头。
	gotCookie string
	// 收到请求的路径。
	gotPath string
}

func newFakeUpstream(t *testing.T, sse string) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.gotPath = r.URL.Path
		f.gotCookie = r.Header.Get("cookie")
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		_ = json.Unmarshal(raw, &f.gotBody)

		switch {
		case strings.Contains(r.URL.Path, EpQuota):
			w.Header().Set("content-type", "application/json")
			io.WriteString(w, `{"code":0,"data":{"quota_remaining_amount":"9,000",
			  "window_limit_section":{"window_limit_groups":[{"name":"每日额度","window_limits":[
			    {"window_type":1,"total_amount":10000,"used_amount":1000,"remaining_amount":9000}
			  ]}]}}}`)
		case strings.Contains(r.URL.Path, EpCampaignDetail):
			w.Header().Set("content-type", "application/json")
			io.WriteString(w, `{"code":0,"data":{"tasks":[{"task_kind":"daily_signin","task_status":2,
			  "daily_checkin":{"checked_in_today":false,"continuous_days":2}}]}}`)
		case strings.Contains(r.URL.Path, EpChat):
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			io.WriteString(w, sse)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// TestEndToEndChatStream 全链路：OpenAI 请求 → 豆包 → OpenAI SSE。
func TestEndToEndChatStream(t *testing.T) {
	sse := "data: {\"patch_op\":[{\"patch_value\":{\"content_block\":[{\"block_type\":10000,\"block_id\":\"a1\",\"parent_id\":\"\",\"content\":{\"text_block\":{\"text\":\"你好\"}}}]}}]}\n\n" +
		"data: {\"patch_op\":[{\"patch_value\":{\"content_block\":[{\"block_type\":10000,\"block_id\":\"a1\",\"parent_id\":\"\",\"content\":{\"text_block\":{\"text\":\"，世界\"}}}]}}]}\n\n" +
		"data: {\"event_type\":2003}\n\n"
	fu := newFakeUpstream(t, sse)

	c := NewWithBase(fu.srv.URL)
	a := &auth.Auth{Kind: "doubao", AccessToken: "sessionid=x; sessionid_ss=y; sid_tt=z; uid_tt=uid-1", UID: "uid-1"}

	reqBody, _ := json.Marshal(map[string]any{
		"model":    "doubao",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	rc, status, raw, err := c.ChatStream(a, reqBody)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	if status != 200 {
		t.Fatalf("status = %d, body = %s", status, raw)
	}
	defer rc.Close()

	// ---- 上游侧断言 ----
	if fu.gotCookie == "" {
		t.Error("上游未收到 Cookie 头")
	}
	if !strings.Contains(fu.gotPath, EpChat) {
		t.Errorf("请求路径 = %q，应含 %q", fu.gotPath, EpChat)
	}
	msgs, _ := fu.gotBody["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("上游收到的 messages 不对: %v", fu.gotBody["messages"])
	}
	msg0, _ := msgs[0].(map[string]any)
	cbs, _ := msg0["content_block"].([]any)
	if len(cbs) != 1 {
		t.Fatalf("上游收到的 content_block 不对（应为块结构）: %v", msg0)
	}
	cb0, _ := cbs[0].(map[string]any)
	if cb0["block_type"].(float64) != 10000 {
		t.Errorf("block_type = %v, want 10000", cb0["block_type"])
	}
	// 五元组三处一致（上游侧断言）
	opt, _ := fu.gotBody["option"].(map[string]any)
	ci, _ := opt["conversation_init_ext"].(map[string]any)
	mc, _ := opt["model_config"].(map[string]any)
	ag, _ := opt["aggregate_params"].(map[string]any)
	key := ci["model_item_key"]
	if key != mc["model_item_key"] || key != ag["model_item_key"] {
		t.Errorf("五元组三处不一致: %v / %v / %v", ci["model_item_key"], mc["model_item_key"], ag["model_item_key"])
	}
	if ci["mode_id"] != ag["mode_id"] {
		t.Errorf("mode_id 不一致: %v vs %v", ci["mode_id"], ag["mode_id"])
	}
	// reasoning_effort：model_config 是 number，另两处是 string
	if _, ok := mc["reasoning_effort"].(float64); !ok {
		t.Errorf("model_config.reasoning_effort 应为 number, got %T", mc["reasoning_effort"])
	}
	if _, ok := ci["reasoning_effort"].(string); !ok {
		t.Errorf("conversation_init_ext.reasoning_effort 应为 string, got %T", ci["reasoning_effort"])
	}

	// ---- 出口侧断言：OpenAI SSE ----
	rec := httptest.NewRecorder()
	if _, err := c.Stream(rec, rc, "doubao"); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	out := rec.Body.String()
	if !strings.Contains(out, `"role":"assistant"`) {
		t.Errorf("缺少 role 首帧: %s", out)
	}
	if !strings.Contains(out, `"content":"你好"`) {
		t.Errorf("缺少正文增量: %s", out)
	}
	if !strings.Contains(out, `"content":"，世界"`) {
		t.Errorf("缺少第二段增量: %s", out)
	}
	if !strings.Contains(out, `"finish_reason":"stop"`) {
		t.Errorf("缺少 finish_reason=stop: %s", out)
	}
}

// TestEndToEndQuota 额度查询全链路。
func TestEndToEndQuota(t *testing.T) {
	fu := newFakeUpstream(t, "")
	c := NewWithBase(fu.srv.URL)
	a := &auth.Auth{Kind: "doubao", AccessToken: "sessionid=x; sessionid_ss=y; sid_tt=z; uid_tt=uid-1", UID: "uid-1"}

	remain, items, err := c.UserResourceDetail(a)
	if err != nil {
		t.Fatalf("UserResourceDetail: %v", err)
	}
	if remain != 9000 {
		t.Errorf("remain = %d, want 9000", remain)
	}
	if len(items) == 0 {
		t.Fatal("额度明细为空")
	}
	if items[0].Remain != 9000 {
		t.Errorf("明细 Remain = %d, want 9000", items[0].Remain)
	}
}

// TestEndToEndCheckinStatus 只读签到状态查询。
func TestEndToEndCheckinStatus(t *testing.T) {
	fu := newFakeUpstream(t, "")
	c := NewWithBase(fu.srv.URL)
	a := &auth.Auth{Kind: "doubao", AccessToken: "sessionid=x; sessionid_ss=y; sid_tt=z; uid_tt=uid-1", UID: "uid-1"}

	st, err := c.CheckinStatusReport(a)
	if err != nil {
		t.Fatalf("CheckinStatusReport: %v", err)
	}
	if !st.Found {
		t.Error("应识别到签到任务")
	}
	if !st.Claimable {
		t.Error("checked_in_today=false 且 task_status=2 时应判为可领")
	}
	if st.Days != 2 {
		t.Errorf("连续天数 = %d, want 2", st.Days)
	}
}

// TestEndToEndSessionDeadExpiredCookie Cookie 失效时应被分类为 ErrSessionDead。
func TestEndToEndSessionDeadExpiredCookie(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(200)
		io.WriteString(w, `{"code":710012001,"msg":"登录失效"}`)
	}))
	defer srv.Close()

	c := NewWithBase(srv.URL)
	a := &auth.Auth{Kind: "doubao", AccessToken: "sessionid=x; sessionid_ss=y; sid_tt=z; uid_tt=uid-1", UID: "uid-1"}

	_, _, err := c.UserResourceDetail(a)
	if err == nil {
		t.Fatal("期望报错")
	}
	kind := c.Classify(200, `{"code":710012001}`)
	if kind.String() != "session_dead" {
		t.Errorf("Classify = %s, want session_dead", kind)
	}
}

// TestParseSSEFromRealisticFrames 真实形态的 SSE 流（含 event 行与多行 data）。
func TestParseSSEFromRealisticFrames(t *testing.T) {
	in := "event: message\ndata: {\"patch_op\":[]}\n\n" +
		"event: message\ndata: {\"patch_op\":[{\"patch_value\":{\"content_block\":[\n" +
		"data: {\"block_type\":10000,\"block_id\":\"a1\",\"parent_id\":\"\",\"content\":{\"text_block\":{\"text\":\"ok\"}}}]}}]}\n\n"
	var frames []string
	err := parseSSE(strings.NewReader(in), func(p []byte) error {
		frames = append(frames, string(p))
		return nil
	})
	if err != nil {
		t.Fatalf("parseSSE: %v", err)
	}
	if len(frames) != 2 {
		t.Fatalf("应解析出 2 帧, got %d: %v", len(frames), frames)
	}
	thinking := map[string]bool{}
	ev := parseDoubaoFrame([]byte(frames[1]), thinking)
	if len(ev.Blocks) != 1 || ev.Blocks[0].Text != "ok" {
		t.Errorf("第二帧解析失败: %+v", ev.Blocks)
	}
}

// TestStreamConverterWithReader 端到端跑一次 Stream（用真实 bufio 读）。
func TestStreamConverterWithReader(t *testing.T) {
	sse := "data: {\"patch_op\":[{\"patch_value\":{\"content_block\":[{\"block_type\":10040,\"block_id\":\"t1\",\"parent_id\":\"\",\"content\":{\"text_block\":{\"text\":\"思考\"}}}]}}]}\n\n" +
		"data: {\"patch_op\":[{\"patch_value\":{\"content_block\":[{\"block_type\":10000,\"block_id\":\"a1\",\"parent_id\":\"\",\"content\":{\"text_block\":{\"text\":\"答案\"}}}]}}]}\n\n" +
		"data: {\"event_type\":2003}\n\n"
	fu := newFakeUpstream(t, sse)
	c := NewWithBase(fu.srv.URL)
	a := &auth.Auth{Kind: "doubao", AccessToken: "sessionid=x; sessionid_ss=y; sid_tt=z; uid_tt=uid-1", UID: "uid-1"}

	reqBody, _ := json.Marshal(map[string]any{
		"model":    "doubao",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	rc, _, _, err := c.ChatStream(a, reqBody)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	defer rc.Close()

	rec := httptest.NewRecorder()
	if _, err := c.Stream(rec, bufio.NewReader(rc), "doubao"); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	out := rec.Body.String()
	if !strings.Contains(out, `"reasoning_content":"思考"`) {
		t.Errorf("思考内容未透出: %s", out)
	}
	if !strings.Contains(out, `"content":"答案"`) {
		t.Errorf("正文未透出: %s", out)
	}
}

// ---------------------------------------------------------------------------
// 流内业务错误（R40）
// ---------------------------------------------------------------------------

// TestExtractFrameErrorCode 各种形态的错误帧识别。
func TestExtractFrameErrorCode(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		code int64
	}{
		{"顶层 code", `{"code":710012001,"msg":"登录失效"}`, 710012001},
		{"顶层 error_code", `{"error_code":1005}`, 1005},
		{"error 对象", `{"error":{"error_code":710022004,"message":"风控"}}`, 710022004},
		{"event_data 字符串", `{"event_data":"{\"code\":710022002}"}`, 710022002},
		{"event_data 对象", `{"event_data":{"code":710022002}}`, 710022002},
		{"data 字段", `{"data":{"error_detail":{"error_code":710010702}}}`, 710010702},
	}
	for _, c := range cases {
		code, _, ok := extractFrameErrorCode([]byte(c.raw))
		if !ok {
			t.Errorf("%s: 未识别出错误码", c.name)
			continue
		}
		if code != c.code {
			t.Errorf("%s: code = %d, want %d", c.name, code, c.code)
		}
	}

	// 正常帧不得误判为错误帧。
	for _, raw := range []string{
		`{"patch_op":[{"patch_value":{"content_block":[{"block_type":10000,"content":{"text_block":{"text":"hi"}}}]}}]}`,
		`{"event_type":2003}`,
		`{"code":0,"data":{}}`,
		`{"code":200}`,
		`not json`,
	} {
		if _, _, ok := extractFrameErrorCode([]byte(raw)); ok {
			t.Errorf("正常帧被误判为错误帧: %s", raw)
		}
	}
}

// TestStreamErrorInStream 流内出现错误帧时：发 error 帧、不补 [DONE]、返回可分类错误。
func TestStreamErrorInStream(t *testing.T) {
	sse := "data: {\"patch_op\":[{\"patch_value\":{\"content_block\":[{\"block_type\":10000,\"block_id\":\"a1\",\"content\":{\"text_block\":{\"text\":\"半句\"}}}]}}]}\n\n" +
		"data: {\"code\":710012001,\"msg\":\"登录失效\"}\n\n"
	fu := newFakeUpstream(t, sse)
	c := NewWithBase(fu.srv.URL)
	a := &auth.Auth{Kind: "doubao", AccessToken: "sessionid=x; sessionid_ss=y; sid_tt=z; uid_tt=uid-1", UID: "uid-1"}

	reqBody, _ := json.Marshal(map[string]any{
		"model":    "doubao",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	rc, _, _, err := c.ChatStream(a, reqBody)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	defer rc.Close()

	rec := httptest.NewRecorder()
	_, err = c.Stream(rec, bufio.NewReader(rc), "doubao")
	if err == nil {
		t.Fatal("流内业务错误应返回错误")
	}
	var se *DoubaoStreamError
	if !errors.As(err, &se) {
		t.Fatalf("错误类型 = %T, want *DoubaoStreamError", err)
	}
	if se.Code != 710012001 {
		t.Errorf("Code = %d, want 710012001", se.Code)
	}
	if se.Kind().String() != "session_dead" {
		t.Errorf("Kind = %s, want session_dead", se.Kind())
	}

	out := rec.Body.String()
	if !strings.Contains(out, `"error"`) || !strings.Contains(out, "710012001") {
		t.Errorf("未发出 OpenAI error 帧: %s", out)
	}
	if strings.Contains(out, "[DONE]") {
		t.Errorf("流内业务错误不得补 [DONE]: %s", out)
	}
	if strings.Contains(out, `"finish_reason":"stop"`) {
		t.Errorf("流内业务错误不得补 finish_reason=stop: %s", out)
	}
}

// TestStreamRateLimitError 风控码应被分类为软限流（换号重试有价值）。
func TestStreamRateLimitError(t *testing.T) {
	sse := "data: {\"code\":710022002,\"msg\":\"访问频繁\"}\n\n"
	fu := newFakeUpstream(t, sse)
	c := NewWithBase(fu.srv.URL)
	a := &auth.Auth{Kind: "doubao", AccessToken: "sessionid=x; sessionid_ss=y; sid_tt=z; uid_tt=uid-1", UID: "uid-1"}

	reqBody, _ := json.Marshal(map[string]any{
		"model":    "doubao",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	rc, _, _, err := c.ChatStream(a, reqBody)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	defer rc.Close()

	rec := httptest.NewRecorder()
	_, err = c.Stream(rec, bufio.NewReader(rc), "doubao")
	var se *DoubaoStreamError
	if !errors.As(err, &se) {
		t.Fatalf("错误类型 = %T, want *DoubaoStreamError", err)
	}
	if se.Kind().String() != "soft_rate" {
		t.Errorf("Kind = %s, want soft_rate", se.Kind())
	}
}

// TestAggregateStreamError 非流式路径同样不得把流内错误当成成功响应。
func TestAggregateStreamError(t *testing.T) {
	sse := "data: {\"patch_op\":[{\"patch_value\":{\"content_block\":[{\"block_type\":10000,\"content\":{\"text_block\":{\"text\":\"半句\"}}}]}}]}\n\n" +
		"data: {\"code\":710022004,\"msg\":\"风控\"}\n\n"
	fu := newFakeUpstream(t, sse)
	c := NewWithBase(fu.srv.URL)
	a := &auth.Auth{Kind: "doubao", AccessToken: "sessionid=x; sessionid_ss=y; sid_tt=z; uid_tt=uid-1", UID: "uid-1"}

	reqBody, _ := json.Marshal(map[string]any{
		"model":    "doubao",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	rc, _, _, err := c.ChatStream(a, reqBody)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	defer rc.Close()

	resp, err := c.Aggregate(bufio.NewReader(rc), "doubao")
	if err == nil {
		t.Fatalf("应报错，却返回了响应: %v", resp)
	}
	var se *DoubaoStreamError
	if !errors.As(err, &se) {
		t.Fatalf("错误类型 = %T, want *DoubaoStreamError", err)
	}
}
