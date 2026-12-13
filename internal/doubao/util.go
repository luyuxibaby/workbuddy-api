// util.go 少量底层小工具（避免为单个函数散落多个 import）。
package doubao

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"image"
	_ "image/gif"  // 注册 GIF 解码器（识别图片尺寸用）
	_ "image/jpeg" // 注册 JPEG 解码器
	_ "image/png"  // 注册 PNG 解码器
	"io"
	"time"
)

// randRead 读随机字节。
func randRead(b []byte) (int, error) { return rand.Read(b) }

// timeNowNano 当前纳秒时间戳。
func timeNowNano() int64 { return time.Now().UnixNano() }

// timeNowUnix 当前秒级时间戳。
func timeNowUnix() int64 { return time.Now().Unix() }

// timeNowUnixMilli 当前毫秒级时间戳（用于绕上游缓存的 `_t` 参数）。
func timeNowUnixMilli() int64 { return time.Now().UnixMilli() }

// readAllLimited 读取最多 n 字节。
func readAllLimited(r io.Reader, n int64) []byte {
	raw, _ := io.ReadAll(io.LimitReader(r, n))
	return raw
}

// base64Decode 解 base64（容忍换行与缺失的填充）。
func base64Decode(s string) ([]byte, error) {
	s = bytes.NewBufferString(s).String() // 规范化空白
	raw, err := base64.StdEncoding.DecodeString(s)
	if err == nil {
		return raw, nil
	}
	// 尝试 URL-safe / 无填充变体。
	raw, err2 := base64.RawStdEncoding.DecodeString(s)
	if err2 == nil {
		return raw, nil
	}
	raw, err3 := base64.URLEncoding.DecodeString(s)
	if err3 == nil {
		return raw, nil
	}
	raw, err4 := base64.RawURLEncoding.DecodeString(s)
	if err4 == nil {
		return raw, nil
	}
	return nil, errors.New("base64 解码失败")
}

// imageDimensions 读图片像素尺寸。
//
// 解不出来时返回 (0,0) —— 上游会用自己的默认值，
// 不影响功能（尺寸只是附件元信息）。
func imageDimensions(data []byte) (int, int) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}
