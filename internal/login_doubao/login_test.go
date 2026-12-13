package logindoubao

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSaveAuthFormat 落盘格式必须与 internal/auth.Parse 兼容，
// 且文件名带 doubao- 前缀（LoadDoubaoDir 据此识别）。
func TestSaveAuthFormat(t *testing.T) {
	dir := t.TempDir()
	cookie := "sessionid=a; sessionid_ss=b; sid_tt=c; uid_tt=uid-9"
	r := Result{Cookie: cookie, UID: "uid-9", Nickname: "豆包用户"}
	fp, err := SaveAuth(dir, r)
	if err != nil {
		t.Fatalf("SaveAuth: %v", err)
	}
	if !strings.HasPrefix(filepath.Base(fp), "doubao-") {
		t.Errorf("文件名 %q 应带 doubao- 前缀", filepath.Base(fp))
	}
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("落盘不是合法 JSON: %v", err)
	}
	authSec, ok := doc["auth"].(map[string]any)
	if !ok {
		t.Fatal("缺 auth 段")
	}
	if _, ok := authSec["accessToken"]; !ok {
		t.Error("auth 段缺 accessToken（Cookie 应存这里）")
	}
	if authSec["domain"] != "doubao.com" {
		t.Errorf("domain = %v, want doubao.com", authSec["domain"])
	}
	// expiresAt 必须是远期哨兵值，不能是 0（0 → NeedsRefresh 恒为真）。
	exp, _ := authSec["expiresAt"].(float64)
	if exp <= 0 {
		t.Errorf("expiresAt = %v，应为远期哨兵值（0 会导致每次都尝试刷新）", exp)
	}
	acct, ok := doc["account"].(map[string]any)
	if !ok {
		t.Fatal("缺 account 段")
	}
	if acct["uid"] != "uid-9" {
		t.Errorf("account.uid = %v, want uid-9", acct["uid"])
	}
	// tmp 文件不应残留
	if _, err := os.Stat(fp + ".tmp"); !os.IsNotExist(err) {
		t.Error("tmp 文件应已清理")
	}
}

// TestSaveAuthMissingUID 缺 uid 应报错而不是写出坏文件。
func TestSaveAuthMissingUID(t *testing.T) {
	dir := t.TempDir()
	if _, err := SaveAuth(dir, Result{Cookie: "sessionid=x"}); err == nil {
		t.Error("缺 uid 时应报错")
	}
}

// TestValidateEmptyCookie 空 Cookie 应被拒。
func TestValidateEmptyCookie(t *testing.T) {
	if _, err := Validate("  "); err == nil {
		t.Error("空 Cookie 应被拒")
	}
}

// TestValidateMissingSessionid 缺 sessionid 应被拒（前置检查）。
func TestValidateMissingSessionid(t *testing.T) {
	if _, err := Validate("foo=bar; baz=qux"); err == nil {
		t.Error("缺 sessionid 应被拒")
	} else if !strings.Contains(err.Error(), "sessionid") {
		t.Errorf("错误信息应指出缺 sessionid: %v", err)
	}
}
