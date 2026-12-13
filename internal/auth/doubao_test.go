package auth

import (
	"os"
	"path/filepath"
	"testing"
)

// TestLoadDoubaoDir 豆包凭证目录加载。
//
// 豆包凭据的特别之处：accessToken 字段承载的是**整条会话 Cookie 串**
// （不是 token），因此：
//   - 必须非空（Parse 的常规校验即可，不需要放宽解析器）；
//   - 无 refresh 端点 → refreshToken 恒空；
//   - domain 缺省时补 doubao.com。
func TestLoadDoubaoDir(t *testing.T) {
	dir := t.TempDir()
	cookie := "sessionid=a; sessionid_ss=b; sid_tt=c; uid_tt=uid-1"
	doc := `{"auth":{"accessToken":"` + cookie + `","domain":"doubao.com","expiresAt":4102444800},"account":{"uid":"uid-1","nickname":"豆包用户"}}`
	if err := os.WriteFile(filepath.Join(dir, "doubao-uid-1.json"), []byte(doc), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	// 别的渠道的文件不应被加载
	other := `{"auth":{"accessToken":"x","expiresAt":1},"account":{"uid":"other"}}`
	os.WriteFile(filepath.Join(dir, "glm-other.json"), []byte(other), 0o600)
	// 坏文件应被跳过而不整体失败
	os.WriteFile(filepath.Join(dir, "doubao-bad.json"), []byte("not json"), 0o600)

	list, err := LoadDoubaoDir(dir)
	if err != nil {
		t.Fatalf("LoadDoubaoDir: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("应加载 1 个豆包账号, got %d: %+v", len(list), list)
	}
	a := list[0]
	if a.Kind != "doubao" {
		t.Errorf("Kind = %q, want doubao", a.Kind)
	}
	if a.UID != "uid-1" {
		t.Errorf("UID = %q, want uid-1", a.UID)
	}
	if a.AccessToken != cookie {
		t.Errorf("AccessToken 应还原为整条 Cookie 串, got %q", a.AccessToken)
	}
	if a.Domain != "doubao.com" {
		t.Errorf("Domain = %q, want doubao.com", a.Domain)
	}
	if a.FilePath == "" {
		t.Error("FilePath 未设置")
	}
}

// TestLoadDoubaoDirDefaultDomain domain 缺失时补默认值。
func TestLoadDoubaoDirDefaultDomain(t *testing.T) {
	dir := t.TempDir()
	doc := `{"auth":{"accessToken":"sessionid=x","expiresAt":4102444800},"account":{"uid":"u2"}}`
	os.WriteFile(filepath.Join(dir, "doubao-u2.json"), []byte(doc), 0o600)

	list, err := LoadDoubaoDir(dir)
	if err != nil {
		t.Fatalf("LoadDoubaoDir: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("应加载 1 个账号, got %d", len(list))
	}
	if list[0].Domain != "doubao.com" {
		t.Errorf("Domain = %q, want doubao.com", list[0].Domain)
	}
}

// TestDoubaoAuthNeedsRefreshFalse 豆包凭据不应被判定为「需要刷新」
// （本渠道 RefreshToken 是空实现，反复「刷新」纯属浪费）。
func TestDoubaoAuthNeedsRefreshFalse(t *testing.T) {
	dir := t.TempDir()
	doc := `{"auth":{"accessToken":"sessionid=x","expiresAt":4102444800},"account":{"uid":"u3"}}`
	os.WriteFile(filepath.Join(dir, "doubao-u3.json"), []byte(doc), 0o600)

	list, err := LoadDoubaoDir(dir)
	if err != nil || len(list) != 1 {
		t.Fatalf("LoadDoubaoDir: %v (%d)", err, len(list))
	}
	if list[0].NeedsRefresh(10 * 60 * 1e9) {
		t.Error("远期 expiresAt 的豆包凭据不应被判定为需要刷新")
	}
}
