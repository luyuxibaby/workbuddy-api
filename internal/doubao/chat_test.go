package doubao

import (
	"encoding/json"
	"strings"
	"testing"
)

// ===========================================================================
// 本文件锁死豆包协议的三个高危点（错一个就是「静默降级」而不是报错）：
//
//	1. 五元组必须在**三处**一致：conversation_init_ext / model_config /
//	   aggregate_params。缺任一处上游会静默降级（不报错、只是模型不对）。
//	2. reasoning_effort 在 model_config 里是 **number**，另两处是 **string**。
//	3. 请求体只认 content_block 块结构（block_type=10000 的 text_block），
//	   字符串形态的 content 会回 710020202。
// ===========================================================================

// TestBuildChatBodyFiveTupleConsistency 五元组三处一致性。
func TestBuildChatBodyFiveTupleConsistency(t *testing.T) {
	p, ok := Lookup("doubao")
	if !ok {
		t.Fatal("Lookup(doubao) 未命中")
	}
	msgs := []any{map[string]any{"role": "user", "content": "你好"}}
	raw, err := buildChatBody("doubao", p, msgs, false, "")
	if err != nil {
		t.Fatalf("buildChatBody: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	opt, _ := doc["option"].(map[string]any)
	if opt == nil {
		t.Fatal("option 缺失")
	}
	convInitExt, _ := opt["conversation_init_ext"].(map[string]any)
	modelCfg, _ := opt["model_config"].(map[string]any)
	aggParams, _ := opt["aggregate_params"].(map[string]any)
	if convInitExt == nil || modelCfg == nil || aggParams == nil {
		t.Fatalf("三处元信息缺失: conv=%v model=%v agg=%v", convInitExt, modelCfg, aggParams)
	}

	// model_item_key 三处必须完全一致
	key := p.ItemKey
	for name, m := range map[string]map[string]any{
		"conversation_init_ext": convInitExt,
		"model_config":          modelCfg,
		"aggregate_params":      aggParams,
	} {
		if got, _ := m["model_item_key"].(string); got != key {
			t.Errorf("%s.model_item_key = %q, want %q", name, got, key)
		}
	}

	// mode_id：conv/agg 是 string，model_config 无此项
	for name, m := range map[string]map[string]any{
		"conversation_init_ext": convInitExt,
		"aggregate_params":      aggParams,
	} {
		if got, _ := m["mode_id"].(string); got != itoa(p.ModeID) {
			t.Errorf("%s.mode_id = %q, want %d", name, got, p.ModeID)
		}
	}

	// agent_mode：agg 是 string，ext 里另有一份
	if got, _ := aggParams["agent_mode"].(string); got != itoa(p.AgentMode) {
		t.Errorf("aggregate_params.agent_mode = %q, want %d", got, p.AgentMode)
	}
	// conversation_mode：agg 是 string，顶层 option 是 number
	if got, _ := aggParams["conversation_mode"].(string); got != itoa(p.ConvMode) {
		t.Errorf("aggregate_params.conversation_mode = %q, want %d", got, p.ConvMode)
	}
	if got, _ := opt["conversation_mode"].(float64); int(got) != p.ConvMode {
		t.Errorf("option.conversation_mode = %v, want %d", got, p.ConvMode)
	}

	// reasoning_effort：conv/agg 是 string，model_config 是 number
	if got, _ := convInitExt["reasoning_effort"].(string); got != itoa(p.Effort) {
		t.Errorf("conversation_init_ext.reasoning_effort = %q, want %d", got, p.Effort)
	}
	if got, _ := aggParams["reasoning_effort"].(string); got != itoa(p.Effort) {
		t.Errorf("aggregate_params.reasoning_effort = %q, want %d", got, p.Effort)
	}
	if got, _ := modelCfg["reasoning_effort"].(float64); int(got) != p.Effort {
		t.Errorf("model_config.reasoning_effort = %v (%T), want number %d", got, got, p.Effort)
	}
}

// TestBuildChatBodyContentBlockStructure 请求体只认 content_block 块结构。
func TestBuildChatBodyContentBlockStructure(t *testing.T) {
	p, _ := Lookup("doubao")
	msgs := []any{map[string]any{"role": "user", "content": "hi"}}
	raw, err := buildChatBody("doubao", p, msgs, false, "")
	if err != nil {
		t.Fatalf("buildChatBody: %v", err)
	}
	var doc struct {
		Messages []struct {
			ContentBlock []struct {
				BlockType int `json:"block_type"`
				Content   struct {
					TextBlock struct {
						Text string `json:"text"`
					} `json:"text_block"`
				} `json:"content"`
			} `json:"content_block"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	if len(doc.Messages) != 1 || len(doc.Messages[0].ContentBlock) != 1 {
		t.Fatalf("messages/content_block 结构不对: %+v", doc.Messages)
	}
	blk := doc.Messages[0].ContentBlock[0]
	if blk.BlockType != blockTypeText {
		t.Errorf("block_type = %d, want %d", blk.BlockType, blockTypeText)
	}
	if blk.Content.TextBlock.Text == "" {
		t.Error("text_block.text 为空")
	}
}

// TestBuildChatBodyFlattensHistory 无会话时压平全部历史。
func TestBuildChatBodyFlattensHistory(t *testing.T) {
	p, _ := Lookup("doubao")
	msgs := []any{
		map[string]any{"role": "system", "content": "你是一个助手"},
		map[string]any{"role": "user", "content": "第一问"},
		map[string]any{"role": "assistant", "content": "第一答"},
		map[string]any{"role": "user", "content": "第二问"},
	}
	raw, err := buildChatBody("doubao", p, msgs, false, "")
	if err != nil {
		t.Fatalf("buildChatBody: %v", err)
	}
	var doc struct {
		Messages []struct {
			ContentBlock []struct {
				Content struct {
					TextBlock struct {
						Text string `json:"text"`
					} `json:"text_block"`
				} `json:"content"`
			} `json:"content_block"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	text := doc.Messages[0].ContentBlock[0].Content.TextBlock.Text
	for _, want := range []string{"你是一个助手", "第一问", "第一答", "第二问"} {
		if !strings.Contains(text, want) {
			t.Errorf("压平后缺少 %q: %q", want, text)
		}
	}
}

// TestBuildChatBodyWithConversation 带会话时不新建会话。
func TestBuildChatBodyWithConversation(t *testing.T) {
	p, _ := Lookup("doubao")
	msgs := []any{map[string]any{"role": "user", "content": "hi"}}
	raw, err := buildChatBody("doubao", p, msgs, true, "conv-123")
	if err != nil {
		t.Fatalf("buildChatBody: %v", err)
	}
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	if doc["conversation_id"] != "conv-123" {
		t.Errorf("conversation_id = %v, want conv-123", doc["conversation_id"])
	}
	opt, _ := doc["option"].(map[string]any)
	if needCreate, _ := opt["need_create_conversation"].(bool); needCreate {
		t.Error("带会话时 need_create_conversation 应为 false")
	}
}

// TestFlattenMessagesStringContent 字符串形态的 content 也要能用。
func TestFlattenMessagesStringContent(t *testing.T) {
	out, err := flattenMessages([]any{
		map[string]any{"role": "user", "content": "hello"},
	})
	if err != nil {
		t.Fatalf("flattenMessages: %v", err)
	}
	if !strings.Contains(out, "hello") {
		t.Errorf("字符串 content 未透传: %q", out)
	}
}

// TestFlattenMessagesArrayContent 多模态数组形态应被拒绝或降级，
// 豆包网页版只收文本（前端已知能力边界）。
func TestFlattenMessagesArrayContent(t *testing.T) {
	out, err := flattenMessages([]any{
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "看图"},
		}},
	})
	if err != nil {
		t.Fatalf("flattenMessages: %v", err)
	}
	if !strings.Contains(out, "看图") {
		t.Errorf("数组 content 中的文本未提取: %q", out)
	}
}

// TestModelsTableConsistency 模型表自检：每个模型五元组齐全。
func TestModelsTableConsistency(t *testing.T) {
	models := StaticModels()
	if len(models) == 0 {
		t.Fatal("模型表为空")
	}
	for _, m := range models {
		p, ok := Lookup(m.ID)
		if !ok {
			t.Errorf("StaticModels 中的 %s 在 Lookup 里查不到", m.ID)
			continue
		}
		if p.ModeID == 0 || p.AgentMode == 0 || p.ConvMode == 0 {
			t.Errorf("%s 五元组有零值: %+v", m.ID, p)
		}
		if p.ItemKey == "" {
			t.Errorf("%s 缺 itemKey", m.ID)
		}
	}
}

// itoa 便捷转换（测试内避免 import strconv 冲突）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
