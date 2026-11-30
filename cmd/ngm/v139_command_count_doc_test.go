package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
)

// TestReadmeTopLevelCommandCountMatchesDispatch 把 README 里的「N 个顶层命令」
// 与 root.go 的分发表绑成一条判据。
//
// 为什么不直接断言 `len(commands) == 29`：29 不是契约，"文档里的数字等于
// **当前**分发表条目数"才是。断言常量只能抓住"代码改了而数字没改"的一半——
// 下次有人同时改代码与常量，它照样绿。
//
// 负向样本（已实测，见 v139 提交正文）：临时在 root.go 的 commands 里
// 增加一条 `{Name: "ping", …}` 而不改 README → 本用例判红（got 30, want 29）；
// 删除一条 → 同样判红（got 28）。删掉临时条目后恢复绿。
func TestReadmeTopLevelCommandCountMatchesDispatch(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	// 措辞是判据的一部分：改文案等于改契约，必须连同本用例一起改。
	re := regexp.MustCompile("`ngm --help` 列出全部 (\\d+) 个顶层命令")
	m := re.FindSubmatch(raw)
	if m == nil {
		t.Fatal("README must keep the sentence `<ngm --help> 列出全部 N 个顶层命令` " +
			"next to the build instructions; this test derives N from root.go and compares it")
	}
	want, err := strconv.Atoi(string(m[1]))
	if err != nil {
		t.Fatalf("unparsable command count in README: %q", m[1])
	}
	if got := len(commands); got != want {
		t.Fatalf("README claims %d top-level commands, the dispatch table has %d; "+
			"update README (and this test's wording if needed) when adding or removing a command",
			want, got)
	}

	// 附带的自洽判据：分发表里不该有重名（重名会让 `ngm <name>` 有歧义）。
	seen := make(map[string]bool, len(commands))
	for _, c := range commands {
		if seen[c.Name] {
			t.Errorf("duplicate command name in the dispatch table: %q", c.Name)
		}
		seen[c.Name] = true
	}
}
