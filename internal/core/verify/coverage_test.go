package verify

import (
	"strings"
	"testing"
)

// TestCoverageCountsOnlyLandingComparisons 钉住 v0.138 的覆盖率口径：
// "比过"只指落地层真的得出了结论——通过，或已确证不符。
// "没装"（operational）与"对它不成立"（not-applicable）都不算比过。
//
// 为什么这条必须有测试：此前的末行 note 只看 `deep` 开关，于是 local-dir
// 一个文件都没比也打印 "every vendor file was hashed"。口径写在测试里，
// 才能防止下一次重构把"从结论数"改回"从开关推"。
func TestCoverageCountsOnlyLandingComparisons(t *testing.T) {
	cases := []struct {
		name        string
		checks      []CheckResult
		drift       DriftKind
		errText     string
		compared    int
		notCompared int
		notApplic   int
		ok          int
		critical    int
		operational int
		exit        int
	}{
		{
			name:     "landing ok 算比过",
			checks:   []CheckResult{{Check: CheckLanding, Status: StatusOK}},
			compared: 1, ok: 1, exit: 0,
		},
		{
			name: "landing critical 也算比过（已得出不符的结论）",
			checks: []CheckResult{{Check: CheckLanding, Status: StatusFail, Drift: DriftCritical,
				Detail: "content differs"}},
			drift: DriftCritical, compared: 1, critical: 1, exit: 2,
		},
		{
			name: "landing operational 不算比过",
			checks: []CheckResult{{Check: CheckLanding, Status: StatusFail, Operational: true,
				Detail: "vendor path is missing"}},
			errText:     "vendor path is missing",
			notCompared: 1, operational: 1, exit: 4,
		},
		{
			name:        "landing not-applicable 不算比过，也不是失败",
			checks:      []CheckResult{{Check: CheckLocalSnapshot, Status: StatusOK}, {Check: CheckLanding, Status: StatusNotApplicable, Detail: "not compared: local-dir"}},
			notCompared: 1, notApplic: 1, ok: 1, exit: 0,
		},
		{
			name:        "压根没有 landing 条目也算没比过（数组变短不得被读成通过）",
			checks:      []CheckResult{{Check: CheckRef, Status: StatusOK}},
			notCompared: 1, ok: 1, exit: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := Report{Dependencies: []DepResult{{
				Name: "local:widget", RefType: "local-dir", Checks: tc.checks,
				DriftKind: tc.drift, Err: tc.errText,
			}}}
			rep.Summarize()
			if rep.Coverage.Deps != 1 || rep.Coverage.Compared != tc.compared ||
				rep.Coverage.NotCompared != tc.notCompared {
				t.Fatalf("coverage = %#v, want compared=%d notCompared=%d",
					rep.Coverage, tc.compared, tc.notCompared)
			}
			if got := rep.Summary.NotApplicable; got != tc.notApplic {
				t.Fatalf("summary.notApplicable = %d, want %d", got, tc.notApplic)
			}
			if rep.Summary.OK != tc.ok || rep.Summary.Critical != tc.critical ||
				rep.Summary.Operational != tc.operational {
				t.Fatalf("summary = %#v", rep.Summary)
			}
			if rep.Summary.ExitCode != tc.exit {
				t.Fatalf("exit = %d, want %d", rep.Summary.ExitCode, tc.exit)
			}
			if tc.notCompared == 1 && len(rep.Coverage.NotComparedNames) != 1 {
				t.Fatalf("not-compared names must be recorded: %#v", rep.Coverage)
			}
		})
	}
}

// TestStrictTreatsUncoveredLandingAsIncomplete 钉住 v0.138 的 `--strict` 扩展：
// 显式声明 not-applicable 的依赖算"证明不完整"（退 4），而不是静默 0。
//
// 为什么单独一条：`--strict` 此前只作用于 expected（branch 前进），
// 于是"有依赖根本没被比对"这件事在严格模式下也照过。把它补上之后，
// 严格模式的语义从"预期更新也算失败"扩成"不接受说不清的状态"，
// 这条用例就是那个新语义的锚。
//
// 注意判据边界：只认**显式** not-applicable。一条 landing 条目被整个丢掉
// 属于畸形报告，v0.66 的优先级契约不为它改写（见 verify_test.go）。
func TestStrictTreatsUncoveredLandingAsIncomplete(t *testing.T) {
	uncovered := Report{Dependencies: []DepResult{{
		Name: "local:widget", RefType: "local-dir",
		Checks: []CheckResult{
			{Check: CheckLocalSnapshot, Status: StatusOK},
			{Check: CheckLanding, Status: StatusNotApplicable, Detail: "not compared: local-dir"},
		},
	}}}
	if got := uncovered.ExitCode(); got != 0 {
		t.Fatalf("without --strict an uncovered landing stays exit 0, got %d", got)
	}
	uncovered.Strict = true
	if got := uncovered.ExitCode(); got != 4 {
		t.Fatalf("--strict must turn an uncovered landing into exit 4, got %d", got)
	}
	// 预期更新 + 未覆盖：4 压过 1（证明不完整比可重试的漂移更需要先被看见）。
	uncovered.Dependencies[0].DriftKind = DriftExpected
	if got := uncovered.ExitCode(); got != 4 {
		t.Fatalf("coverage gap must outrank an expected update, got %d", got)
	}

	covered := Report{Strict: true, Dependencies: []DepResult{{
		Name: "local:widget", RefType: "local-dir",
		Checks: []CheckResult{{Check: CheckLanding, Status: StatusOK}},
	}}}
	if got := covered.ExitCode(); got != 0 {
		t.Fatalf("--strict must not fail a fully covered dependency, got %d", got)
	}
}

// TestNotApplicableIsNotAnAnnotation 钉住渲染侧的同一决定：
// not-applicable 不是结论，不该在 SARIF / GitHub 注解里变成"要修的东西"。
func TestNotApplicableIsNotAnAnnotation(t *testing.T) {
	rep := Report{
		Version: ReportVersion,
		Dependencies: []DepResult{{
			Name: "local:widget", RefType: "local-dir", DirDigest: "sha256:" + strings.Repeat("a", 64),
			Checks: []CheckResult{
				{Check: CheckLocalSnapshot, Status: StatusOK},
				{Check: CheckLanding, Status: StatusNotApplicable, Detail: "not compared: local-dir"},
			},
		}},
	}
	rep.Summarize()
	if rep.Summary.ExitCode != 0 {
		t.Fatalf("not-applicable must not change the exit code: %d", rep.Summary.ExitCode)
	}

	sarif, err := RenderSARIF(&rep, "test")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sarif), `"results": [`) && !strings.Contains(string(sarif), `"results": []`) {
		t.Fatalf("not-applicable must not emit a SARIF result:\n%s", sarif)
	}
	if got := RenderGitHub(&rep); got != "" {
		t.Fatalf("not-applicable must not emit an annotation, got %q", got)
	}
}
