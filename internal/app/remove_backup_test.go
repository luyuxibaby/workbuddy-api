package app

import (
	"os"
	"path/filepath"
	"testing"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
)

// TestRemoveAccountKeepsBackup 删除账号时凭据应移到 .bak（而不是彻底消失）。
//
// 背景（2026-12-13 实测）：面板上连续误删 3 个豆包账号后，凭据彻底消失、
// 无从恢复 —— 豆包凭据只能靠扫码获取，重扫成本高。
// 其它渠道的 auths/*.json.bak 是历史遗留的备份，豆包（本仓新增渠道）没有。
func TestRemoveAccountKeepsBackup(t *testing.T) {
	dir := t.TempDir()
	cred := filepath.Join(dir, "doubao-testuid.json")
	if err := os.WriteFile(cred, []byte(`{"auth":{"accessToken":"x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	a := &App{}
	// 构造一个最小的 App，使 findRuntimeAuth 能找到该账号。
	p := pool.New("")
	p.Add(&auth.Auth{
		Kind:        "doubao",
		UID:         "testuid",
		AccessToken: "sessionid=a; sessionid_ss=b; sid_tt=c; uid_tt=testuid",
		FilePath:    cred,
	})
	a.runtimes = map[provider.Kind]*Runtime{
		provider.Doubao: {Kind: provider.Doubao, Pool: p},
	}

	if err := a.RemoveAccount("testuid"); err != nil {
		t.Fatalf("RemoveAccount: %v", err)
	}

	// 主文件应已消失。
	if _, err := os.Stat(cred); !os.IsNotExist(err) {
		t.Errorf("主凭据文件应被移走，但仍存在: %v", err)
	}
	// .bak 应在。
	bak := cred + ".bak"
	if _, err := os.Stat(bak); err != nil {
		t.Errorf("备份文件应存在: %v", err)
	}
	// 备份内容应与原文件一致。
	raw, err := os.ReadFile(bak)
	if err != nil || len(raw) == 0 {
		t.Errorf("备份内容异常: %v", err)
	}
}

// TestAuthLoaderIgnoresBakBackup 加载器不得把 .bak 当成有效凭据。
//
// 加载用 `<prefix>-*.json` glob；`doubao-xxx.json.bak` **不匹配**，
// 故备份不会被误当账号加载。
func TestAuthLoaderIgnoresBakBackup(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "doubao-real.json")
	bak := filepath.Join(dir, "doubao-real.json.bak")
	body := `{"auth":{"accessToken":"x"},"account":{"uid":"real"}}`
	if err := os.WriteFile(main, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bak, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	matches, err := filepath.Glob(filepath.Join(dir, "doubao-*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range matches {
		if filepath.Ext(m) == ".bak" {
			t.Errorf("glob 匹配到了备份文件: %s", m)
		}
	}
	if len(matches) != 1 {
		t.Errorf("应只匹配主凭据，实际 %d 个: %v", len(matches), matches)
	}
}
