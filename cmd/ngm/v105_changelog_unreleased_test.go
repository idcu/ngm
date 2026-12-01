package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// v0.105：发版节奏改成「合并即写 `## [Unreleased]`，发版只做归类」之后，
// 这条判据守的是那个**入口**本身。
//
// 为什么需要一个判据：旧节奏是"发版时回溯 `git log` 总结一遍"。它的代价不是慢，
// 是**失真**——发版的人隔了几天再回忆某次改动"到底对外可观察到什么"，写出来的
// 是当时的印象，不是当时的判据。新节奏把这一步提前到改动发生的那一刻（写提交时
// 顺手写一条），于是发版只剩机械动作：改标题、定 patch/minor、打附注 tag。
//
// 这条判据只管该管的那一点：`## [Unreleased]` **恒存在、恒在最前**。
// 它不判"每个提交都写了条目"——那件事没法从仓库状态机械判定（一个改注释的提交
// 本来就不该有条目），只能靠这条入口的可见性让漏写变得刺眼。
func TestV105ChangelogKeepsUnreleasedOnTop(t *testing.T) {
	body, err := os.ReadFile(filepath.Join(repoRoot(t), "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(body), "\r\n", "\n")

	sectionRe := regexp.MustCompile(`^## \[([^\]]+)\]`)
	var order []string
	for _, line := range strings.Split(text, "\n") {
		if m := sectionRe.FindStringSubmatch(line); m != nil {
			order = append(order, m[1])
		}
	}
	if len(order) == 0 {
		t.Fatal("CHANGELOG.md 里没有任何 `## [版本]` 段落")
	}
	if order[0] != "Unreleased" {
		t.Fatalf("`## [Unreleased]` 必须是第一个段落（当前第一个是 %q）。\n"+
			"新节奏：改到用户可观察行为的提交，就在同一个提交里往 Unreleased 写一条；\n"+
			"发版只把它改成 `## [X.Y.Z] - YYYY-MM-DD`，不再回溯 git log 补条目。", order[0])
	}
	for i, v := range order[1:] {
		if v == "Unreleased" {
			t.Fatalf("`## [Unreleased]` 只能出现一次，第 %d 段重复", i+2)
		}
		if !regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z][0-9A-Za-z.-]*)?$`).MatchString(v) {
			t.Fatalf("正式段落必须是 `## [X.Y.Z]` 或 `## [X.Y.Z-预发布后缀]`，第 %d 段写的是 %q", i+2, v)
		}
	}
}
