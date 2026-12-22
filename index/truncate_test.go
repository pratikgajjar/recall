package index

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// Truncate cut by byte (s[:n-1]), which split CJK titles and project paths
// mid-character and printed invalid UTF-8.
func TestTruncatePreservesUTF8(t *testing.T) {
	s := "迁移海龟汤项目并排查磁盘清理方案与自动归档任务"
	for _, n := range []int{0, 1, 2, 5, 10, 60} {
		got := Truncate(s, n)
		if !utf8.ValidString(got) {
			t.Fatalf("Truncate(%q, %d) produced invalid UTF-8: %x", s, n, got)
		}
		if utf8.RuneCountInString(got) > n {
			t.Fatalf("Truncate(%q, %d) rune count = %d, want <= %d", s, n, utf8.RuneCountInString(got), n)
		}
	}
	for _, c := range []struct {
		s    string
		n    int
		want string
	}{
		{"磁盘清理方案", 4, "磁盘清…"},
		{"hello", 5, "hello"},
		{"hello world", 6, "hello…"},
		{"hello", 1, "…"},
	} {
		if got := Truncate(c.s, c.n); got != c.want {
			t.Fatalf("Truncate(%q, %d) = %q, want %q", c.s, c.n, got, c.want)
		}
	}
}

// recall show clips every tool body at --tool-chars bytes: a long line with no
// late newline was cut mid-character.
func TestClipToolBodyPreservesUTF8(t *testing.T) {
	body := strings.Repeat("磁盘清理方案", 200)
	for limit := 598; limit <= 603; limit++ {
		if got := clipToolBody(body, limit); !utf8.ValidString(got) {
			t.Fatalf("limit %d: invalid UTF-8", limit)
		}
	}
}

func TestClipUTF8(t *testing.T) {
	for _, c := range []struct {
		s    string
		n    int
		want string
	}{
		{"磁盘", 6, "磁盘"},
		{"磁盘", 5, "磁"},
		{"磁盘", 3, "磁"},
		{"磁盘", 2, ""},
		{"a😀", 4, "a"},
		{"hello", 3, "hel"},
		{"hello", 0, ""},
		{"abc\x80\x80\x80", 4, "abc\x80"},
		// Not UTF-8: cut at n instead of walking back to nothing.
		{strings.Repeat("\x80", 1000), 400, strings.Repeat("\x80", 400)},
	} {
		if got := ClipUTF8(c.s, c.n); got != c.want {
			t.Errorf("ClipUTF8(%q, %d) = %q, want %q", c.s, c.n, got, c.want)
		}
	}
}
