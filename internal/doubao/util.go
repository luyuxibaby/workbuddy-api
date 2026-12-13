// util.go 少量底层小工具（避免为单个函数散落多个 import）。
package doubao

import (
	"crypto/rand"
	"io"
	"time"
)

// randRead 读随机字节。
func randRead(b []byte) (int, error) { return rand.Read(b) }

// timeNowNano 当前纳秒时间戳。
func timeNowNano() int64 { return time.Now().UnixNano() }

// timeNowUnix 当前秒级时间戳。
func timeNowUnix() int64 { return time.Now().Unix() }

// readAllLimited 读取最多 n 字节。
func readAllLimited(r io.Reader, n int64) []byte {
	raw, _ := io.ReadAll(io.LimitReader(r, n))
	return raw
}
