package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/idcu/ngm/internal/core/vendor"
)

// writeLocalDirProject 造一个最小 local-dir 工程（源目录 + 清单），返回项目根。
func writeLocalDirProject(t *testing.T, name string) string {
	t.Helper()
	dir := newProject(t)
	src := filepath.Join(dir, "kernel")
	if err := os.MkdirAll(src, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "index.js"), []byte("module.exports='v1';\n"), 0644); err != nil {
		t.Fatal(err)
	}
	manifest := `{
  "schemaVersion": 3,
  "name": "github.com:my-org/` + name + `",
  "version": "1.0.0",
  "runtime": "node",
  "dependencies": [
    {"name":"local:kernel","ref":"auto","refType":"local-dir","sourcePath":"./kernel"}
  ]
}`
	if err := os.WriteFile(filepath.Join(dir, "ngm.json"), []byte(manifest), 0644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestLocalDirVendorSurvivesReinstall 是 v0.138 的回归判据（缺陷：装完即删）。
//
// 现象：local-dir 依赖第二次 `ngm install`（以及 `ngm update`）时，刚落地好的
// `ngm.vendor/local/<name>` 会被当成"陈旧目录"删掉，命令仍报成功。
// 根因：`cleanupStaleVendor` 的"当前应保留"集合只由 git 依赖的 digestNode 构造，
// 而 local-dir 在落地循环里 continue，永远不进 items。
//
// 这条用例与 `verify` 的落地检查是一对：没有它，落地检查会在真实项目里
// 稳定报"vendor path is missing"（装完就没了），看起来像是校验太严。
func TestLocalDirVendorSurvivesReinstall(t *testing.T) {
	dir := writeLocalDirProject(t, "app")
	vendored := filepath.Join(dir, "ngm.vendor", "local", "kernel", "index.js")

	if code, out := runCaptureCode(t, "install", "--dir="+dir); code != 0 {
		t.Fatalf("first install: exit=%d\n%s", code, out)
	}
	if _, err := os.Stat(vendored); err != nil {
		t.Fatalf("first install must materialize the local-dir vendor: %v", err)
	}

	// 第二次 install：旧 lock 已存在，走到 cleanupStaleVendor 的分支。
	if code, out := runCaptureCode(t, "install", "--dir="+dir); code != 0 {
		t.Fatalf("second install: exit=%d\n%s", code, out)
	}
	if _, err := os.Stat(vendored); err != nil {
		t.Fatalf("second install must keep the local-dir vendor: %v", err)
	}

	// update 走同一个 materializeVendor，也必须保留。
	if err := os.WriteFile(filepath.Join(dir, "kernel", "index.js"), []byte("module.exports='v2';\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if code, out := runCaptureCode(t, "update", "--all", "--dir="+dir); code != 0 {
		t.Fatalf("update: exit=%d\n%s", code, out)
	}
	if _, err := os.Stat(vendored); err != nil {
		t.Fatalf("update must keep the local-dir vendor: %v", err)
	}

	// 落地层必须真的比得上（不是"目录在就算过"）。
	if code, out := runCaptureCode(t, "verify", "--content", "--dir="+dir); code != 0 {
		t.Fatalf("verify after reinstall: exit=%d\n%s", code, out)
	}
}

// writeLocalDirManifest 写一份只含给定依赖的清单（可带 vendor 配置）。
func writeLocalDirManifest(t *testing.T, dir, name, vendorJSON, depsJSON string) {
	t.Helper()
	vendor := ""
	if vendorJSON != "" {
		vendor = `"vendor": ` + vendorJSON + `,`
	}
	manifest := `{
  "schemaVersion": 3,
  "name": "github.com:my-org/` + name + `",
  "version": "1.0.0",
  "runtime": "node",
  ` + vendor + `
  "dependencies": [` + depsJSON + `]
}`
	if err := os.WriteFile(filepath.Join(dir, "ngm.json"), []byte(manifest), 0644); err != nil {
		t.Fatal(err)
	}
}

// TestLocalDirMultipleDepsSurviveReinstall 覆盖"同一工程多个 local-dir 声明"：
// 保留集合必须是**逐个声明**的，不能只保住第一个；移除其中一个后，
// 只有那个被回收，另一个不受影响。
func TestLocalDirMultipleDepsSurviveReinstall(t *testing.T) {
	dir := newProject(t)
	for _, n := range []string{"kernel", "widget"} {
		src := filepath.Join(dir, n)
		if err := os.MkdirAll(src, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "index.js"), []byte("export const "+n+" = 1;"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	writeLocalDirManifest(t, dir, "app", "",
		`{"name":"local:kernel","ref":"auto","refType":"local-dir","sourcePath":"./kernel"},`+
			`{"name":"local:widget","ref":"auto","refType":"local-dir","sourcePath":"./widget"}`)

	kernel := filepath.Join(dir, "ngm.vendor", "local", "kernel", "index.js")
	widget := filepath.Join(dir, "ngm.vendor", "local", "widget", "index.js")

	if code, out := runCaptureCode(t, "install", "--dir="+dir); code != 0 {
		t.Fatalf("first install: exit=%d\n%s", code, out)
	}
	if code, out := runCaptureCode(t, "install", "--dir="+dir); code != 0 {
		t.Fatalf("second install: exit=%d\n%s", code, out)
	}
	for _, p := range []string{kernel, widget} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("both local-dir vendors must survive a reinstall: %v", err)
		}
	}

	if code, out := runCaptureCode(t, "remove", "local:widget", "--dir="+dir); code != 0 {
		t.Fatalf("remove: exit=%d\n%s", code, out)
	}
	if code, out := runCaptureCode(t, "install", "--dir="+dir); code != 0 {
		t.Fatalf("install after remove: exit=%d\n%s", code, out)
	}
	if _, err := os.Stat(kernel); err != nil {
		t.Fatalf("removing one dependency must not touch the other: %v", err)
	}
	if _, err := os.Stat(widget); !os.IsNotExist(err) {
		t.Fatalf("the removed dependency must be pruned, stat err=%v", err)
	}
}

// TestLocalDirCaseOnlyNamesAreRejected 覆盖"落点缺口"：大小写不敏感的文件系统上
// `local:Mod` 与 `local:mod` 是同一个目录，后装者覆盖先装者，而旧实现仍报
// "装好 2 个"、verify 在结构级也照样 ✓（等长内容）。
//
// 判据与 git 依赖共用 caseOnlyVendorCollision；"是否真的冲突"由
// vendor.IsCaseInsensitiveDir 在**目标卷**上判定（不按 GOOS 猜，Linux 也能挂
// 大小写不敏感的卷）。因此期望按目标卷分两支，而不是写死一个：
//
//	不敏感卷 → exit 3（配置错误），且两个落点都不许落地——先落地再报错已经晚了
//	敏感卷   → exit 0，两个目录各自真实存在——误拒同样是缺陷
//
// 刻意不用 t.Skip：两支都是真实契约，跳过等于让其中一半在任何机器上都不执行。
// 本测试在 CI 的 ubuntu 上曾因写死 exit 3 而红（run 46426844004）。
func TestLocalDirCaseOnlyNamesAreRejected(t *testing.T) {
	dir := newProject(t)
	for _, n := range []string{"s1", "s2"} {
		if err := os.MkdirAll(filepath.Join(dir, n), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, n, "index.js"), []byte("export const v = '"+n+"';"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	writeLocalDirManifest(t, dir, "app", "",
		`{"name":"local:Mod","ref":"auto","refType":"local-dir","sourcePath":"./s1"},`+
			`{"name":"local:mod","ref":"auto","refType":"local-dir","sourcePath":"./s2"}`)

	// 与 ensureNoCaseOnlyCollision 探的是同一个目录、同一个函数：期望必须由目标卷
	// 的事实决定，而不是由 GOOS 或"我这台机器上怎样"推断。
	vendorRoot := filepath.Join(dir, "ngm.vendor")
	if err := os.MkdirAll(vendorRoot, 0755); err != nil {
		t.Fatal(err)
	}
	caseInsensitive := vendor.IsCaseInsensitiveDir(vendorRoot)

	code, out := runCaptureCode(t, "install", "--dir="+dir)

	upper := filepath.Join(vendorRoot, "local", "Mod")
	lower := filepath.Join(vendorRoot, "local", "mod")

	if caseInsensitive {
		if code != 3 {
			t.Fatalf("case-only local names must be a config error (3) on a case-insensitive volume, got %d\n%s", code, out)
		}
		if !strings.Contains(out, "case-insensitive") || !strings.Contains(out, "Mod") {
			t.Fatalf("the error must explain the collision:\n%s", out)
		}
		for _, p := range []string{upper, lower} {
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				t.Fatalf("nothing may be materialized when the collision is detected (%s), stat err=%v", p, err)
			}
		}
		return
	}

	// 大小写敏感卷：两个真实目录能共存，install 必须成功，而不是被一条推测性的
	// 规则误拒。
	if code != 0 {
		t.Fatalf("on a case-sensitive volume both names can coexist; install must succeed, got %d\n%s", code, out)
	}
	for _, p := range []string{upper, lower} {
		if _, err := os.Stat(filepath.Join(p, "index.js")); err != nil {
			t.Fatalf("each declaration must materialize its own directory (%s): %v", p, err)
		}
	}
}

// TestLocalDirVendorPrunedAfterRemoveSymlink 覆盖 `linkMode: symlink` 的回收：
// 链接必须被删掉，且**源目录不能被碰到**（这是不跟随链接那条实现的判据）。
func TestLocalDirVendorPrunedAfterRemoveSymlink(t *testing.T) {
	dir := newProject(t)
	if err := os.MkdirAll(filepath.Join(dir, "kernel"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "kernel", "index.js"), []byte("export const k = 1;"), 0644); err != nil {
		t.Fatal(err)
	}
	writeLocalDirManifest(t, dir, "app", `{"linkMode":"symlink"}`,
		`{"name":"local:kernel","ref":"auto","refType":"local-dir","sourcePath":"./kernel"}`)

	link := filepath.Join(dir, "ngm.vendor", "local", "kernel")
	if code, out := runCaptureCode(t, "install", "--dir="+dir); code != 0 {
		t.Fatalf("install: exit=%d\n%s", code, out)
	}
	if code, out := runCaptureCode(t, "install", "--dir="+dir); code != 0 {
		t.Fatalf("second install must keep the link: exit=%d\n%s", code, out)
	}
	if code, out := runCaptureCode(t, "verify", "--dir="+dir); code != 0 {
		t.Fatalf("verify after reinstall: exit=%d\n%s", code, out)
	}

	if code, out := runCaptureCode(t, "remove", "local:kernel", "--dir="+dir); code != 0 {
		t.Fatalf("remove: exit=%d\n%s", code, out)
	}
	if code, out := runCaptureCode(t, "install", "--dir="+dir); code != 0 {
		t.Fatalf("install after remove: exit=%d\n%s", code, out)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("a removed symlinked dependency must be pruned, stat err=%v", err)
	}
	// 关键：回收链接绝不能删到源目录里的内容。
	if _, err := os.Stat(filepath.Join(dir, "kernel", "index.js")); err != nil {
		t.Fatalf("pruning a symlink must never touch the source directory: %v", err)
	}
}

// TestLocalDirPathIsRejected 覆盖 subPath 形态：local-dir 复制整个目录，
// `path` 没有意义。旧实现会一路走到 git 的 ls-tree 分支报 GitFetch(4)，
// 现在在配置校验就地拒绝为 ConfigInvalid(3)。
func TestLocalDirPathIsRejected(t *testing.T) {
	dir := newProject(t)
	if err := os.MkdirAll(filepath.Join(dir, "kernel", "inner"), 0755); err != nil {
		t.Fatal(err)
	}
	writeLocalDirManifest(t, dir, "app", "",
		`{"name":"local:kernel","ref":"auto","refType":"local-dir","sourcePath":"./kernel","path":"inner"}`)

	code, out := runCaptureCode(t, "install", "--dir="+dir)
	if code != 3 {
		t.Fatalf("local-dir with `path` must be a config error (3), got %d\n%s", code, out)
	}
	if !strings.Contains(out, "cannot declare `path`") {
		t.Fatalf("the error must name the offending field:\n%s", out)
	}
}

// TestLocalDirVendorPrunedAfterRemove 是上面那条修复的反向约束：
// 声明被移除后，`ngm install` 仍要把这个目录删掉——修复不能变成"永不回收"。
func TestLocalDirVendorPrunedAfterRemove(t *testing.T) {
	dir := writeLocalDirProject(t, "app")
	tree := filepath.Join(dir, "ngm.vendor", "local", "kernel")

	if code, out := runCaptureCode(t, "install", "--dir="+dir); code != 0 {
		t.Fatalf("install: exit=%d\n%s", code, out)
	}
	if _, err := os.Stat(tree); err != nil {
		t.Fatalf("vendor must exist after install: %v", err)
	}
	if code, out := runCaptureCode(t, "remove", "local:kernel", "--dir="+dir); code != 0 {
		t.Fatalf("remove: exit=%d\n%s", code, out)
	}
	// remove 只改声明；真正的回收发生在下一次 install（既有契约）。
	if code, out := runCaptureCode(t, "install", "--dir="+dir); code != 0 {
		t.Fatalf("install after remove: exit=%d\n%s", code, out)
	}
	if _, err := os.Stat(tree); !os.IsNotExist(err) {
		t.Fatalf("a removed local-dir must be pruned on the next install, stat err=%v", err)
	}
}
