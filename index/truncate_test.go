package index

import (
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
