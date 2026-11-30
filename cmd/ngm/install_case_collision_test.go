package main

import (
	"strings"
	"testing"

	"github.com/idcu/ngm/internal/core/resolve"
)

// TestCaseOnlyVendorCollision 固定"仅大小写不同"的路径检测。
//
// 是否真的冲突由目标文件系统决定（vendor.IsCaseInsensitiveDir），这里只锁
// 纯检测：大小写敏感的文件系统仍然允许两个真实目录共存。
func TestCaseOnlyVendorCollision(t *testing.T) {
	items := []digestNode{
		{Repo: resolve.MustNormalize("github.com/org/repo")},
		{Repo: resolve.MustNormalize("github.com/Org/Repo")},
	}
	a, b, ok := caseOnlyVendorCollision(items, nil)
	if !ok {
		t.Fatal("case-only vendor path collision must be detected")
	}
	if !strings.EqualFold(a, b) || a == b {
		t.Fatalf("the pair must differ only by case, got %q and %q", a, b)
	}

	// 同一个 casing 重复出现（理论上不该有）不算冲突：它不是"两个目录"。
	same := []digestNode{
		{Repo: resolve.MustNormalize("github.com/org/repo")},
		{Repo: resolve.MustNormalize("github.com/org/repo")},
	}
	if _, _, ok := caseOnlyVendorCollision(same, nil); ok {
		t.Error("identical paths must not be reported as a collision")
	}

	// v0.139：本地目录来源的落点也要参与（它们不经过 digestNode）。
	if a, b, ok := caseOnlyVendorCollision(nil, []string{"local/Mod", "local/mod"}); !ok {
		t.Errorf("local-dir case-only collision must be detected, got %q/%q", a, b)
	} else if !strings.EqualFold(a, b) {
		t.Errorf("the pair must differ only by case, got %q and %q", a, b)
	}
	// 本地落点与 git 落点之间也要查。
	if _, _, ok := caseOnlyVendorCollision(items[:1], []string{"local/mod"}); ok {
		t.Error("a non-colliding local path must not be reported")
	}
	if _, _, ok := caseOnlyVendorCollision(
		[]digestNode{{Repo: resolve.MustNormalize("github.com/org/repo")}},
		[]string{"LOCAL/mod"}); ok {
		t.Error("a local path under another prefix must not collide with a git path")
	}
}
