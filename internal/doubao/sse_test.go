package doubao

import (
	"strings"
	"testing"
)

// ===========================================================================
// 豆包流式是**补丁式增量**：正文走 patch_op[].patch_value.content_block[]，
// 而不是 event_data.message.content。思考容器 block_type=10040，
// 父块指向已知思考容器的 10000 子块也算思考。
//
// 本文件的帧形态对齐 dsh-doubao-signin 的实测抓包。
// ===========================================================================

// TestParseFramePatchOpIncremental 补丁式增量：正文与思考分流。
func TestParseFramePatchOpIncremental(t *testing.T) {
	// 第一帧：思考容器（10040）
	frame1 := []byte(`{"patch_op":[{"patch_value":{"content_block":[{
		"block_type":10040,"block_id":"t1","parent_id":"",
		"content":{"text_block":{"text":"让我想想"}}
	}]}}]}`)
	thinking := map[string]bool{}
	ev := parseDoubaoFrame(frame1, thinking)
	if len(ev.Blocks) != 1 {
		t.Fatalf("应解析出 1 个块, got %d", len(ev.Blocks))
	}
	if ev.Blocks[0].Think != "让我想想" {
		t.Errorf("思考块未归入 Think: %+v", ev.Blocks[0])
	}
	if ev.Blocks[0].Text != "" {
		t.Errorf("思考块不应有正文: %+v", ev.Blocks[0])
	}
	if !thinking["t1"] {
		t.Error("思考容器 ID 未记入 thinkingIDs")
	}

	// 第二帧：父块指向思考容器的正文块 → 仍算思考
	frame2 := []byte(`{"patch_op":[{"patch_value":{"content_block":[{
		"block_type":10000,"block_id":"t2","parent_id":"t1",
		"content":{"text_block":{"text":"…继续想"}}
	}]}}]}`)
	ev = parseDoubaoFrame(frame2, thinking)
	if ev.Blocks[0].Think != "…继续想" {
		t.Errorf("父块指向思考容器的子块应归思考: %+v", ev.Blocks[0])
	}

	// 第三帧：独立正文块
	frame3 := []byte(`{"patch_op":[{"patch_value":{"content_block":[{
		"block_type":10000,"block_id":"a1","parent_id":"",
		"content":{"text_block":{"text":"你好"}}
	}]}}]}`)
	ev = parseDoubaoFrame(frame3, thinking)
	if ev.Blocks[0].Text != "你好" {
		t.Errorf("正文块未归入 Text: %+v", ev.Blocks[0])
	}
	if ev.Blocks[0].Think != "" {
		t.Errorf("正文块不应有思考: %+v", ev.Blocks[0])
	}
}

// TestParseFrameIsFinishFlag is_finish 块须标记 Finished（走差额补发路径）。
func TestParseFrameIsFinishFlag(t *testing.T) {
	frame := []byte(`{"patch_op":[{"patch_value":{"content_block":[{
		"block_type":10000,"block_id":"a1","parent_id":"","is_finish":true,
		"content":{"text_block":{"text":"完整全文"}}
	}]}}]}`)
	ev := parseDoubaoFrame(frame, map[string]bool{})
	if len(ev.Blocks) != 1 || !ev.Blocks[0].Finished {
		t.Fatalf("is_finish 未标记 Finished: %+v", ev.Blocks)
	}
}

// TestParseFrameEventData 次要形态：event_data.message.content。
func TestParseFrameEventData(t *testing.T) {
	frame := []byte(`{"event_data":{"content":"回答内容","content_type":1}}`)
	ev := parseDoubaoFrame(frame, map[string]bool{})
	if len(ev.Blocks) != 1 || ev.Blocks[0].Text != "回答内容" {
		t.Fatalf("event_data 形态解析失败: %+v", ev.Blocks)
	}

	// content_type=2006 → 思考内容
	frame2 := []byte(`{"event_data":{"content":"思考中","content_type":2006}}`)
	ev = parseDoubaoFrame(frame2, map[string]bool{})
	if len(ev.Blocks) != 1 || ev.Blocks[0].Think != "思考中" {
		t.Fatalf("event_data 思考形态解析失败: %+v", ev.Blocks)
	}
}

// TestParseFrameInvalidJSON 坏帧应被跳过而不是 panic。
func TestParseFrameInvalidJSON(t *testing.T) {
	ev := parseDoubaoFrame([]byte(`not json`), map[string]bool{})
	if len(ev.Blocks) != 0 {
		t.Errorf("坏帧应解析为空, got %+v", ev)
	}
}

// TestStreamConverterNoDuplication 增量帧拼接 == 全文帧（防重复，
// 对应 GLM 的 R25 同款教训：finish 帧给的是全文，不是增量）。
func TestStreamConverterNoDuplication(t *testing.T) {
	sc := newStreamConverter("doubao")
	var sb strings.Builder

	// 增量帧：逐块推字符
	frames := []string{
		`{"patch_op":[{"patch_value":{"content_block":[{"block_type":10000,"block_id":"a1","parent_id":"","content":{"text_block":{"text":"1"}}}]}}]}`,
		`{"patch_op":[{"patch_value":{"content_block":[{"block_type":10000,"block_id":"a1","parent_id":"","content":{"text_block":{"text":", 2"}}}]}}]}`,
		`{"patch_op":[{"patch_value":{"content_block":[{"block_type":10000,"block_id":"a1","parent_id":"","content":{"text_block":{"text":", 3"}}}]}}]}`,
	}
	for _, f := range frames {
		if err := sc.handleFrame(&sb, nil, []byte(f)); err != nil {
			t.Fatalf("handleFrame: %v", err)
		}
	}

	// finish 帧：全文 "1, 2, 3" —— 应**不重复**输出
	fin := `{"patch_op":[{"patch_value":{"content_block":[{"block_type":10000,"block_id":"a1","parent_id":"","is_finish":true,"content":{"text_block":{"text":"1, 2, 3"}}}]}}]}`
	if err := sc.handleFrame(&sb, nil, []byte(fin)); err != nil {
		t.Fatalf("handleFrame(finish): %v", err)
	}

	out := sb.String()
	// 拼起来的有效内容应恰好是 "1, 2, 3"（finish 帧全文不重复输出）
	got := concatContents(out)
	if got != "1, 2, 3" {
		t.Errorf("拼接内容 = %q, want %q", got, "1, 2, 3")
	}
	if strings.Count(got, "1, 2, 3") != 1 {
		t.Errorf("全文被重复输出: %q", got)
	}
}

// TestStreamConverterFinishDiffFallback 若某块从未收到增量帧，
// finish 帧的全文应被完整补发（防漏兜底）。
func TestStreamConverterFinishDiffFallback(t *testing.T) {
	sc := newStreamConverter("doubao")
	var sb strings.Builder
	fin := `{"patch_op":[{"patch_value":{"content_block":[{"block_type":10000,"block_id":"a1","parent_id":"","is_finish":true,"content":{"text_block":{"text":"完整答案"}}}]}}]}`
	if err := sc.handleFrame(&sb, nil, []byte(fin)); err != nil {
		t.Fatalf("handleFrame: %v", err)
	}
	if got := concatContents(sb.String()); got != "完整答案" {
		t.Errorf("未补发全文: %q", got)
	}
}

// TestStreamConverterEmitsDone 结束帧应带 finish_reason=stop。
func TestStreamConverterEmitsDone(t *testing.T) {
	sc := newStreamConverter("doubao")
	var sb strings.Builder
	if err := sc.handleFrame(&sb, nil, []byte(`{"event_type":2003}`)); err != nil {
		t.Fatalf("handleFrame: %v", err)
	}
	out := sb.String()
	if !strings.Contains(out, `"finish_reason":"stop"`) {
		t.Errorf("结束帧缺 finish_reason=stop: %q", out)
	}
	// R36：结束帧必须真实发出，不能靠补 [DONE] 伪装。
	if !strings.Contains(out, "data: ") {
		t.Errorf("未输出任何 SSE 帧: %q", out)
	}
}

// TestStreamConverterRoleFirst 首帧应带 role=assistant（OpenAI 客户端要求）。
func TestStreamConverterRoleFirst(t *testing.T) {
	sc := newStreamConverter("doubao")
	var sb strings.Builder
	f := `{"patch_op":[{"patch_value":{"content_block":[{"block_type":10000,"block_id":"a1","parent_id":"","content":{"text_block":{"text":"hi"}}}]}}]}`
	if err := sc.handleFrame(&sb, nil, []byte(f)); err != nil {
		t.Fatalf("handleFrame: %v", err)
	}
	if !strings.Contains(sb.String(), `"role":"assistant"`) {
		t.Errorf("首帧缺 role=assistant: %q", sb.String())
	}
}

// TestParseSSEMultilineData 多行 data 以空行分帧。
func TestParseSSEMultilineData(t *testing.T) {
	in := "event: message\ndata: {\"a\":\ndata: 1}\n\ndata: {\"b\":2}\n\n"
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
	if frames[0] != "{\"a\":\n1}" {
		t.Errorf("多行 data 拼接不对: %q", frames[0])
	}
	if frames[1] != "{\"b\":2}" {
		t.Errorf("第二帧不对: %q", frames[1])
	}
}

// concatContents 抽出所有 OpenAI 帧里的 content 拼起来（忽略 reasoning_content）。
func concatContents(sse string) string {
	var sb strings.Builder
	for _, line := range strings.Split(sse, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		chunk := strings.TrimPrefix(line, "data: ")
		// 粗略提取 "content":"..."（测试里只关心拼接结果，不做完整 JSON 解析）
		const marker = `"content":"`
		i := strings.Index(chunk, marker)
		if i < 0 {
			continue
		}
		rest := chunk[i+len(marker):]
		var out strings.Builder
		for j := 0; j < len(rest); j++ {
			if rest[j] == '\\' && j+1 < len(rest) {
				out.WriteByte(rest[j])
				j++
				out.WriteByte(rest[j])
				continue
			}
			if rest[j] == '"' {
				break
			}
			out.WriteByte(rest[j])
		}
		sb.WriteString(out.String())
	}
	return sb.String()
}
