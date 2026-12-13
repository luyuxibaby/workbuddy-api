// vision.go 「豆包之眼」——零成本免费视觉理解。
//
// # 动机
//
// 豆包的**对话面模型**（`doubao` / `doubao-expert`）本身能看图，且
// **零工作额度消耗**（0x）。而 DeepSeek / Qwen 这些纯文本模型看不了图，
// 用户只能为「读一张截图」去买个视觉 API。
//
// 本模块让**任意渠道的纯文本模型**都能复用豆包会话免费看图：
// 收到图片 → 上传到豆包 → 用免费对话面模型分析 → 把文字描述回填给调用方。
//
// # 与 DSH 的形态差异
//
// DSH 是**插件**：侧边栏画幅 + MCP 工具 `doubao_vision`。
// 本仓是**无头 API 聚合器**：没有侧边栏、没有 MCP 注册表。
//
// 故这里的落地形态是：**doubao 渠道的一个模型能力** ——
// 客户端直接用 OpenAI 兼容的视觉请求（messages 里带 image_url），
// 打到 `doubao/xxx` 上，豆包渠道负责上传图片 + 组装图片块 + 调上游。
// 这符合 OpenAI 生态习惯，Claude Code / Codex 等客户端零改造即可用。
//
// # 8 种识图模式
//
//	general          通用识图
//	ocr              高精度文字与表格提取
//	ui               UI / 视觉审查
//	debug            报错截图 / 终端日志诊断
//	diff             多图差异对比
//	reverse_prompt   反推生图提示词
//	translate        图片文字精准翻译
//	extract_json     结构化提取 JSON
//
// 模式通过**模型名后缀**指定（如 `doubao/vision-ocr`），
// 或走专门的 HTTP 端点（POST /api/doubao/vision）。
//
// # 图片块结构（对齐 dsh-doubao-signin 的 protocol.js）
//
// 图片不是塞进 text_block，而是独立的 **10052 附件块**，
// 且必须**排在文本块之前**：
//
//	{"block_type":10052,
//	 "content":{"attachment_block":{"attachments":[{
//	   "type":1,"identifier":"<uuid>",
//	   "image":{"name":"a.png","uri":"<uri>",
//	            "image_ori":{"url":"<cdn_url>","width":W,"height":H,
//	                         "format":"png","url_formats":{}}},
//	   "parse_state":0,"review_state":0}]}},
//	 "block_id":"<uuid>","parent_id":"","meta_info":[],"append_fields":[]}
//
// ⚠️ 附件块必须**独立成一条 message**（不能与文本块同 message）——
// 这是 dsh 的实测结论：同 message 时服务端会回显附件但**实际忽略**它。
package doubao

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"

	"workbuddy-api/internal/auth"
)

// 图片相关端点与常量。
const (
	// EpUploadImage 图片上传端点（返回 uri）。
	EpUploadImage = "/samantha/pages/upload_image"
	// EpGetFileURL 取上传文件访问链接（uri → CDN 直链）。
	EpGetFileURL = "/alice/message/get_file_url"

	// blockTypeImage 图片附件块类型（10052）。
	blockTypeImage = 10052

	// VisionMaxImages 单次最多分析的图片数。
	VisionMaxImages = 8

	// uploadMaxBytes 图片最大字节数（20MB）。
	uploadMaxBytes = 20 << 20
)

// VisionMode 识图模式。
type VisionMode struct {
	// ID 模式标识。
	ID string
	// Label 中文名。
	Label string
	// SystemHint 提示词（发给豆包的系统指引）。
	SystemHint string
}

// VisionModes 8 种内置识图模式（对齐 dsh-doubao-signin 的 VISION_MODES）。
var VisionModes = map[string]VisionMode{
	"general": {
		ID: "general", Label: "通用识图",
		SystemHint: "请准确、客观、结构化地描述图片中的核心内容、主体细节、文字信息和关键场景要素。只陈述画面中可见的事实，不要臆测画面外的细节。",
	},
	"ocr": {
		ID: "ocr", Label: "高精度文字与表格提取",
		SystemHint: "请逐字逐行高精度提取图片中的所有可见文字、数字、代码或表格内容，严格保持原始排版、大小写、标点与层级结构；如有表格请用 Markdown 表格输出，无法辨认处标注 [模糊]。",
	},
	"ui": {
		ID: "ui", Label: "UI / 视觉审查",
		SystemHint: "请以资深 UI/前端工程师视角审查界面截图：指出页面结构、核心文案、交互元素、视觉层级，并重点排查布局错位、文字截断/溢出、对比度不足、间距失衡或状态异常等问题，给出具体可落地的修复建议。",
	},
	"debug": {
		ID: "debug", Label: "报错截图 / 终端日志诊断",
		SystemHint: "请先完整提取截图中的报错信息、错误码、堆栈路径、命令行上下文或高亮状态，再按「1. 错误摘要 2. 可能根因（按概率排序）3. 具体排查与修复步骤」给出清晰诊断。",
	},
	"diff": {
		ID: "diff", Label: "多图差异对比",
		SystemHint: "请按顺序逐项对比上传的多张图片：列出它们在主体内容、文案、布局、配色、细节与状态上的具体差异（按「相同点 / 关键差异清单 / 综合结论」输出）。",
	},
	"reverse_prompt": {
		ID: "reverse_prompt", Label: "反推生图提示词",
		SystemHint: "你是资深 AI 绘画与电影分镜提示词专家。请仔细分析图片的主体造型、构图景别、镜头语言、光线方向、色彩基调、材质细节与艺术风格，直接输出一段高质量、可直接用于 Seedream / Muse 复刻二创的中文提示词正文（不要加多余开场白或解释）。",
	},
	"translate": {
		ID: "translate", Label: "图片文字精准翻译",
		SystemHint: "请先完整识别图片中的所有可见文字，再按原排版层级精准翻译为自然流畅的中文（若图片文字本身以中文为主，则翻译为地道英文）。对于界面按钮、专有名词、代码或数字请保留原格式与准确含义。",
	},
	"extract_json": {
		ID: "extract_json", Label: "结构化提取 JSON",
		SystemHint: "请将图片中的表格、单据、配置面板、指标卡片或清单信息精准提取为严格合法的 JSON（使用 ```json 代码块包裹），字段名清晰简洁，数值与日期保留原精度，无法辨认的值填 null，不要输出多余闲聊。",
	},
}

// LookupVisionMode 按 id 取识图模式；未知则回退 general。
func LookupVisionMode(id string) VisionMode {
	if m, ok := VisionModes[strings.ToLower(strings.TrimSpace(id))]; ok {
		return m
	}
	return VisionModes["general"]
}

// VisionModelName 生成带模式的视觉模型名（如 "vision-ocr"）。
//
// 用模型名承载模式，是为了让**现有的 OpenAI 兼容客户端**不改一行代码
// 就能用不同模式（客户端只认 model 字符串）。
func VisionModelName(mode string) string {
	return "vision-" + LookupVisionMode(mode).ID
}

// ParseVisionModel 解析模型名里的视觉模式。
//
// 支持两种写法：
//
//	doubao/vision-ocr   → 模式 ocr，底层模型 doubao（免费对话面）
//	doubao/vision-ocr@doubao-expert → 模式 ocr，底层模型 doubao-expert
//
// 没有 vision- 前缀则不是视觉模型。
func ParseVisionModel(model string) (mode string, base string, ok bool) {
	m := normalizeModel(model)
	if !strings.HasPrefix(m, "vision-") {
		return "", "", false
	}
	rest := strings.TrimPrefix(m, "vision-")
	base = "doubao"
	// @ 后缀指定底层模型。
	if i := strings.Index(rest, "@"); i >= 0 {
		base = rest[i+1:]
		rest = rest[:i]
	}
	if base == "" {
		base = "doubao"
	}
	return rest, base, true
}

// ---------------------------------------------------------------------------
// 图片附件
// ---------------------------------------------------------------------------

// VisionImage 一张待分析的图片。
type VisionImage struct {
	// URI 豆包侧资源标识（上传后得到）。
	URI string
	// CDNURL CDN 直链（上传后得到）。
	CDNURL string
	// Name 文件名。
	Name string
	// Format 图片格式（png/jpg/webp…）。
	Format string
	// Width / Height 像素尺寸。
	Width, Height int
}

// imageAttachment 附件块里的 image 结构。
type imageAttachment struct {
	Type       int    `json:"type"`
	Identifier string `json:"identifier"`
	Image      struct {
		Name     string `json:"name"`
		URI      string `json:"uri"`
		ImageOri struct {
			URL        string         `json:"url"`
			Width      int            `json:"width"`
			Height     int            `json:"height"`
			Format     string         `json:"format"`
			URLFormats map[string]any `json:"url_formats"`
		} `json:"image_ori"`
	} `json:"image"`
	ParseState  int `json:"parse_state"`
	ReviewState int `json:"review_state"`
}

// attachmentBlock 附件块内容。
type attachmentBlock struct {
	Attachments []imageAttachment `json:"attachments"`
}

// buildImageBlock 构造一个 10052 图片附件块。
func buildImageBlock(img VisionImage) contentBlock {
	var att imageAttachment
	att.Type = 1
	att.Identifier = newUUID()
	att.Image.Name = img.Name
	att.Image.URI = img.URI
	att.Image.ImageOri.URL = img.CDNURL
	att.Image.ImageOri.Width = img.Width
	att.Image.ImageOri.Height = img.Height
	att.Image.ImageOri.Format = img.Format
	att.Image.ImageOri.URLFormats = map[string]any{}

	return contentBlock{
		BlockType: blockTypeImage,
		Content: map[string]any{
			"attachment_block": attachmentBlock{Attachments: []imageAttachment{att}},
			"pc_event_block":   "",
		},
		BlockID:      newUUID(),
		ParentID:     "",
		MetaInfo:     map[string]any{},
		AppendFields: []any{},
	}
}

// ---------------------------------------------------------------------------
// 上传
// ---------------------------------------------------------------------------

// UploadImage 上传一张图片，返回豆包侧的资源标识与 CDN 直链。
//
// 流程（对齐 dsh-doubao-signin 的 uploadImageAttachment）：
//
//  1. POST /samantha/pages/upload_image（multipart）→ 得到 uri
//  2. POST /alice/message/get_file_url → uri 换 CDN 直链
//
// ⚠️ 上传端点会做**内容审核**（671020000 review failed）——
// 含敏感内容的图片会被拒，这是上游策略，不是我们的 bug。
func (c *Client) UploadImage(a *auth.Auth, data []byte, filename string) (VisionImage, error) {
	cookie := cookieHeader(a)
	if cookie == "" {
		return VisionImage{}, fmt.Errorf("豆包账号缺少会话 Cookie，无法上传参考图")
	}
	if len(data) == 0 {
		return VisionImage{}, fmt.Errorf("图片内容为空")
	}
	if len(data) > uploadMaxBytes {
		return VisionImage{}, fmt.Errorf("图片过大（%d 字节，上限 %d 字节）", len(data), uploadMaxBytes)
	}
	ext := strings.TrimPrefix(strings.ToLower(filepathExt(filename)), ".")
	if ext == "" {
		ext = "png"
	}
	if !imageExtAllowed(ext) {
		return VisionImage{}, fmt.Errorf("不支持的图片格式 %q（支持 png/jpg/jpeg/webp/gif/bmp）", ext)
	}
	mime := "image/" + ext
	if ext == "jpg" {
		mime = "image/jpeg"
	}

	// ── 1. multipart 上传 ──
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	// 必须显式给 part 写 Content-Type —— 默认是
	// application/octet-stream，上游会据此判定格式。
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition",
		fmt.Sprintf(`form-data; name="data"; filename=%q`, filename))
	hdr.Set("Content-Type", mime)
	part, err := mw.CreatePart(hdr)
	if err != nil {
		return VisionImage{}, err
	}
	if _, err := part.Write(data); err != nil {
		return VisionImage{}, err
	}
	if err := mw.WriteField("file_type", ext); err != nil {
		return VisionImage{}, err
	}
	if err := mw.Close(); err != nil {
		return VisionImage{}, err
	}

	query := buildQuery(c.identity(a))
	status, raw, err := c.do(context.Background(), http.MethodPost,
		EpUploadImage+"?"+query, cookie, map[string]string{
			"content-type": mw.FormDataContentType(),
			"referer":      Referer,
		}, body.Bytes())
	if err != nil {
		return VisionImage{}, err
	}
	if status >= 400 {
		return VisionImage{}, fmt.Errorf("豆包图片上传失败（HTTP %d）: %s", status, truncate(string(raw), 200))
	}

	var up struct {
		Code *int64 `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			URI    string `json:"uri"`
			Width  int    `json:"width"`
			Height int    `json:"height"`
		} `json:"data"`
	}
	_ = json.Unmarshal(raw, &up)
	if up.Code != nil && *up.Code != 0 {
		if *up.Code == 671020000 {
			return VisionImage{}, fmt.Errorf("豆包官方内容审核拒绝了该图片（671020000 review failed）")
		}
		return VisionImage{}, fmt.Errorf("豆包图片上传失败（code=%d）: %s", *up.Code, up.Msg)
	}
	if up.Data.URI == "" {
		return VisionImage{}, fmt.Errorf("豆包图片上传未返回资源标识: %s", truncate(string(raw), 200))
	}

	// ── 2. uri → CDN 直链 ──
	linkBody, _ := json.Marshal(map[string]any{
		"uris":         []string{up.Data.URI},
		"type":         "image",
		"format":       ext,
		"expire_second": 3600,
	})
	ls, lraw, err := c.do(context.Background(), http.MethodPost,
		EpGetFileURL+"?"+query, cookie, map[string]string{
			"content-type": "application/json",
			"referer":      Referer,
		}, linkBody)
	if err != nil {
		return VisionImage{}, err
	}
	if ls >= 400 {
		return VisionImage{}, fmt.Errorf("获取豆包图片直链失败（HTTP %d）: %s", ls, truncate(string(lraw), 200))
	}
	var link struct {
		Code *int64 `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			FileURLs []struct {
				URI     string `json:"uri"`
				MainURL string `json:"main_url"`
			} `json:"file_urls"`
		} `json:"data"`
	}
	_ = json.Unmarshal(lraw, &link)
	if link.Code != nil && *link.Code != 0 {
		return VisionImage{}, fmt.Errorf("获取豆包图片直链失败（code=%d）: %s", *link.Code, link.Msg)
	}
	if len(link.Data.FileURLs) == 0 || link.Data.FileURLs[0].MainURL == "" {
		return VisionImage{}, fmt.Errorf("豆包未返回图片直链: %s", truncate(string(lraw), 200))
	}
	uri := link.Data.FileURLs[0].URI
	if uri == "" {
		uri = up.Data.URI
	}

	w, h := up.Data.Width, up.Data.Height
	if w == 0 || h == 0 {
		w, h = imageDimensions(data)
	}
	return VisionImage{
		URI: uri, CDNURL: link.Data.FileURLs[0].MainURL,
		Name: filename, Format: ext, Width: w, Height: h,
	}, nil
}

// imageExtAllowed 报告图片扩展名是否受支持。
func imageExtAllowed(ext string) bool {
	switch ext {
	case "png", "jpg", "jpeg", "webp", "gif", "bmp":
		return true
	}
	return false
}

// filepathExt 取扩展名（不引 path/filepath 的理由：只需最后一个点号之后的部分）。
func filepathExt(name string) string {
	if i := strings.LastIndex(name, "."); i >= 0 && i < len(name)-1 {
		return name[i+1:]
	}
	return ""
}

// ---------------------------------------------------------------------------
// 提示词组装
// ---------------------------------------------------------------------------

// BuildVisionPrompt 组装发给豆包的识图提示词。
//
// 规则（对齐 dsh-doubao-signin 的 buildVisionPrompt）：
// 多图时先说明「上传了 N 张图片，请结合全部图片分析」，
// 再接模式提示词，最后接用户具体问题。
func BuildVisionPrompt(mode, question string, imageCount int) (string, string) {
	preset := LookupVisionMode(mode)
	lines := make([]string, 0, 3)
	if imageCount > 1 {
		lines = append(lines, fmt.Sprintf("我上传了 %d 张图片，请结合全部图片进行分析。", imageCount))
	}
	lines = append(lines, preset.SystemHint)
	q := strings.TrimSpace(question)
	if q != "" {
		lines = append(lines, "\n用户具体问题 / 关注重点：\n"+q)
	}
	return preset.ID, strings.Join(lines, "\n")
}

// ---------------------------------------------------------------------------
// 图片来源解析
// ---------------------------------------------------------------------------

// ImageSourceFromURL 取图片字节。
//
// 支持：http(s) 直链、data:image/...;base64 内联。
func (c *Client) ImageSourceFromURL(ctx context.Context, url string) ([]byte, string, error) {
	s := strings.TrimSpace(url)
	if s == "" {
		return nil, "", fmt.Errorf("图片 URL 为空")
	}
	if strings.HasPrefix(s, "data:image/") {
		i := strings.Index(s, ",")
		if i < 0 {
			return nil, "", fmt.Errorf("data:image 内联数据格式错误")
		}
		meta := s[:i]
		payload := s[i+1:]
		if !strings.Contains(meta, ";base64") {
			return nil, "", fmt.Errorf("data:image 只支持 base64 内联")
		}
		data, err := base64Decode(payload)
		if err != nil {
			return nil, "", fmt.Errorf("data:image base64 解码失败: %w", err)
		}
		return data, "image.png", nil
	}
	if !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
		return nil, "", fmt.Errorf("不支持的图片来源（仅支持 http(s) 直链与 data:image 内联）")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("user-agent", UA)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("下载图片失败（HTTP %d）", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, uploadMaxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > uploadMaxBytes {
		return nil, "", fmt.Errorf("图片过大（上限 %d 字节）", uploadMaxBytes)
	}
	name := "image" + extFromContentType(resp.Header.Get("Content-Type"))
	return data, name, nil
}

// extFromContentType 从 Content-Type 推扩展名。
func extFromContentType(ct string) string {
	switch {
	case strings.Contains(ct, "png"):
		return ".png"
	case strings.Contains(ct, "jpeg"), strings.Contains(ct, "jpg"):
		return ".jpg"
	case strings.Contains(ct, "webp"):
		return ".webp"
	case strings.Contains(ct, "gif"):
		return ".gif"
	case strings.Contains(ct, "bmp"):
		return ".bmp"
	}
	return ".png"
}
