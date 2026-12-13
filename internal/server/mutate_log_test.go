package server

import (
	"strings"
	"testing"
)

// TestShortRefererReferer 摘要：去查询串/片段、限长、空值兜底。
func TestShortReferer(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "-"},
		{"http://127.0.0.1:7863/", "http://127.0.0.1:7863/"},
		{"http://127.0.0.1:7863/?x=1", "http://127.0.0.1:7863/"},
		{"http://127.0.0.1:7863/#frag", "http://127.0.0.1:7863/"},
	}
	for _, c := range cases {
		if got := shortReferer(c.in); got != c.want {
			t.Errorf("shortReferer(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	long := "http://127.0.0.1:7863/" + strings.Repeat("a", 200)
	if got := shortReferer(long); len(got) > 60 {
		t.Errorf("超长 Referer 未截断: %d", len(got))
	}
}

// TestShortUA UA 摘要：空值兜底 + 限长。
func TestShortUA(t *testing.T) {
	if got := shortUA(""); got != "-" {
		t.Errorf("shortUA(\"\") = %q, want -", got)
	}
	if got := shortUA("Mozilla/5.0"); got != "Mozilla/5.0" {
		t.Errorf("shortUA 短串被改: %q", got)
	}
	long := strings.Repeat("x", 200)
	if got := shortUA(long); len(got) != 40 {
		t.Errorf("超长 UA 未截断到 40: %d", len(got))
	}
}

// TestIsMutatingMethod 只有写方法才记来源。
func TestIsMutatingMethod(t *testing.T) {
	for _, m := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		if !isMutatingMethod(m) {
			t.Errorf("%s 应视为写操作", m)
		}
	}
	for _, m := range []string{"GET", "HEAD", "OPTIONS"} {
		if isMutatingMethod(m) {
			t.Errorf("%s 不应视为写操作", m)
		}
	}
}
