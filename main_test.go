package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	lua "github.com/yuin/gopher-lua"
)

// --json used to silently swallow --context, so a caller asking for context got
// JSON without it. That is the same failure mode as --in returning one hit:
// a flag accepted and ignored. Fail loudly instead.
func TestFindRejectsJSONWithContext(t *testing.T) {
	err := runFind([]string{"anything", "--json", "--context", "3"})
	if err == nil {
		t.Fatal("--json --context must error, not silently drop context")
	}
	if !strings.Contains(err.Error(), "context") {
		t.Errorf("error should name the conflict, got %q", err)
	}
}

// `recall mcp` was a subcommand until v0.7.0. Removing it silently let the word
// fall through to search, so a client still configured with
// `claude mcp add recall -- recall mcp` piped JSON-RPC in and got ranked search
// results back: no error, an integration that quietly did nothing.
func TestRemovedMCPSubcommandSaysSo(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "recall")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	cmd := exec.Command(bin, "mcp")
	cmd.Env = append(os.Environ(), "RECALL_INDEX="+filepath.Join(t.TempDir(), "i.sqlite"))
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("`recall mcp` exited 0; an old MCP client would see success")
	}
	for _, want := range []string{"removed", "skill"} {
		if !strings.Contains(strings.ToLower(string(out)), want) {
			t.Errorf("message should mention %q, got: %s", want, out)
		}
	}
	// Searching for the word must still reach search. An empty index exits 1
	// for "no matches", the way grep does, so the check is that it did not take
	// the removal branch.
	cmd = exec.Command(bin, "find", "mcp", "--limit", "1")
	cmd.Env = append(os.Environ(), "RECALL_INDEX="+filepath.Join(t.TempDir(), "j.sqlite"))
	out, _ = cmd.CombinedOutput()
	if strings.Contains(string(out), "was removed") {
		t.Errorf("`recall find mcp` hit the removal notice instead of searching: %s", out)
	}
}

func TestTruncatePreservesUTF8(t *testing.T) {
	// Multi-byte CJK titles used to be sliced by byte offset (s[:n-1]), cutting
	// mid-character and emitting invalid UTF-8 sequences in CLI output.
	s := "迁移海龟汤项目并排查磁盘清理方案与自动归档任务"
	for _, n := range []int{0, 1, 2, 5, 10, 60} {
		got := truncate(s, n)
		if !utf8.ValidString(got) {
			t.Fatalf("truncate(%q, %d) produced invalid UTF-8: %x", s, n, got)
		}
		if utf8.RuneCountInString(got) > n {
			t.Fatalf("truncate(%q, %d) rune count = %d, want <= %d", s, n, utf8.RuneCountInString(got), n)
		}
	}
	if got := truncate("磁盘清理方案", 4); got != "磁盘清…" {
		t.Fatalf("truncate CJK = %q, want %q", got, "磁盘清…")
	}
	if got := truncate("hello", 5); got != "hello" {
		t.Fatalf("truncate exact ASCII = %q, want %q", got, "hello")
	}
}

func TestLuaTruncatePreservesUTF8(t *testing.T) {
	L := lua.NewState()
	defer L.Close()
	L.SetGlobal("truncate", L.NewFunction(luaTruncate))
	s := "磁盘清理方案"
	// 7 bytes lands inside the 3rd CJK rune (bytes 6..9); must back off to byte 6 ("磁盘").
	if err := L.DoString(`out = truncate("` + s + `", 7)`); err != nil {
		t.Fatalf("lua truncate: %v", err)
	}
	got := L.GetGlobal("out").String()
	if !utf8.ValidString(got) {
		t.Fatalf("luaTruncate produced invalid UTF-8: %x", got)
	}
	if len(got) > 7 {
		t.Fatalf("luaTruncate len = %d, want <= 7", len(got))
	}
	if got != "磁盘" {
		t.Fatalf("luaTruncate = %q, want %q", got, "磁盘")
	}
}
