package cdp

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestVersionedBrowserCandidates 版本目录布局的浏览器探测。
//
// 背景（2026-12-13 实测）：新版 Microsoft Edge 装在
// `Microsoft\EdgeCore\<版本>\msedge.exe`，而**不是**传统的
// `Microsoft\Edge\Application\msedge.exe`。
// 只探测传统路径时，新版 Edge 机器上会「明明装了却找不到浏览器」——
// 表现为豆包自动登录直接报「未找到 Edge/Chrome」。
func TestVersionedBrowserCandidates(t *testing.T) {
	root := t.TempDir()
	// 造两个版本目录，模拟多版本共存。
	for _, v := range []string{"157.0.4341.42", "120.0.2210.91"} {
		dir := filepath.Join(root, v)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "msedge.exe"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got := versionedBrowserCandidates(root, "msedge.exe")
	if len(got) != 2 {
		t.Fatalf("候选数 = %d, want 2: %v", len(got), got)
	}
	// 版本号大的（新版）优先 —— 目录名倒序。
	if !strings.Contains(got[0], "157.0.4341.42") {
		t.Errorf("首个候选应是最新版本, got %q", got[0])
	}
	for _, p := range got {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("候选 %q 不存在: %v", p, err)
		}
	}

	// 目录不存在时返回空而非报错。
	if r := versionedBrowserCandidates(filepath.Join(root, "nope"), "msedge.exe"); len(r) != 0 {
		t.Errorf("不存在的目录应返回空, got %v", r)
	}
}

// TestBrowserCandidatesNoEmptyPath 候选列表里不应出现空路径。
//
// 空路径会被拼成相对路径（如 `\Microsoft\Edge\...`），
// os.Stat 虽会失败，但错误信息会误导用户以为是「装了但打不开」。
func TestBrowserCandidatesNoEmptyPath(t *testing.T) {
	for _, p := range browserCandidates() {
		if strings.TrimSpace(p) == "" {
			t.Errorf("候选里有空路径: %v", browserCandidates())
		}
	}
}

// TestFindBrowserOnThisMachine 当前机器上应能找到浏览器（或明确报错）。
//
// 这条不是断言「一定有浏览器」——CI 环境确实可能没有。
// 它断言的是：**探测要么成功返回一个真实存在的文件，要么返回可读的错误**，
// 而不是在探测逻辑崩掉时静默给出错误路径。
func TestFindBrowserOnThisMachine(t *testing.T) {
	p, err := FindBrowser()
	if err != nil {
		if !strings.Contains(err.Error(), "Edge/Chrome") {
			t.Errorf("错误信息应指明缺什么浏览器, got %q", err.Error())
		}
		t.Logf("本机无浏览器（CI 环境正常）: %v", err)
		return
	}
	st, statErr := os.Stat(p)
	if statErr != nil {
		t.Errorf("FindBrowser 返回的路径不存在: %q (%v)", p, statErr)
		return
	}
	if st.IsDir() {
		t.Errorf("FindBrowser 返回了目录: %q", p)
	}
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(p), ".exe") {
		t.Errorf("Windows 下应返回 .exe, got %q", p)
	}
}
