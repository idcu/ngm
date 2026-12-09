package verify

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/idcu/ngm/internal/core/localfs"
	"github.com/idcu/ngm/internal/core/lock"
)

// localDirFixture 造一个 local-dir 依赖的完整落地现场：源目录 + lock 条目 + vendor。
func localDirFixture(t *testing.T, linkMode string) (root string, d *lock.Dependency, opts Options, vendorTree string) {
	t.Helper()
	root = t.TempDir()
	src := filepath.Join(root, "kernel")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "index.js"), []byte("module.exports=1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "extra.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	digest, err := localfs.BuildDirDigest(src)
	if err != nil {
		t.Fatal(err)
	}

	d = &lock.Dependency{
		Name:       "local:kernel",
		Ref:        "auto",
		RefType:    "local-dir",
		SourcePath: "kernel",
		DirDigest:  digest,
		VendorPath: "local/kernel",
	}
	opts = Options{
		ProjectRoot:     root,
		VendorRoot:      filepath.Join(root, "ngm.vendor"),
		ResolveLocalDir: localfs.BuildDirDigest,
	}
	vendorTree = filepath.Join(opts.VendorRoot, "local", "kernel")
	if err := os.MkdirAll(filepath.Dir(vendorTree), 0o755); err != nil {
		t.Fatal(err)
	}
	switch linkMode {
	case "symlink":
		if err := localfs.LinkTree(src, vendorTree); err != nil {
			t.Fatal(err)
		}
	default:
		if err := localfs.CopyTree(src, vendorTree); err != nil {
			t.Fatal(err)
		}
	}
	return root, d, opts, vendorTree
}

// runLocalVerify 跑一次 local-dir 的完整证明链并给出报告级结论。
func runLocalVerify(t *testing.T, d *lock.Dependency, opts Options) (DepResult, Report) {
	t.Helper()
	res := DepResult{Name: d.Name, Ref: d.Ref, RefType: d.RefType, Checks: []CheckResult{}}
	got, err := verifyLocalDir(d, opts, res)
	if err != nil {
		t.Fatalf("verifyLocalDir: %v", err)
	}
	rep := Report{Dependencies: []DepResult{got}}
	rep.Summarize()
	return got, rep
}

// TestLocalDirLandingCleanCopyIsOK 是正向基线：副本与源一致时，落地层给出结论而不是
// 一条 not-applicable —— 这正是本缺陷修复的核心（此前这一层根本不存在）。
func TestLocalDirLandingCleanCopyIsOK(t *testing.T) {
	_, d, opts, _ := localDirFixture(t, "copy")
	got, rep := runLocalVerify(t, d, opts)
	if len(got.Checks) != 2 || got.Checks[1].Check != CheckLanding || got.Checks[1].Status != StatusOK {
		t.Fatalf("landing must be checked and ok: %#v", got.Checks)
	}
	if rep.Coverage.Compared != 1 || rep.Coverage.NotCompared != 0 {
		t.Fatalf("coverage must count this dependency as compared: %#v", rep.Coverage)
	}
	if rep.Summary.ExitCode != 0 {
		t.Fatalf("clean local-dir must exit 0, got %d", rep.Summary.ExitCode)
	}
}

// TestLocalDirLandingIgnoresExcludedManifest 是 0.104.0 的回归判据：
// 源目录根部的 ngm.json 在 local-dir 排除集内（不复制、不进 dirDigest），
// 落地比对不能把它当成 vendor 缺失。
func TestLocalDirLandingIgnoresExcludedManifest(t *testing.T) {
	root, d, opts, _ := localDirFixture(t, "copy")
	src := filepath.Join(root, "kernel")
	if err := os.WriteFile(filepath.Join(src, "ngm.json"), []byte(`{"schemaVersion":3}`), 0o644); err != nil {
		t.Fatal(err)
	}

	got, rep := runLocalVerify(t, d, opts)
	if got.Checks[1].Status != StatusOK {
		t.Fatalf("excluded ngm.json must not fail the landing check: %#v", got.Checks[1])
	}
	if rep.Summary.ExitCode != 0 {
		t.Fatalf("shallow verify must exit 0, got %d", rep.Summary.ExitCode)
	}

	deepOpts := opts
	deepOpts.Deep = true
	got, rep = runLocalVerify(t, d, deepOpts)
	if got.Checks[1].Status != StatusOK || rep.Summary.ExitCode != 0 {
		t.Fatalf("deep verify must ignore the excluded manifest: %#v", got.Checks[1])
	}

	// 反控：排除集之外的真实新增文件仍必须被落地比对抓到。
	if err := os.WriteFile(filepath.Join(src, "real-new.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, _ = runLocalVerify(t, d, opts)
	if got.Checks[1].Status != StatusFail || got.Checks[1].Drift != DriftCritical {
		t.Fatalf("a real new file must still be critical: %#v", got.Checks[1])
	}
	if !strings.Contains(got.Checks[1].Detail, "real-new.js") {
		t.Fatalf("the detail must name the real new file: %q", got.Checks[1].Detail)
	}
}

// TestLocalDirLandingDetectsTamperedCopy 负控①：改坏 vendor 副本（**等长**字节）。
//
// 结构级看不见（与文档承诺一致：默认只比路径/大小），内容级必须判 critical。
// 这条用例就是审计时实测到的那次静默通过。
func TestLocalDirLandingDetectsTamperedCopy(t *testing.T) {
	_, d, opts, vendorTree := localDirFixture(t, "copy")
	target := filepath.Join(vendorTree, "index.js")
	if err := os.WriteFile(target, []byte("module.exports=2;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 结构级：大小相同 → 不判错（这是既有的层次契约，不是缺陷）
	_, shallowRep := runLocalVerify(t, d, opts)
	if shallowRep.Summary.ExitCode != 0 {
		t.Fatalf("structure level must not see an equal-length edit, got %d", shallowRep.Summary.ExitCode)
	}

	deepOpts := opts
	deepOpts.Deep = true
	got, rep := runLocalVerify(t, d, deepOpts)
	if got.Checks[1].Status != StatusFail || got.Checks[1].Drift != DriftCritical {
		t.Fatalf("content level must call it critical: %#v", got.Checks[1])
	}
	if rep.Summary.ExitCode != 2 {
		t.Fatalf("tampered landing must exit 2, got %d", rep.Summary.ExitCode)
	}
	if got.Content == nil || len(got.Content.Mismatches) == 0 {
		t.Fatalf("content proof must localize the mismatch: %#v", got.Content)
	}
	if !strings.Contains(got.Remediation, "do NOT build") {
		t.Fatalf("proven tamper must carry the integrity remediation: %q", got.Remediation)
	}
}

// TestLocalDirLandingMissingVendorIsOperational 负控②：整棵 vendor 被删。
//
// 旧行为是 ✓ exit 0（审计实测）。现在必须是"没装好"——operational，exit 4，
// 而不是篡改结论（exit 2）：没有落地与"落地被改"是两件事。
func TestLocalDirLandingMissingVendorIsOperational(t *testing.T) {
	_, d, opts, vendorTree := localDirFixture(t, "copy")
	if err := os.RemoveAll(vendorTree); err != nil {
		t.Fatal(err)
	}
	got, rep := runLocalVerify(t, d, opts)
	if got.Checks[1].Status != StatusFail || !got.Checks[1].Operational {
		t.Fatalf("missing vendor must be operational: %#v", got.Checks[1])
	}
	if got.Err == "" {
		t.Fatal("operational landing must surface as DepResult.Err so the exit code becomes 4")
	}
	if rep.Summary.ExitCode != 4 {
		t.Fatalf("missing vendor must exit 4, got %d", rep.Summary.ExitCode)
	}
	if rep.Coverage.NotCompared != 1 {
		t.Fatalf("coverage must report the gap: %#v", rep.Coverage)
	}
}

// TestLocalDirLandingDetectsExtraFile 负控③：副本里多出一个文件（结构级就该抓到）。
func TestLocalDirLandingDetectsExtraFile(t *testing.T) {
	_, d, opts, vendorTree := localDirFixture(t, "copy")
	if err := os.WriteFile(filepath.Join(vendorTree, "injected.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, rep := runLocalVerify(t, d, opts)
	if got.Checks[1].Status != StatusFail || got.Checks[1].Drift != DriftCritical {
		t.Fatalf("an injected file must be critical: %#v", got.Checks[1])
	}
	if rep.Summary.ExitCode != 2 {
		t.Fatalf("injected file must exit 2, got %d", rep.Summary.ExitCode)
	}
	if !strings.Contains(got.Checks[1].Detail, "injected.js") {
		t.Fatalf("the detail must name the offending path: %q", got.Checks[1].Detail)
	}
}

// TestLocalDirLandingSymlinkMode 覆盖 `linkMode: symlink` 的三种形态：
// 链接正确 → ok；悬空 → operational；被改指到别的目录 → critical。
//
// 该模式下落地物是链接本身，没有副本可重放；此前它完全没有检查（断链也 ✓）。
func TestLocalDirLandingSymlinkMode(t *testing.T) {
	root, d, opts, vendorTree := localDirFixture(t, "symlink")

	got, rep := runLocalVerify(t, d, opts)
	if got.Checks[1].Status != StatusOK {
		t.Fatalf("a correct symlink must be ok: %#v", got.Checks[1])
	}
	if rep.Summary.ExitCode != 0 {
		t.Fatalf("symlink mode must exit 0 when the link is intact, got %d", rep.Summary.ExitCode)
	}

	// 改指到另一个目录 → critical
	other := filepath.Join(root, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(vendorTree); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, vendorTree); err != nil {
		t.Fatal(err)
	}
	got, _ = runLocalVerify(t, d, opts)
	if got.Checks[1].Drift != DriftCritical {
		t.Fatalf("a retargeted symlink must be critical: %#v", got.Checks[1])
	}

	// 悬空链接 → operational（没装好，不是篡改）
	if err := os.Remove(vendorTree); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "gone"), vendorTree); err != nil {
		t.Fatal(err)
	}
	got, rep = runLocalVerify(t, d, opts)
	if got.Checks[1].Operational != true {
		t.Fatalf("a dangling symlink must be operational: %#v", got.Checks[1])
	}
	if rep.Summary.ExitCode != 4 {
		t.Fatalf("dangling symlink must exit 4, got %d", rep.Summary.ExitCode)
	}
}

// TestLocalDirMissingAnchorDegradesOnlyThatInput 是 v0.138 那次"放宽"的负控与边界证明。
//
// 放宽的**只有一种输入**：lock 里没有 dirDigest（没有锚点可比）。它从
// critical(2) 改判 not-applicable —— 常规 verify 不再因此变红，`--strict` 下退 4。
//
// 没有放宽的：锚点存在时的一切判定。真内容损坏（等长篡改副本）仍然 critical(2)；
// 内容未改仍然 ok(0)。第三条用例还刻意钉住一个**已知代价**：缺锚点 + 副本被改
// 时我们只能报"无法证明"，不能报"已确证篡改"——不能凭没有锚点就指控用户。
func TestLocalDirMissingAnchorDegradesOnlyThatInput(t *testing.T) {
	t.Run("缺锚点 + 副本干净 → not-applicable，常规 0，strict 4", func(t *testing.T) {
		_, d, opts, _ := localDirFixture(t, "copy")
		d.DirDigest = ""
		got, rep := runLocalVerify(t, d, opts)
		for i, c := range got.Checks {
			if c.Status != StatusNotApplicable {
				t.Fatalf("check[%d] must be not-applicable without an anchor: %#v", i, c)
			}
		}
		if got.Err != "" {
			t.Fatalf("a missing anchor is not an operational failure, got %q", got.Err)
		}
		if rep.Summary.ExitCode != 0 {
			t.Fatalf("without --strict a missing anchor stays 0, got %d", rep.Summary.ExitCode)
		}
		rep.Strict = true
		if got := rep.ExitCode(); got != 4 {
			t.Fatalf("--strict must turn a missing anchor into 4, got %d", got)
		}
	})

	t.Run("缺锚点 + 副本被改 → 仍只能 not-applicable（不得凭空指控）", func(t *testing.T) {
		_, d, opts, vendorTree := localDirFixture(t, "copy")
		d.DirDigest = ""
		if err := os.WriteFile(filepath.Join(vendorTree, "index.js"), []byte("module.exports=7;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		deepOpts := opts
		deepOpts.Deep = true
		got, rep := runLocalVerify(t, d, deepOpts)
		if got.DriftKind != DriftNone {
			t.Fatalf("without an anchor we must not claim tampering: %#v", got.Checks)
		}
		if rep.Summary.ExitCode != 0 {
			t.Fatalf("no anchor means no verdict, got exit %d", rep.Summary.ExitCode)
		}
		if !strings.Contains(got.Checks[0].Detail, "no dirDigest") {
			t.Fatalf("the detail must say why: %q", got.Checks[0].Detail)
		}
	})

	t.Run("锚点在 + 副本被改 → 仍然 critical(2)（本放宽未触及）", func(t *testing.T) {
		_, d, opts, vendorTree := localDirFixture(t, "copy")
		if err := os.WriteFile(filepath.Join(vendorTree, "index.js"), []byte("module.exports=8;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		deepOpts := opts
		deepOpts.Deep = true
		got, rep := runLocalVerify(t, d, deepOpts)
		if got.Checks[1].Drift != DriftCritical {
			t.Fatalf("a real content change must stay critical: %#v", got.Checks[1])
		}
		if rep.Summary.ExitCode != 2 {
			t.Fatalf("real corruption must stay exit 2, got %d", rep.Summary.ExitCode)
		}
	})
}

// TestLocalDirLandingAnchorsOnLockDigest 是"两侧同时被改"的判据：
//
// vendor 与源目录一致（内存中的比对看不出差异），但两者都已偏离 lock 的 dirDigest。
//
// 内容级必须按 dirDigest 报 critical，且明细里出现 dirDigest 不符——
// 否则"与源一致"会被读成"与 lock 一致"。
func TestLocalDirLandingAnchorsOnLockDigest(t *testing.T) {
	root, d, opts, vendorTree := localDirFixture(t, "copy")
	// 同时改源与副本（同一份字节）
	for _, p := range []string{
		filepath.Join(root, "kernel", "index.js"),
		filepath.Join(vendorTree, "index.js"),
	} {
		if err := os.WriteFile(p, []byte("module.exports=9;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	deepOpts := opts
	deepOpts.Deep = true
	got, rep := runLocalVerify(t, d, deepOpts)

	// 源检查先红（与 lock 的 dirDigest 不符）
	if got.Checks[0].Drift != DriftCritical {
		t.Fatalf("the source check must fail first: %#v", got.Checks[0])
	}
	if got.Content == nil || got.Content.ComputedDigest == d.DirDigest {
		t.Fatalf("the landing digest must differ from the lock anchor: %#v", got.Content)
	}
	if !strings.Contains(got.Checks[1].Detail, "dirDigest mismatch") {
		t.Fatalf("the landing check must name the dirDigest mismatch: %q", got.Checks[1].Detail)
	}
	if rep.Summary.ExitCode != 2 {
		t.Fatalf("both sides changed must exit 2, got %d", rep.Summary.ExitCode)
	}
}
