// vision_analyze.go 豆包之眼的分析执行（非流式）。
//
// 与 chat.go 的流式视觉路径的区别：
//   - chat.go：客户端用 OpenAI 兼容的视觉请求（messages 带 image_url）
//     打 doubao/vision-xxx，走**流式**通道，与普通对话完全一致；
//   - 本文件：面板/脚本触发的**一次性**分析（给出一段完整文字），
//     不占用流式通道，实现更简单。
//
// 两者共用同一套图片上传与识图提示词逻辑。
package doubao

import (
	"context"
	"fmt"
	"strings"

	"workbuddy-api/internal/auth"
)

// VisionRequest 视觉分析请求。
type VisionRequest struct {
	// Mode 识图模式（general/ocr/ui/debug/diff/reverse_prompt/translate/extract_json）。
	Mode string
	// Images 图片 URL 列表（http(s) 直链或 data:image 内联）。
	Images []string
	// Question 用户具体问题（可选）。
	Question string
	// BaseModel 底层模型（空则用免费对话面豆包）。
	BaseModel string
}

// AnalyzeVision 对图片做一次视觉理解，返回分析文字。
func (c *Client) AnalyzeVision(a *auth.Auth, req VisionRequest) (string, error) {
	if len(req.Images) == 0 {
		return "", fmt.Errorf("请至少提供 1 张图片")
	}
	if len(req.Images) > VisionMaxImages {
		return "", fmt.Errorf("单次最多分析 %d 张图片（当前 %d 张），请分批调用",
			VisionMaxImages, len(req.Images))
	}

	// ── 1. 下载 + 上传图片 ──
	ctx := context.Background()
	imgs := make([]VisionImage, 0, len(req.Images))
	for i, u := range req.Images {
		data, name, err := c.ImageSourceFromURL(ctx, u)
		if err != nil {
			return "", fmt.Errorf("获取第 %d 张图片失败: %w", i+1, err)
		}
		img, err := c.UploadImage(a, data, name)
		if err != nil {
			return "", fmt.Errorf("上传第 %d 张图片失败: %w", i+1, err)
		}
		imgs = append(imgs, img)
	}

	// ── 2. 组装提示词 ──
	_, prompt := BuildVisionPrompt(req.Mode, req.Question, len(imgs))

	// ── 3. 选底层模型 ──
	base := strings.TrimSpace(req.BaseModel)
	if base == "" {
		base = "doubao"
	}
	p, ok := models[base]
	if !ok {
		p = models["doubao"]
	}

	// ── 4. 构造带图片块的请求体 ──
	payload, err := buildChatBodyWithImages(base, p, prompt, imgs)
	if err != nil {
		return "", err
	}

	// ── 5. 发起非流式请求（把 SSE 收敛成完整文本）──
	cookie := cookieHeader(a)
	if cookie == "" {
		return "", fmt.Errorf("豆包账号缺少会话 Cookie")
	}
	query := buildQuery(c.identity(a))
	url := c.base() + EpChat + "?" + query
	httpReq, err := newJSONRequest(ctx, url, payload, cookie)
	if err != nil {
		return "", err
	}
	resp, err := c.StreamHTTP.Do(httpReq)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		raw := readAllLimited(resp.Body, 1<<20)
		return "", fmt.Errorf("豆包视觉请求失败（HTTP %d）: %s", resp.StatusCode, truncate(string(raw), 200))
	}

	// SSE → 完整文本（用 Aggregate 收敛）。
	out, err := c.Aggregate(resp.Body, base)
	if err != nil {
		return "", err
	}
	choices, _ := out["choices"].([]any)
	if len(choices) > 0 {
		ch, _ := choices[0].(map[string]any)
		msg, _ := ch["message"].(map[string]any)
		if s, _ := msg["content"].(string); strings.TrimSpace(s) != "" {
			return s, nil
		}
	}
	return "", fmt.Errorf("豆包视觉接口未返回文本内容")
}
