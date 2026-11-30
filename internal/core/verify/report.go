// Package verify 实现 `ngm verify` 的三级检查与退出码契约。
//
// 规范唯一事实源：
//
//	architecture/observability.md §ngm verify   三级检查、driftKind、退出码
//	architecture/locking.md §更新策略           verify 的职责边界（检查漂移）
//	architecture/trust-model.md                 信任链：能证明什么、不能证明什么
//	development/v0.1-plan.md M5                 任务与验收
//
// 三级检查（默认全开，--deep 为可选增强）：
//
//	检查一 ref → commit  重新解析 refType，与 lock 对比 → 漂移分类
//	检查二 digest 重放   从 mirror 的同一 commit 重建清单、重算 digest，与 lock 对比
//	检查三 落地完整性    content store 元数据 + vendor 树（--deep 追加逐文件哈希）
//
// 设计纪律：
//
//   - **判定与渲染分离**：本包只产出 Report，退出码由 Report.Summary.ExitCode 承载，
//     CLI 只负责把它渲染成 human 或 --json。这样两种输出必然共享同一份判定。
//   - **不完整的校验不得被读作"通过"**：操作性失败（网络/资源缺失）使该依赖
//     标记 Err，并让整体退出码为 4——即使其余依赖全部匹配。
//   - **不猜测**：无法证明快进时按"非预期漂移"处理（保守），而不是默认放行。
package verify

import (
	"encoding/json"

	"github.com/idcu/ngm/internal/core/errs"
)

// ReportVersion 是 --json 报告的 schema 版本。
//
// 与 lockfileVersion / 清单规范版本无关：报告是 CLI 的对外契约，
// 不与仓库格式绑定，因此单独演进。
//
// v2（v0.138）：新增 `status: "not-applicable"`、`coverage`、`dirDigest`。
// 加版本号而不是悄悄加字段，是因为 `not-applicable` 是一个**新的状态取值**：
// 只认 "ok"/"fail" 的严格消费者必须有机会察觉，而不是把一个未知取值
// 当成"非 ok 即失败"来读——那恰好会把"没检查"读成"检查不过"。
const ReportVersion = 2

// 检查名（也用于 --json 的 `checks[].check`）。
const (
	// CheckRef 检查一：ref → commit。
	CheckRef = "ref"
	// CheckDigest 检查二：digest 重放。
	CheckDigest = "digest"
	// CheckBinding 检查二·绑定：subtreeOid 必须等于 commit:subPath 的 tree 对象。
	CheckBinding = "binding"
	// CheckLanding 检查三：落地完整性。
	CheckLanding = "landing"
	// CheckLocalSnapshot 是 local-dir 来源的专用检查：重算目录 dirDigest
	// 并与 lock 的锚点比对（ADR-052）。它替代 ref + digest 两项 git 专属检查。
	CheckLocalSnapshot = "local-snapshot"
)

// 检查状态。
const (
	// StatusOK 表示该检查通过。
	StatusOK = "ok"
	// StatusFail 表示该检查未通过（含"未能完成"）。
	StatusFail = "fail"
	// StatusNotApplicable 表示这条检查**没有可施加的对象**，因此既不是通过也不是失败。
	//
	// 与 fail + operational 的区别：后者是"该查却没查成"（资源缺失、网络失败，
	// 退 4），前者是"这条检查对这类来源不成立"（例如 local-dir 没有 Git 形状的
	// binding）。把它写成 fail 会让退出码说谎，写成 ok 会让覆盖率说谎；因此必须有
	// 第三种状态，并让 `coverage` 如实统计它（v0.138）。
	StatusNotApplicable = "not-applicable"
)

// DriftKind 是漂移分类，取值为 observability.md 定义的三种之一。
//
// 它决定了退出码与"是否阻断构建"，因此是本命令最重要的输出字段：
// CI 只应依赖 `driftKind` 与退出码，不应解析人类文本。
type DriftKind string

const (
	// DriftNone 表示无漂移（--json 中省略该字段）。
	DriftNone DriftKind = ""
	// DriftExpected 预期更新：branch 快进。默认不阻断（--strict 时 exit 1）。
	DriftExpected DriftKind = "expected"
	// DriftUnexpected 非预期漂移：tag 被重打 / 分支历史被改写（--allow-drift 可降级为 0）。
	DriftUnexpected DriftKind = "unexpected"
	// DriftCritical 严重事件：digest 重放不匹配或落地内容被篡改。始终 exit 2。
	DriftCritical DriftKind = "critical"
)

// Rank 返回分类的严重度，用于聚合多个检查的结论（critical > unexpected > expected > none）。
func (k DriftKind) Rank() int {
	switch k {
	case DriftCritical:
		return 3
	case DriftUnexpected:
		return 2
	case DriftExpected:
		return 1
	default:
		return 0
	}
}

// CheckResult 是单个检查的结果。
type CheckResult struct {
	// Check 是检查名：ref / binding / digest / landing。
	Check string `json:"check"`
	// Status 是 ok / fail。
	Status string `json:"status"`
	// Drift 是该检查贡献的漂移分类（通过或无漂移时为空）。
	Drift DriftKind `json:"driftKind,omitempty"`
	// Detail 是给用户看的细节（失败时必填，--json 中用于诊断）。
	Detail string `json:"detail,omitempty"`
	// Operational 为 true 表示该检查**未能完成**（网络/资源问题），
	// 而不是得出了"有问题"的结论。区别很重要：前者不该被当成判定。
	Operational bool `json:"operational,omitempty"`
}

// ContentMismatch 是内容级对账里的一条可定位差异。
//
// Expected/Actual 对普通文件是完整 sha256；Human 渲染会截断到 12 位。
// Kind 取值：content / size / type / symlink-target / missing-in-vendor /
// missing-in-store / symlink-escape / meta / digest。
type ContentMismatch struct {
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	Expected string `json:"expected,omitempty"`
	Actual   string `json:"actual,omitempty"`
}

// ContentProof 是一次内容级（--content / --level=content）对账的读数。
//
// 取舍必须写在数据里：lock 只有**聚合** digest（archiveDigest/moduleDigest），
// 没有逐 blob 的哈希清单。因此 ExpectedDigest 来自 lock；逐文件 Expected 来自
// content store 的**已安装字节**（ExpectedSource）。只有聚合 digest 能证明
// "store 与 lock 一致"；逐文件哈希只能证明"vendor 与 store 一致"并定位文件。
type ContentProof struct {
	Level          string            `json:"level"`
	ExpectedDigest string            `json:"expectedDigest"`
	ComputedDigest string            `json:"computedDigest,omitempty"`
	ExpectedSource string            `json:"expectedSource"`
	Files          int               `json:"files"`
	Symlinks       int               `json:"symlinks"`
	Mismatches     []ContentMismatch `json:"mismatches,omitempty"`
}

// DepResult 是单个依赖的三级检查汇总。
type DepResult struct {
	// Name / Ref / RefType / SubPath / Commit / content digest / VendorPath 回显 lock 声明，
	// 让 --json 的消费者无需再读 ngm.lock。模块条目的 archiveDigest 为空，
	// 使用 moduleDigest/subtreeOid/version。
	Name          string `json:"name"`
	Ref           string `json:"ref"`
	RefType       string `json:"refType"`
	SubPath       string `json:"subPath,omitempty"`
	Commit        string `json:"commit"`
	ArchiveDigest string `json:"archiveDigest"`
	ModuleDigest  string `json:"moduleDigest,omitempty"`
	SubtreeOid    string `json:"subtreeOid,omitempty"`
	Version       string `json:"version,omitempty"`
	// DirDigest 是 local-dir 来源的内容锚点（archiveDigest 对本地目录不成立）。
	//
	// 回显它有两个用处：`--json` 的消费者能看出"这个依赖的锚点是目录摘要"，
	// 人读输出也有东西可显示——local-dir 没有 commit，此前那一列是空的（v0.138）。
	DirDigest  string `json:"dirDigest,omitempty"`
	VendorPath string `json:"vendorPath,omitempty"`

	// ResolvedCommit 是本次重新解析得到的 commit。与 Commit 不同即表示 ref 已移动。
	ResolvedCommit string `json:"resolvedCommit,omitempty"`
	// DriftKind 是聚合后的漂移分类（空 = 匹配且落地完整）。
	DriftKind DriftKind `json:"driftKind,omitempty"`
	// Stale 为 true 表示 ref 对比基于本地 mirror 快照（--offline）。
	// 此时"未漂移"只对快照成立——上游可能已经移动，必须如实告知消费者。
	Stale bool `json:"stale,omitempty"`
	// Checks 是三级检查的结果，按执行顺序（ref → digest → landing）。
	Checks []CheckResult `json:"checks"`
	// Remediation 是给用户的下一步建议（human 输出的 `→` 行）。
	Remediation string `json:"remediation,omitempty"`
	// Err 是操作性失败的描述。非空表示校验未能完成，整体退出码为 4。
	Err string `json:"error,omitempty"`
	// Content 是内容级对账的读数；仅 --content / --level=content 时出现。
	Content *ContentProof `json:"content,omitempty"`
	// ErrHint 是**那个错误自己带的建议**（沿包装链找第一条非空的）。
	//
	// 为什么要有这个字段（v0.35）：`res.Err = merr.Error()` 只留 message，
	// 而最能说清"接下来做什么"的往往是**最贴近成因的那一层**——
	// 权限层知道要往 `permissions.allow` 里加哪个 host，mirror 层知道
	// "run once without --offline"。丢掉它，报告就只能给一句通用的建议
	// （实测：`ngm install` 对"权限被拒"是错的下一步——它也会被拒）。
	ErrHint string `json:"errorHint,omitempty"`
}

// Summary 是报告聚合，也是退出码的唯一来源。
type Summary struct {
	Total int `json:"total"`
	// OK 是三级检查全部通过、且无漂移的依赖数。
	OK int `json:"ok"`
	// Expected / Unexpected / Critical 按 driftKind 计数。
	Expected   int `json:"expected"`
	Unexpected int `json:"unexpected"`
	Critical   int `json:"critical"`
	// Operational 是未能完成校验的依赖数（网络/资源缺失）。
	Operational int `json:"operational"`
	// NotApplicable 是"至少有一条检查对该来源不成立"的依赖数。
	//
	// 它不参与 ExitCode 的常规判定（既不是结论也不是资源缺失）；
	// `--strict` 会把它当作"证明不完整"处理（见 Report.ExitCode）。
	NotApplicable int `json:"notApplicable,omitempty"`
	// ExitCode 是本次 verify 的全局退出码：0 / 1 / 2 / 4。
	// 3 由 CLI 层在"lock 缺失或非法"等场景直接返回，不出现在本报告里。
	ExitCode int `json:"exitCode"`
}

// Coverage 是"落地层到底覆盖了多少依赖"的读数（v0.138）。
//
// 为什么单独一张表：此前的末行 note 只看 `deep` 开关，于是 local-dir 依赖
// **一个文件都没比**，输出仍写着 "every vendor file was hashed"。覆盖率必须
// 从实际结论里数出来，而不是从开关推出来——这是那句话唯一可靠的来源。
type Coverage struct {
	// Deps 是本次参与校验的依赖数（含被 `<dep>` 过滤后的子集）。
	Deps int `json:"deps"`
	// Compared 是落地层真正比对过的依赖数（通过，或已确证不符）。
	Compared int `json:"compared"`
	// NotCompared 是落地层没比成的依赖数（资源缺失 / 对该来源不成立）。
	NotCompared int `json:"notCompared"`
	// NotComparedNames 是上面那批依赖的名字，按 lock 顺序（报告要可 diff）。
	NotComparedNames []string `json:"notComparedNames,omitempty"`
}

// Report 是一次 verify 的完整结果。
type Report struct {
	Version      int         `json:"version"`
	Level        string      `json:"level"` // structure | content
	Offline      bool        `json:"offline"`
	Deep         bool        `json:"deep"`
	Strict       bool        `json:"strict"`
	AllowDrift   bool        `json:"allowDrift"`
	Dependencies []DepResult `json:"dependencies"`
	Summary      Summary     `json:"summary"`
	// Coverage 是落地层的覆盖率读数（由 Summarize 计算，来自各依赖的真实结论）。
	Coverage Coverage `json:"coverage"`
	// Notes 是"这份报告怎么来的"的补充说明（v0.102）。
	//
	// 第一个使用者是选择性 verify：过滤 lock 时会把 requiredBy 裁剪到子集内，
	// 被丢掉几条边必须说出来——否则 `--json` 的消费者会把一份裁剪过的图
	// 当成完整图。人读那侧打印同样的句子。
	Notes []string `json:"notes,omitempty"`
	// Gates 记录附加判定层（签名 / 沙箱）的结论。
	//
	// 这些层能把 summary.exitCode 抬到 2，却不属于 dependencies 的漂移结论；
	// 没有这张表，--json 的消费者只会看到"依赖全绿却 exit 2"（2026-11-23 P2）。
	Gates []GateResult `json:"gates,omitempty"`
}

// GateResult 是一条附加判定层的机器可读结论。
type GateResult struct {
	Name     string `json:"name"`
	Enabled  bool   `json:"enabled"`
	ExitCode int    `json:"exitCode"`
	Status   string `json:"status"` // pass | fail
}

// ExitCode 依据 observability.md 的退出码契约计算最终退出码。
//
// 优先级（高 → 低）：
//
//	2  完整性失败：digest 重放不匹配 / vendor 或 content store 被篡改。
//	   **最高**：它是唯一"内容已被证明不对"的信号，也是唯一禁止构建的信号。
//	   --allow-drift **不**降级它（observability.md："critical → 阻断，exit 2"）。
//	4  操作性失败：有依赖因网络/资源缺失而未能完成校验。
//	   不完整的校验不得被读作"完整性通过"——但 2 同样不是"通过"，
//	   所以"已确证篡改"必须压过"没查成"（见下）。
//	1  非预期漂移（tag 重打 / 分支改写）；--allow-drift 降级为 0。
//	1  仅有预期更新且给了 --strict；否则 0。
//	0  全部匹配。
//
// **v0.105 调整了 2 与 4 的先后**（此前是 4 优先）。原注释的理由是
// "不完整的校验不得被读作完整性通过"——它排除了 0/1，但没排除 2。
// 而一个依赖可以**同时**满足两件事：landing 已确证被改（critical）＋
// ref 检查撞上网络失败（Err）。此时退 4 的后果是 CI 把"已证明被篡改"
// 当成"资源缺失、可重试"，于是重试而不阻断。
//
// 注意 --strict 与 --allow-drift 同时给出时的语义：两者作用于**不同**的分类
// （strict → expected，allow-drift → unexpected），互不抵消，因此可能出现
// "expected 被升级、unexpected 被降级"的组合结果。文档未规定二者互斥，故不报错。
func (r *Report) ExitCode() int {
	var hasOperational, hasCritical, hasUnexpected, hasExpected bool
	for i := range r.Dependencies {
		d := &r.Dependencies[i]
		// 先读分类，再看 Err：顺序反了（`if d.Err != "" { continue }`）
		// 就会让这一条依赖的 critical 被整体丢弃——那正是 v0.105 修的缺陷。
		switch d.DriftKind {
		case DriftCritical:
			hasCritical = true
		case DriftUnexpected:
			hasUnexpected = true
		case DriftExpected:
			hasExpected = true
		}
		if d.Err != "" {
			hasOperational = true
		}
	}

	switch {
	case hasCritical:
		return errs.CodeDigestMismatch.ExitCode()
	case hasOperational:
		return errs.CodeGitFetch.ExitCode()
	// v0.138：`--strict` 不再只管"预期更新"。它现在的完整语义是
	// "不接受任何'说不清'的状态"：预期更新算失败（退 1），
	// **声明了 not-applicable 的依赖也算失败**（退 4，证明不完整）。
	//
	// 为什么用 4 而不是 1：这两类问题该做的动作不同。1 = "远端变了，更新锁"，
	// 4 = "证明缺了一块，先把资源补齐再谈结论"。把它们压成同一个码，
	// CI 就只能看到"红"，看不到"红在哪一层"——正是本轮要收口的那种含糊。
	//
	// 判据只认**显式**的 not-applicable，不认"数组里根本没有 landing 条目"：
	// 后者是畸形报告（构造出来的 Report），若也升级就会改变既有优先级契约
	// （v0.66 冻结的 precedence 测试用不含 checks 的夹具）；而覆盖率那边
	// 仍会把两种情况都算作"没比过"——显示要诚实，退出码只对该负责的状态负责。
	//
	// 位置在 unexpected 之前：4（证明不完整）比 1（可重试的漂移）更需要先被看见。
	case r.Strict && r.HasUncheckedDeps():
		return errs.CodeGitFetch.ExitCode()
	case hasUnexpected && !r.AllowDrift:
		return errs.CodeRefDrift.ExitCode()
	case hasExpected && r.Strict:
		return errs.CodeRefDrift.ExitCode()
	default:
		return 0
	}
}

// HasUncheckedDeps 报告是否存在"显式声明某条检查不成立"的依赖。
//
// 只认 `status: not-applicable`（不接受"数组里没有 landing 条目"这种畸形输入）：
// `--strict` 负责的是"我们明知没比却放行"的状态，不是替畸形报告兜底。
// 现场遍历而不是读 Summary 缓存：ExitCode 可能在 Summarize 之前被调用。
func (r *Report) HasUncheckedDeps() bool {
	for i := range r.Dependencies {
		if r.Dependencies[i].HasNotApplicable() {
			return true
		}
	}
	return false
}

// Summarize 依据 Dependencies 重新计算 Summary（含 ExitCode）并写回。
//
// 必须在所有依赖检查完成后调用一次；Report 的其他字段不受影响。
func (r *Report) Summarize() {
	s := Summary{Total: len(r.Dependencies)}
	cov := Coverage{Deps: len(r.Dependencies)}
	for i := range r.Dependencies {
		d := &r.Dependencies[i]
		// 先按 driftKind 归类，再单独累加 operational。
		//
		// 旧实现（v0.105 之前）在 `d.Err != ""` 时先 continue，于是同一个依赖
		// 若既"已确证被篡改"又"另有检查没完成"，`critical` 会停在 0，
		// 而 ExitCode 仍是 2——汇总与退出码自相矛盾。
		// 两个计数描述的是**不同问题**（内容对不对 / 检查有没有做完），
		// 允许同一个依赖同时落入两类，因此 Critical + Operational 之和可以大于 Total。
		switch d.DriftKind {
		case DriftCritical:
			s.Critical++
		case DriftUnexpected:
			s.Unexpected++
		case DriftExpected:
			s.Expected++
		default:
			if d.Err == "" {
				s.OK++
			}
		}
		if d.Err != "" {
			s.Operational++
		}
		if d.HasNotApplicable() {
			s.NotApplicable++
		}
		// 覆盖率只认"落地层真的比过"：通过或已确证不符都算比过，
		// 而"没装"（operational）与"对它不成立"（not-applicable）都不算。
		if d.LandingCompared() {
			cov.Compared++
		} else {
			cov.NotCompared++
			cov.NotComparedNames = append(cov.NotComparedNames, d.Key())
		}
	}
	s.ExitCode = r.ExitCode()
	r.Summary = s
	r.Coverage = cov
}

// HasNotApplicable 报告该依赖是否有"对该来源不成立"的检查。
func (d *DepResult) HasNotApplicable() bool {
	for _, c := range d.Checks {
		if c.Status == StatusNotApplicable {
			return true
		}
	}
	return false
}

// LandingCompared 报告落地层是否真的比对过。
//
// 口径（v0.138）：只有 landing 检查得出**结论**才算比过——
// `ok`，或 `fail` 但**不是** operational（即"已确证不符"）。
// `not-applicable`、`fail + operational`、以及压根没有 landing 条目，
// 一律算没比过：一句话不能说比没比过的东西。
func (d *DepResult) LandingCompared() bool {
	for _, c := range d.Checks {
		if c.Check != CheckLanding {
			continue
		}
		if c.Status == StatusNotApplicable {
			return false
		}
		return !c.Operational
	}
	return false
}

// Key 返回与 lock 同口径的依赖标识（name 或 name#subPath），用于覆盖率名单。
func (d *DepResult) Key() string {
	if d.SubPath == "" {
		return d.Name
	}
	return d.Name + "#" + d.SubPath
}

// Marshal 返回确定格式的 --json 字节流。
//
// 格式纪律与 lock / mappings 一致：2 空格缩进、LF、文件末尾单个换行、
// 字段顺序由 struct 声明固定。CI 解析 --json 时不得受格式抖动影响。
func (r *Report) Marshal() ([]byte, error) {
	out := *r
	if out.Dependencies == nil {
		out.Dependencies = []DepResult{}
	}
	for i := range out.Dependencies {
		if out.Dependencies[i].Checks == nil {
			out.Dependencies[i].Checks = []CheckResult{}
		}
	}
	data, err := json.MarshalIndent(&out, "", "  ")
	if err != nil {
		return nil, errs.Wrap(errs.CodeConfigInvalid, "marshal verify report", "", err)
	}
	return append(data, '\n'), nil
}
