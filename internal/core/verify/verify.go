package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"gitee.com/idcu-go/modproof"

	"github.com/idcu/ngm/internal/core/digest"
	"github.com/idcu/ngm/internal/core/errs"
	"github.com/idcu/ngm/internal/core/git"
	"github.com/idcu/ngm/internal/core/localfs"
	"github.com/idcu/ngm/internal/core/lock"
	"github.com/idcu/ngm/internal/core/resolve"
	"github.com/idcu/ngm/internal/core/vendor"
)

// digestCache 让同一 (mirror, commit) 的整仓 digest 只重放一次。
//
// 一个集合仓库的多个模块常常指向同一个 commit；没有这个缓存，verify 会为
// 每个模块重放一遍整棵树。失败不缓存：调用方可能刷新 mirror 后重试。
type digestCache struct {
	mu sync.Mutex
	m  map[string]*digestEntry
}

type digestEntry struct {
	done   chan struct{}
	digest string
	err    error
}

func newDigestCache() *digestCache {
	return &digestCache{m: map[string]*digestEntry{}}
}

func (c *digestCache) build(ctx context.Context, opts git.Options, mirrorPath, commit string) (string, error) {
	key := mirrorPath + "\x00" + commit
	c.mu.Lock()
	if e, ok := c.m[key]; ok {
		c.mu.Unlock()
		<-e.done
		return e.digest, e.err
	}
	e := &digestEntry{done: make(chan struct{})}
	c.m[key] = e
	c.mu.Unlock()

	e.digest, e.err = git.BuildArchiveDigest(ctx, opts, mirrorPath, commit)
	close(e.done)
	if e.err != nil {
		c.mu.Lock()
		delete(c.m, key)
		c.mu.Unlock()
	}
	return e.digest, e.err
}

// DefaultConcurrency 是依赖级并发度的默认值。
//
// 取 8 的依据是本机实测（100 依赖、8 核）：
//
//	并发 4   online 5.09s / offline 2.81s
//	并发 8   online 3.37s / offline 1.97s
//	并发 16  online 3.32s / offline 1.92s   ← 已无收益
//
// 也就是说 8 是曲线的拐点：再往上只是让磁盘与进程表更挤，而小机器上
// 并发过高反而更差。并行的对象是**外部 git 进程的等待**，不是 CPU 计算。
const DefaultConcurrency = 8

// Options 控制一次 verify。
//
// 所有外部依赖都以参数注入（而非在包内读环境变量），使本包可测试、且
// --offline 的"绝不触网"承诺由调用方通过 EnsureMirror 明确表达。
type Options struct {
	// Offline 为 true 时绝不触网：ref 对比退化为本地 mirror 快照，结果标记 stale。
	Offline bool
	// Deep 为 true 时对 vendor 树做逐文件内容哈希（默认只比结构与元数据）。
	Deep bool
	// Strict 为 true 时把"预期更新"也视为失败（退出码 1）。
	Strict bool
	// AllowDrift 为 true 时不因"非预期漂移"失败（退出码 0）。不影响 critical。
	AllowDrift bool

	// MirrorRoot 是层 1 根目录（ref 对比与 digest 重放都基于它）。
	MirrorRoot string
	// ModuleCacheRoot 是层 1.5 根目录（partial clone 模块缓存，ADR-034）。
	//
	// 非空时，模块条目在 mirror 缺失/离线的情况下可复用它完成 binding/digest 检查；
	// 它不替代 mirror，也不宣称任意 ref 可离线重放。
	ModuleCacheRoot string
	// ContentRoot 是层 2 根目录。
	ContentRoot string
	// VendorRoot 是层 3 根目录（调用方已按 vendor.mode 展开为 local / global）。
	VendorRoot string

	// GitOpts 是 git 子进程选项（含 Secrets 脱敏集合）。
	GitOpts git.Options
	// Protocol 是访问远端时使用的协议。
	Protocol resolve.Protocol

	// Concurrency 是依赖级并发度；<=0 时用 DefaultConcurrency。
	//
	// 并行的不是哈希（那部分很便宜），而是**等待 git 子进程**——
	// 复盘 §3.3 已确认 verify 的成本几乎全在 spawn 上。
	Concurrency int

	// ResolveRemoteRef 在**在线**模式下把 ref 解析为 commit，**不传输对象**。
	//
	// 为什么要单独一个注入点（ADR-010）：ref 判定只需要远端自己广播的 refs
	// （一次 `ls-remote`），不需要先把对象搬下来。注入点存在是因为 URL / 协议 /
	// 凭证都在调用方，本包不该知道。
	//
	// nil 表示按老办法——从本地 mirror 解析（`--offline` 走这条）。
	ResolveRemoteRef func(ctx context.Context, repo resolve.Canonical, ref string, refType resolve.RefType) (string, error)

	// EnsureMirror 确保层 1 就绪并返回裸仓库路径。
	//
	// 非 --offline 时通常是"缺失即 clone、存在即增量 fetch"；
	// --offline 时必须是"只返回已存在的 mirror，缺失即报 CodeGitFetch"。
	// 这一处注入即区分了两种模式，本包不再自行判断是否触网。
	EnsureMirror func(ctx context.Context, repo resolve.Canonical) (string, error)

	// ProjectRoot 是项目根绝对路径，local-dir 来源的 sourcePath 相对它解析。
	ProjectRoot string
	// ResolveLocalDir 为 local-dir 来源重算目录内容锚点（dirDigest）。
	// 由调用方注入（localfs.BuildDirDigest）；nil 时 local-dir 依赖无法验证（operational fail）。
	ResolveLocalDir func(root string) (string, error)
	// ResolveLocalRepo 为 local-git 来源把 lock 的 localRepo 解析为本地 git 仓绝对路径。
	// 返回路径直接作为 objectPath（不经过 mirror 拉取、不需要 net 权限）。
	ResolveLocalRepo func(projectRoot, localRepo string) (string, error)
	// LocalGitObjectPath 是 verifyOne 解析出的 local-git 本地仓路径，
	// 供 resolveTargetRef 在不触网的前提下解析 ref（ADR-052）。
	LocalGitObjectPath string
}

// Run 对 lock 中的依赖逐个执行三级检查。
//
// 返回的 error 只表示**无法开始或无法继续**的致命错误（lock 非法、slug 非法）。
// 单个依赖的网络/资源失败记录在该依赖的 Err 字段，并让整体退出码为 4——
// 这样一次 --json 调用能同时呈现"哪几条断定失败"与"哪几条没查完"。
func Run(ctx context.Context, lf *lock.File, opts Options) (Report, error) {
	level := "structure"
	if opts.Deep {
		level = "content"
	}
	rep := Report{
		Version:      ReportVersion,
		Level:        level,
		Offline:      opts.Offline,
		Deep:         opts.Deep,
		Strict:       opts.Strict,
		AllowDrift:   opts.AllowDrift,
		Dependencies: []DepResult{},
	}
	if lf == nil {
		return rep, errs.New(errs.CodeConfigInvalid, "no lock file to verify", "")
	}
	if err := lf.Validate(); err != nil {
		return rep, err
	}

	// 并发执行：verify 的成本几乎全在 git 子进程启动（复盘 §3.3），而各依赖的
	// 检查彼此独立（各自一个 mirror；同一 mirror 的并发由 vendor.Mirror 的
	// 按路径加锁保证），因此可以并行摊掉这段等待。
	//
	// **结果必须按 lock 顺序**落位：报告要可 diff、可快照，顺序不能随调度抖动。
	// 因此写入 results[i] 而不是 append。
	store := vendor.NewContentStore(opts.ContentRoot)
	conc := opts.Concurrency
	if conc <= 0 {
		conc = DefaultConcurrency
	}
	if len(lf.Dependencies) < conc {
		conc = len(lf.Dependencies)
	}
	results := make([]DepResult, len(lf.Dependencies))
	cache := newDigestCache()

	var (
		mu    sync.Mutex
		fatal error
		wg    sync.WaitGroup
		sem   = make(chan struct{}, conc)
	)
	for i := range lf.Dependencies {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()

			res, err := verifyOne(ctx, &lf.Dependencies[i], store, opts, cache)

			mu.Lock()
			defer mu.Unlock()
			results[i] = res
			if err != nil && fatal == nil {
				fatal = err
			}
		}(i)
	}
	wg.Wait()
	if fatal != nil {
		return rep, fatal
	}
	rep.Dependencies = results

	rep.Summarize()
	return rep, nil
}

// verifyOne 对单个依赖执行三级检查。
//
// error 只用于"连检查都无法进行"的致命情况；网络/资源类失败写进 DepResult.Err，
// 让其余依赖仍能得到结论（部分报告比中止更有用）。
// verifyLocalDir 验证 local-dir 来源（ADR-052）。
//
// 证明链有两项：重算源目录 dirDigest 并与 lock 的锚点比对（local-snapshot），
// 以及比对落地副本（landing）。目录内容被改 → 摘要不同 → DriftCritical（exit 2）。
// 它天然离线：不查 ref、不重放 git tree，因此 --offline 也有完整结论。
//
// 为什么把 landing 单独放一层而不是"算完源摘要就返回"（v0.138）：
// 源目录通过只证明"源没变"，不证明"vendor 里放着的是同一份字节"。
// 此前这一支直接 return，于是 vendor 树被整棵删掉、或副本被改，
// `verify` 仍报 `✓ match`，而末行还在说"每个 vendor 文件都已哈希"。
func verifyLocalDir(d *lock.Dependency, opts Options, res DepResult) (DepResult, error) {
	res, _ = verifyLocalDirSnapshot(d, opts, res)
	// 源目录已确证不符时，落地层"与源一致"就不再是"与 lock 一致"——
	// 这个区别必须写进 detail，否则一行 ✓ 会盖过上面那条 ✗。
	sourceFailed := res.DriftKind == DriftCritical
	landing, proof := localDirLanding(d, opts, sourceFailed)
	res.Content = proof
	res.Checks = append(res.Checks, landing)
	// 与 git 依赖同一口径（v0.102/v0.138）：落地层"没能比对"必须让整体退出码变成 4。
	// 只补一次，且不覆盖 critical 的结论。
	if landing.Operational && res.Err == "" {
		res.Err = landing.Detail
		res.ErrHint = "run `ngm install` to materialize the missing resources"
	}
	res.DriftKind = aggregateDrift(res.Checks)
	res.Remediation = remediationFor(&res)
	return res, nil
}

// localDirLanding 是 local-dir 的落地层检查。
//
// 参照物不来自 content store：local-dir **从不写 store**（install 侧只做源目录
// 校验 + 复制），因此 store 里永远没有这个 digest。可用参照物有两个：
//
//	源目录    结构/逐文件比对的一端（与 git 依赖的 vendor↔store 同一种判定）
//	dirDigest 内容级重放的**权威锚点**（lock 里记的那一份）
//
// 分工与 git 依赖完全同轴：
//
//	默认（结构）  比路径集合 / symlink 目标 / 文件大小（只 stat，不读字节）
//	--content     追加"从落地字节重放 dirDigest 并与 lock 比"，以及逐文件哈希
//
// `linkMode: symlink` 是第三种形态：落地的是指向源目录的链接，**没有副本可重放**，
// 因此只校验链接仍解析到 lock 记录的源目录（悬空 = 没装好；指错 = 落地被换）。
func localDirLanding(d *lock.Dependency, opts Options, sourceFailed bool) (CheckResult, *ContentProof) {
	if d.DirDigest == "" {
		return CheckResult{Check: CheckLanding, Status: StatusNotApplicable,
			Detail: "not compared: ngm.lock has no dirDigest for this local directory"}, nil
	}
	if opts.VendorRoot == "" {
		return CheckResult{Check: CheckLanding, Status: StatusNotApplicable,
			Detail: "not compared: no vendor root is configured"}, nil
	}
	rel := vendor.VendorPathFor(d.VendorPath, d.SubPath)
	if !lock.IsSafeVendorPath(rel) {
		// 与 git 依赖同一道读取端白名单：越界条目连 stat 都不做（S1-4）。
		return CheckResult{Check: CheckLanding, Status: StatusFail, Drift: DriftCritical,
			Detail: "lock path escapes the vendor root: " + rel + " (refused to look at it)"}, nil
	}
	tree := filepath.Join(opts.VendorRoot, filepath.FromSlash(rel))

	info, err := os.Lstat(tree)
	if err != nil {
		if os.IsNotExist(err) {
			return localDirLandingOperational("vendor path is missing: " + tree + "; run `ngm install` to materialize it")
		}
		return localDirLandingOperational("cannot stat the vendor path: " + err.Error())
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return localDirLandingLink(d, opts, tree)
	}
	if !info.IsDir() {
		return CheckResult{Check: CheckLanding, Status: StatusFail, Drift: DriftCritical,
			Detail: "vendor path is not a directory: " + tree}, nil
	}

	src, serr := localDirSourcePath(d, opts)
	if serr != nil {
		return localDirLandingOperational("cannot locate the source directory: " + serr.Error())
	}

	var vr vendor.VerifyResult
	if opts.Deep {
		vr, err = vendor.VerifyVendorTree(tree, src)
	} else {
		vr, err = vendor.VerifyVendorTreeShallow(tree, src)
	}
	if err != nil {
		return localDirLandingOperational("cannot compare the vendor tree with the source directory: " + err.Error())
	}
	// 源目录里的 ngm.json / .git / node_modules 等本来就被 local-dir 排除集跳过：
	// CopyTree 不复制、BuildDirDigest 不计入。结构比对是直接扫源目录的，必须按
	// 同一集合过滤，否则 vendor 里"本来就不该有"的 ngm.json 会被判成缺失
	// （0.104.0 回归：正常的 copy 落地也 exit 2）。
	vr = filterExcludedLocalDirMismatches(vr)

	var critical []string
	var proof *ContentProof
	if opts.Deep {
		// 内容级的**权威**判据：从落地字节重放 dirDigest，与 lock 里那一份比。
		// 与源目录的一致性只是定位手段——两侧同时被改时它看不出来，而 lock 能。
		landingDigest, derr := localfs.BuildDirDigest(tree)
		if derr != nil {
			return localDirLandingOperational("cannot replay the vendor dirDigest: " + derr.Error())
		}
		proof = &ContentProof{
			Level:          "content",
			ExpectedDigest: d.DirDigest,
			ComputedDigest: landingDigest,
			ExpectedSource: "ngm.lock dirDigest (local-dir); per-file expected bytes come from the source directory",
			Files:          vr.Files,
			Symlinks:       vr.Symlinks,
			Mismatches:     []ContentMismatch{},
		}
		for _, m := range vr.Details {
			proof.Mismatches = append(proof.Mismatches, ContentMismatch{
				Path: m.Path, Kind: m.Kind, Expected: m.Expected, Actual: m.Actual,
			})
		}
		if landingDigest != d.DirDigest {
			critical = append(critical, fmt.Sprintf(
				"vendor dirDigest mismatch: the landed tree hashes to %s but ngm.lock says %s",
				shortDigest(landingDigest), shortDigest(d.DirDigest)))
			proof.Mismatches = append(proof.Mismatches, ContentMismatch{
				Path: ".", Kind: "digest", Expected: d.DirDigest, Actual: landingDigest,
			})
		}
	}

	if len(vr.Mismatches) > 0 {
		// 比对是相对源目录的：源已被确证改动时，"vendor 与源不一致"仍然值得报，
		// 但它是"哪一侧被改"的定位信息，结论仍由上面的 dirDigest 锚点给。
		critical = append(critical, "vendor tree differs from the source directory: "+
			strings.Join(vr.Mismatches, "; "))
	}
	if len(critical) > 0 {
		return CheckResult{Check: CheckLanding, Status: StatusFail, Drift: DriftCritical,
			Detail: strings.Join(critical, "; ")}, proof
	}

	mode := "structure only"
	if opts.Deep {
		mode = "structure + dirDigest replay + content hashes"
	}
	detail := fmt.Sprintf("vendor tree matches the source directory (%d files, %d symlinks; %s)",
		vr.Files, vr.Symlinks, mode)
	if sourceFailed {
		detail += "; note: the source directory itself differs from ngm.lock, " +
			"so this comparison is relative to the source"
	}
	return CheckResult{Check: CheckLanding, Status: StatusOK, Detail: detail}, proof
}

// filterExcludedLocalDirMismatches 丢弃"源目录里本来就被 local-dir 排除集跳过"的差异。
//
// CopyTree 与 BuildDirDigest 共用同一排除集（.git / node_modules / ngm.vendor /
// .tmp* / ngm.json）：vendor 副本里本来就没有 ngm.json，dirDigest 也不覆盖它。
// 落地比对若直接扫源目录而不过滤，就会把一个完全正常的副本判成
// "ngm.json: present in the content store but missing from vendor"。
// 真实的新增/缺失文件不受影响——它们是排除集之外的路径。
func filterExcludedLocalDirMismatches(vr vendor.VerifyResult) vendor.VerifyResult {
	if len(vr.Details) == 0 {
		return vr
	}
	mismatches := make([]string, 0, len(vr.Mismatches))
	details := make([]vendor.Mismatch, 0, len(vr.Details))
	for i, m := range vr.Details {
		if localfs.IsExcluded(m.Path) {
			continue
		}
		details = append(details, m)
		if i < len(vr.Mismatches) {
			mismatches = append(mismatches, vr.Mismatches[i])
		}
	}
	vr.Mismatches = mismatches
	vr.Details = details
	return vr
}

// localDirLandingLink 校验 `linkMode: symlink` 的落地形态。
//
// 该模式下 vendor 是指向源目录的链接：内容就是源，没有副本可重放。
// 会坏的是**链接本身**——项目目录被移动/复制后链接悬空，或被换成别的目录。
// 此前这一形态完全没有检查：链接断了 `ngm verify` 依然 ✓（v0.138）。
func localDirLandingLink(d *lock.Dependency, opts Options, tree string) (CheckResult, *ContentProof) {
	target, err := os.Readlink(tree)
	if err != nil {
		return localDirLandingOperational("cannot read the vendor symlink: " + err.Error())
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(tree), target)
	}
	expected, serr := localDirSourcePath(d, opts)
	if serr != nil {
		return localDirLandingOperational("cannot locate the source directory: " + serr.Error())
	}
	st, statErr := os.Stat(target)
	if statErr != nil || !st.IsDir() {
		return localDirLandingOperational(fmt.Sprintf(
			"vendor symlink points at %s, which is not a readable directory (broken link); "+
				"run `ngm install` to recreate it", target))
	}
	if !samePath(target, expected) {
		return CheckResult{Check: CheckLanding, Status: StatusFail, Drift: DriftCritical,
			Detail: fmt.Sprintf(
				"vendor symlink points at %s but the locked source directory is %s "+
					"(the link was retargeted)", target, expected)}, nil
	}
	return CheckResult{Check: CheckLanding, Status: StatusOK,
		Detail: "vendor is a symlink to the source directory (" + target + "); " +
			"linkMode is symlink, so there is no copy to replay"}, nil
}

// localDirLandingOperational 构造"没能比对"的结论（exit 4，不是篡改结论）。
func localDirLandingOperational(detail string) (CheckResult, *ContentProof) {
	return CheckResult{Check: CheckLanding, Status: StatusFail, Operational: true, Detail: detail}, nil
}

// localDirSourcePath 把 lock 的 sourcePath 解析为项目内的绝对路径。
func localDirSourcePath(d *lock.Dependency, opts Options) (string, error) {
	if opts.ProjectRoot == "" || d.SourcePath == "" {
		return "", fmt.Errorf("projectRoot or sourcePath is empty")
	}
	return filepath.Join(opts.ProjectRoot,
		filepath.FromSlash(strings.ReplaceAll(d.SourcePath, "/", string(filepath.Separator)))), nil
}

// samePath 比较两个路径是否指向同一位置（Windows 大小写不敏感）。
func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// verifyLocalDirSnapshot 是 local-dir 的源目录检查（ADR-052）。
//
// 它回答"源目录还是不是锁定的那一份"，不涉及 vendor 落地。
func verifyLocalDirSnapshot(d *lock.Dependency, opts Options, res DepResult) (DepResult, error) {
	snap := CheckResult{Check: CheckLocalSnapshot}
	if opts.ResolveLocalDir == nil {
		snap.Status = StatusFail
		snap.Operational = true
		snap.Detail = "not attempted: local directory resolver is not wired"
		res.Checks = append(res.Checks, snap)
		res.Err = snap.Detail
		return res, nil
	}
	if opts.ProjectRoot == "" || d.SourcePath == "" {
		snap.Status = StatusFail
		snap.Operational = true
		snap.Detail = "not attempted: projectRoot or sourcePath is empty"
		res.Checks = append(res.Checks, snap)
		res.Err = snap.Detail
		return res, nil
	}
	abs, aerr := localDirSourcePath(d, opts)
	if aerr != nil {
		snap.Status = StatusFail
		snap.Operational = true
		snap.Detail = "not attempted: " + aerr.Error()
		res.Checks = append(res.Checks, snap)
		res.Err = snap.Detail
		return res, nil
	}
	actual, err := opts.ResolveLocalDir(abs)
	if err != nil {
		snap.Status = StatusFail
		snap.Operational = true
		snap.Detail = "cannot read source directory: " + err.Error()
		res.Checks = append(res.Checks, snap)
		res.Err = snap.Detail
		return res, nil
	}
	if d.DirDigest == "" {
		// v0.138：lock 里没有 dirDigest（v0.6 之前的锁，或人工改过）意味着
		// **没有锚点可比**，不是"源目录被改了"。此前这里与空串比较 →
		// 恒不相等 → critical(2)：把"无法证明"判成"已确证篡改"，
		// 既冤枉（用户没改过任何东西）又不可执行（重装也补不出锚点）。
		//
		// 现在如实记为 not-applicable：常规 verify 不因此变红，
		// `--strict` 下退 4（"证明不完整"），与落地层同一口径。
		// **只降级这一种输入**——锚点存在时的一切比对逻辑未动，
		// 真内容损坏仍然走下面的 critical(2)。
		snap.Status = StatusNotApplicable
		snap.Detail = "not compared: ngm.lock has no dirDigest for this local directory " +
			"(lock predates the anchor, or was edited by hand)"
		res.Checks = append(res.Checks, snap)
		return res, nil
	}
	if actual != d.DirDigest {
		snap.Status = StatusFail
		snap.Drift = DriftCritical
		snap.Detail = fmt.Sprintf("source directory changed: locked dirDigest %s, current %s",
			shortDigest(d.DirDigest), shortDigest(actual))
		res.Checks = append(res.Checks, snap)
		res.DriftKind = aggregateDrift(res.Checks)
		// 这是**已确证的篡改结论**，不是"检查没完成"。写进 Err 会让
		// Summarize 同时计 operational、SARIF 追加 check-incomplete，
		// 且 remediationFor 优先走 Err 给出"没查成"的建议（2026-11-23 P2）。
		res.Remediation = remediationFor(&res)
		return res, nil
	}
	snap.Status = StatusOK
	snap.Detail = "dirDigest matches locked snapshot"
	res.Checks = append(res.Checks, snap)
	res.DriftKind = aggregateDrift(res.Checks)
	return res, nil
}

// shortDigest 把 sha256:<64hex> 截成可读短形，仅用于诊断文案。
func shortDigest(s string) string {
	if len(s) > 22 {
		return s[:22] + "…"
	}
	return s
}

func verifyOne(ctx context.Context, d *lock.Dependency, store *vendor.ContentStore, opts Options, cache *digestCache) (DepResult, error) {
	res := DepResult{
		Name:          d.Name,
		Ref:           d.Ref,
		RefType:       d.RefType,
		SubPath:       d.SubPath,
		Commit:        d.Commit,
		ArchiveDigest: d.ArchiveDigest,
		ModuleDigest:  d.ModuleDigest,
		SubtreeOid:    d.SubtreeOid,
		Version:       d.Version,
		DirDigest:     d.DirDigest,
		VendorPath:    d.VendorPath,
		Stale:         opts.Offline,
		Checks:        []CheckResult{},
	}

	// local-dir 来源走独立证明链：不解析 git slug、不重放 git tree，
	// 直接重算目录内容锚点（ADR-052 §2.2）。它是天然离线的。
	if resolve.RefType(d.RefType) == resolve.RefTypeLocalDir {
		return verifyLocalDir(d, opts, res)
	}

	// local-git 来源复用 git 证明链，但 name 是 local: 命名空间——
	// 统一走 resolve.DepIdentity 构造伪 Canonical，与全部 lock 消费者同口径（ADR-052）。
	localGit := resolve.RefType(d.RefType) == resolve.RefTypeLocalGit
	repo, err := resolve.DepIdentity(d.Name, resolve.RefType(d.RefType))
	if err != nil {
		// lock.Read 已校验过 name，这里是纵深防御：非法 slug 属于配置问题（exit 3）
		return res, err
	}

	// ---- 层 1：让 mirror **存在**（缺失才 clone）
	//
	// 刻意**不**在这里 fetch：常见情形是"什么都没变"，那时 fetch 不产生新信息——
	// 它只是把"ref 仍指向 Locked 的 commit"这个**已在远端成立**的事实搬到本地。
	// ref 判定只需要远端广播，对象按需再取（ADR-010）。
	//
	// 检查一、二依赖层 1，检查三不依赖。因此层 1 不可用时只跳过前两项，
	// 落地完整性照样能查——少报一条结论比整条依赖弃查更有用。
	mirrorPath := mirrorPathFor(opts, repo)

	// local-git：mirror 就是 lock 里的本地 git 仓，完全离线（ADR-052）。
	// 不调 EnsureMirror（它会尝试网络并需要 net:<host> 权限），直接用本地路径。
	if localGit {
		if opts.ResolveLocalRepo == nil || d.LocalRepo == "" {
			return finishSkippingRefAndDigest(res,
				fmt.Errorf("local-git dependency %s is missing localRepo or resolver", d.Name),
				mirrorPath, d, store, opts)
		}
		localPath, lerr := opts.ResolveLocalRepo(opts.ProjectRoot, d.LocalRepo)
		if lerr != nil || !isLocalGitRepo(localPath) {
			return finishSkippingRefAndDigest(res,
				fmt.Errorf("local-git dependency %s: local repository %q is unavailable (%v)", d.Name, localPath, lerr),
				mirrorPath, d, store, opts)
		}
		mirrorPath = localPath
		opts.Offline = true // 本地仓解析绝不触网；ref 以本地为准
		opts.LocalGitObjectPath = localPath
	}
	moduleCachePath, hasModuleCache := moduleCachePathFor(ctx, opts, repo, d)
	mirrorReady := git.IsBareMirror(mirrorPath) || (localGit && isLocalGitRepo(mirrorPath))
	// 模块条目在 mirror 缺失时，若 partial clone 缓存已含该 commit，就不必
	// 为了验一个模块去补整仓 mirror（ADR-034）。根条目仍必须走 mirror。
	// local-git 的 mirror 已在上面解析为本地仓，跳过拉取。
	if !mirrorReady && !localGit && !(hasModuleCache && d.IsModule()) {
		if _, merr := opts.EnsureMirror(ctx, repo); merr != nil {
			return finishSkippingRefAndDigest(res, merr, mirrorPath, d, store, opts)
		}
		mirrorPath = mirrorPathFor(opts, repo)
		mirrorReady = git.IsBareMirror(mirrorPath)
	}
	objectPath := mirrorPath
	if hasModuleCache && !mirrorReady {
		objectPath = moduleCachePath
	}

	// ---- 检查一：ref → commit（只读 ref 广播，不传对象）
	refCheck, resolved := checkRef(ctx, repo, d, opts, objectPath)
	res.ResolvedCommit = resolved
	res.Checks = append(res.Checks, refCheck)

	if refCheck.Operational {
		res.Err = refCheck.Detail
		// 跳过也要留痕（v0.107）。
		//
		// 此前这一支**整块跳过** digest 检查且不留任何记录，于是 `--json` 的
		// `checks[]` 里凭空少了一项：脚本读到的数组短了一条，
		// 而"少了一条"与"那条通过了"在数据上长得一模一样（v0.106 在 SARIF 渲染层
		// 补过一次兜底，但报告本身不该缺）。这里与 finishSkippingRefAndDigest
		// 保持同一种记法：Status=fail + Operational，Detail 说明**没有尝试**。
		res.Checks = append(res.Checks, CheckResult{
			Check:       CheckDigest,
			Status:      StatusFail,
			Operational: true,
			Detail:      "not attempted: the ref check could not complete",
		})
	} else {
		// ---- 检查二：digest 重放（本地；必要时先取对象）
		//
		// **不做存在性预检**：那是成功路径上白花的一次 spawn（100 依赖 = 100 次），
		// 而成功路径正是常态。改成"缺 commit 时返回一个可识别的信号"，由这里决定
		// 是取对象重试、还是按离线规则报资源缺失（ADR-010）。
		digestCheck, derr := checkDigest(ctx, mirrorPath, d, opts, cache)

		if errors.Is(derr, errCommitMissing) {
			switch {
			case opts.Offline:
				// 离线不许取对象：资源缺失 → exit 4（observability.md 的退出码表）
				res.Checks = append(res.Checks, digestCheck)
				res.Err = digestCheck.Detail
				derr = errs.New(errs.CodeGitFetch, d.Name+": "+digestCheck.Detail+" (--offline)",
					"the local mirror is cold; run once without --offline (or `ngm install`) to warm it")
				// v0.35：上面那条 `errs.New` 此前**写了却没人读**——下一句就离开这个分支，
				// 于是那句建议被算出来、赋值、丢掉（`go vet` 不看这种；`ineffassign` 会）。
				// 存到 res 上，渲染层才有得用。
				res.ErrHint = errs.Hint(derr)

			default:
				// 在线：取对象后重试一次。
				//
				// 这一步是 ADR-010 点名的关键：本地缺 commit **不等于**上游丢弃了它
				// （可能只是从未取过）。必须先取过才能下那个结论，否则会把
				// "我们没下载"误报成"上游删了"——那是误判，比慢更严重。
				if _, merr := opts.EnsureMirror(ctx, repo); merr != nil {
					digestCheck.Detail += "; could not refresh the mirror to confirm: " + merr.Error()
					res.Checks = append(res.Checks, digestCheck)
					res.Err = digestCheck.Detail
					derr = merr
					break
				}
				mirrorPath = mirrorPathFor(opts, repo)
				digestCheck, derr = checkDigest(ctx, mirrorPath, d, opts, cache)
				if errors.Is(derr, errCommitMissing) {
					// 取过了仍然没有 → 现在这个推断才有证据：上游丢弃了该提交
					// （force push 后 gc、仓库重建等）。这不是网络故障，而是非预期漂移。
					digestCheck.Drift = DriftUnexpected
					digestCheck.Operational = false
					digestCheck.Detail += "; the refreshed mirror no longer contains it, " +
						"so the upstream discarded that commit"
					derr = nil
				}
				res.Checks = append(res.Checks, digestCheck)
				if derr != nil {
					res.Err = derr.Error()
					res.ErrHint = errs.Hint(derr)
				}
			}
		} else {
			res.Checks = append(res.Checks, digestCheck)
			if derr != nil {
				res.Err = derr.Error()
				res.ErrHint = errs.Hint(derr)
			}
		}
	}

	// ---- 检查二·模块绑定/模块 digest（仅在 lock 带有模块证明时）
	//
	// v0.102 过渡期：模块条目同时带 archiveDigest 与 moduleDigest；
	// 这里额外证明“这个子树属于这个 commit”，并且只重放模块内容。
	if d.SubPath != "" && d.ModuleDigest != "" && d.SubtreeOid != "" {
		proofOpts := opts
		if opts.Offline {
			// partial clone 缺 blob 时不得惰性联网：那会让 --offline 悄悄变成在线。
			proofOpts.GitOpts = noLazyFetch(opts.GitOpts)
		}
		proofCheck, perr := checkModuleProof(ctx, objectPath, d, proofOpts)
		res.Checks = append(res.Checks, proofCheck)
		if perr != nil && res.Err == "" {
			res.Err = perr.Error()
			res.ErrHint = errs.Hint(perr)
		}
	}

	// ---- 检查三：落地完整性（完全本地；content 的重放需要层 1 的形状信息）
	landing, proof := checkLanding(ctx, mirrorPath, d, store, opts)
	res.Content = proof
	res.Checks = append(res.Checks, landing)
	// landing 的"未能比对"也必须让整体退出码变成 4（v0.102）：
	// 它此前只体现在 CheckResult.Operational 上，而 DepResult.Err / Summary
	// 都只认 Err——于是"vendor 被删、store 也没有"的报告会显示 1 ok（exit 0）。
	// 只有 Err 非空才补：critical 的 landing（内容已确证不符）走 DriftKind，优先级更高。
	if landing.Operational && res.Err == "" {
		res.Err = landing.Detail
		res.ErrHint = "run `ngm install` to materialize the missing resources"
	}

	// ---- 聚合：取最严重的分类
	res.DriftKind = aggregateDrift(res.Checks)
	res.Remediation = remediationFor(&res)
	return res, nil
}

// isLocalGitRepo 报告 path 是否是可用作 local-git 锚点的本地仓库：
// 裸仓库（HEAD/objects/refs）或带 .git 的工作树（ADR-052）。
func isLocalGitRepo(path string) bool {
	if git.IsBareMirror(path) {
		return true
	}
	st, err := os.Stat(filepath.Join(path, ".git"))
	return err == nil && st.IsDir()
}

// mirrorPathFor 返回某仓库在 mirror 中的路径（纯字符串推导，**不触网**）。
func mirrorPathFor(opts Options, repo resolve.Canonical) string {
	return vendor.NewMirror(opts.MirrorRoot, opts.GitOpts).PathFor(repo)
}

// moduleCachePathFor 返回可复用的 partial clone 模块缓存路径。
//
// 只有同时满足三条才回答“可以”：配置了 ModuleCacheRoot、该条目是模块、
// 缓存里已能解析 lock 钉住的 commit。它不保证模块 blob 已在本地——那由
// 调用方的 `GIT_NO_LAZY_FETCH` 与 content store 完整性负责。
func moduleCachePathFor(ctx context.Context, opts Options, repo resolve.Canonical, d *lock.Dependency) (string, bool) {
	if opts.ModuleCacheRoot == "" || !d.IsModule() {
		return "", false
	}
	c := vendor.NewModuleCache(opts.ModuleCacheRoot, opts.GitOpts)
	if !c.Exists(repo) {
		return "", false
	}
	ok, err := c.HasCommit(ctx, repo, d.Commit)
	if err != nil || !ok {
		return "", false
	}
	return c.PathFor(repo), true
}

// noLazyFetch 返回一个禁止 Git 惰性取对象的选项副本。
func noLazyFetch(o git.Options) git.Options {
	out := o
	out.ExtraEnv = append([]string(nil), o.ExtraEnv...)
	out.ExtraEnv = append(out.ExtraEnv, "GIT_NO_LAZY_FETCH=1")
	return out
}

// finishSkippingRefAndDigest 处理"层 1 不可用"：只跳过前两项检查。
func finishSkippingRefAndDigest(res DepResult, merr error, mirrorPath string,
	d *lock.Dependency, store *vendor.ContentStore, opts Options) (DepResult, error) {
	res.Err = merr.Error()
	// v0.35：把错误**自己带的建议**留下来。这里是实测到的两条成因汇合的地方：
	//   · mirror 不在（--offline 冷启动）⇒ offlineEnsureMirror 的
	//     "run once without --offline to populate the mirror, or use `ngm install`"；
	//   · 网络被策略拒 ⇒ 权限层的
	//     `add "net:<host>" to permissions.allow in ~/.ngm/config.json`。
	// 只留 message 的话，报告只能给一句**对后者是错的**通用建议（`ngm install` 也会被拒）。
	res.ErrHint = errs.Hint(merr)
	res.Checks = append(res.Checks, CheckResult{
		Check:       CheckRef,
		Status:      StatusFail,
		Operational: true,
		Detail:      "the local mirror is unavailable, so the ref and digest checks were skipped",
	})
	// 每一项检查各有一条记录（v0.107）。
	//
	// 此前这两项挤在**一条** ref 记录里（detail 顺带说 digest 也跳过了）：
	// 人读没问题，但按 `checks[]` 逐项遍历的消费者会看到 digest **不存在**——
	// 而"不存在"与"通过"在数据上无法区分。少一条记录从来不是节省。
	res.Checks = append(res.Checks, CheckResult{
		Check:       CheckDigest,
		Status:      StatusFail,
		Operational: true,
		Detail:      "not attempted: the local mirror is unavailable",
	})
	landing, proof := checkLanding(context.Background(), mirrorPath, d, store, opts)
	res.Content = proof
	res.Checks = append(res.Checks, landing)
	res.DriftKind = aggregateDrift(res.Checks)
	res.Remediation = remediationFor(&res)
	return res, nil
}

// errCommitMissing 是内部信号：lock 的 commit 不在本地 mirror 里。
//
// 它**不是**最终结论（"上游丢弃了该提交"）——那需要先取过对象才有证据
// （ADR-010）。调用方据此决定取对象重试，还是按离线规则报资源缺失。
var errCommitMissing = errors.New("commit missing from the local mirror")

// checkRef 是检查一：重新解析 refType → commit，并与 lock 的 commit 对比。
//
// 返回 (检查结果, 本次解析到的 commit；解析失败时为空)。
//
// **它自己不取对象**——除非 ref 已经变了（那时判漂移性质需要祖先关系）。
// 这是 ADR-010 的关键：把"判性质"从"解析"里拆出来，因为只有前者需要对象。
func checkRef(ctx context.Context, repo resolve.Canonical, d *lock.Dependency, opts Options, objectPath string) (CheckResult, string) {
	rt := resolve.RefType(d.RefType)
	if !rt.IsValid() {
		return CheckResult{Check: CheckRef, Status: StatusFail,
			Detail: "unsupported refType " + d.RefType}, ""
	}

	resolved, err := resolveTargetRef(ctx, repo, d, rt, opts)
	if err != nil {
		return refResolveFailure(opts, d, err), ""
	}

	// commit 型的 ref 可能是 7~39 位短 hash（声明保留原样，lock 存完整 hash）。
	// 解析器若没有补齐（例如在线 commit 型只传了 repo/ref，或对象不在 mirror），
	// 这里必须先在本地对象库里补齐再比较；补不齐是“没查成”（operational），
	// 不是“漂移结论”。否则 `5b28ce4` 会与自己比较失败，报成 unexpected drift。
	if rt == resolve.RefTypeCommit && resolved != d.Commit {
		if objectPath == "" {
			return CheckResult{Check: CheckRef, Status: StatusFail, Operational: true,
				Detail: "cannot resolve the short commit without a local object store"}, resolved
		}
		expanded, xerr := git.RevParse(ctx, opts.GitOpts, objectPath, resolved)
		if xerr != nil {
			return CheckResult{Check: CheckRef, Status: StatusFail, Operational: true,
				Detail: fmt.Sprintf("cannot resolve commit %q from %s: %v",
					resolved, objectPath, xerr)}, resolved
		}
		resolved = expanded
	}

	if resolved == d.Commit {
		return CheckResult{Check: CheckRef, Status: StatusOK,
			Detail: fmt.Sprintf("%s %s still resolves to %s", d.RefType, d.Ref, git.ShortSHA(d.Commit))}, resolved
	}

	// ref 已变：判性质需要祖先关系，也就要对象——这是按需取物的第一种情形。
	// 取不到对象时**不得**猜性质：猜"历史被改写"会把"没下载"误报成 force push。
	if _, merr := opts.EnsureMirror(ctx, repo); merr != nil {
		return CheckResult{Check: CheckRef, Status: StatusFail, Operational: true,
			Detail: fmt.Sprintf("the ref moved (%s → %s), but the mirror could not be refreshed to "+
				"classify the drift: %v", git.ShortSHA(d.Commit), git.ShortSHA(resolved), merr)}, resolved
	}

	kind, why := classifyRefDrift(ctx, repo, d, resolved, opts)
	return CheckResult{Check: CheckRef, Status: StatusFail, Drift: kind, Detail: why}, resolved
}

// resolveTargetRef 把 ref 解析为 commit。
//
// 在线模式走注入的**远端**解析（ADR-010）：读远端自己广播的 refs，不传对象。
// 离线模式仍是本地 mirror 快照，并由调用方标记 stale。
func resolveTargetRef(ctx context.Context, repo resolve.Canonical, d *lock.Dependency,
	rt resolve.RefType, opts Options) (string, error) {
	// local-git 的 ref 必须在本地仓解析：绝不走注入的远端 resolver
	// （后者需要 net:<host> 权限，而本地来源没有远端，ADR-052）。
	if resolve.RefType(d.RefType).IsLocal() {
		return resolve.ResolveRef(ctx, repo, d.Ref, rt, resolve.ResolveOptions{
			GitURL:  opts.LocalGitObjectPath,
			Offline: true,
			Secrets: opts.GitOpts.Secrets,
			Policy:  opts.GitOpts.Policy,
		})
	}
	if opts.ResolveRemoteRef != nil {
		return opts.ResolveRemoteRef(ctx, repo, d.Ref, rt)
	}
	return resolve.ResolveRef(ctx, repo, d.Ref, rt, resolve.ResolveOptions{
		MirrorDir: opts.MirrorRoot,
		Protocol:  opts.Protocol,
		Secrets:   opts.GitOpts.Secrets,
		// 离线 verify 不注入 ResolveRemoteRef，这条分支就是它的唯一出口；
		// 不带 Offline 时冷 mirror 会回退到 CloneURL——"绝不触网"于是失效。
		Offline: opts.Offline,
	})
}

// refResolveFailure 把"ref 解析失败"分成两类：**结论**与**没查成**。
//
// 判据是**我们到底问到没有**，不是错误的种类（v0.112 修）：
//
//	问到了、ref 不存在（`resolve.IsRefNotFound`）⇒ unexpected 漂移
//	其余（网络、权限、mirror 缺失、git 起不来、以及任何没预料到的解析错误）
//	                                            ⇒ operational（我们没能判断）
//
// 此前用的是白名单：只有 `CodeGitFetch` 算"没问到"，其余一律算"ref 没了"。
// 而权限拒绝是 `CodeConfigInvalid`，于是
//
//	detail: tag "packages-a-v1.0.0" can no longer be resolved:
//	        ConfigInvalid: permission denied: net:gitee.com
//
// 被报成 `driftKind: unexpected`（exit 1）——CI 会让人去改 lock，而真相是
// "补一条 net: 权限"。这与 `TagSignature` 把执行失败说成签名结论同族：
// **一个操作失败被说成了一个判断**。
//
// 默认方向因此倒过来：**没查成**是安全的一侧，"上游漂了"必须有证据。
func refResolveFailure(opts Options, d *lock.Dependency, err error) CheckResult {
	where := "the local mirror"
	if opts.ResolveRemoteRef != nil {
		where = "the remote"
	}
	if resolve.IsRefNotFound(err) {
		return CheckResult{Check: CheckRef, Status: StatusFail, Drift: DriftUnexpected,
			Detail: fmt.Sprintf("%s %q can no longer be resolved: %v", d.RefType, d.Ref, err)}
	}
	return CheckResult{Check: CheckRef, Status: StatusFail, Operational: true,
		Detail: fmt.Sprintf("cannot resolve %s %q from %s: %v", d.RefType, d.Ref, where, err)}
}

// classifyRefDrift 把"ref 解析结果与 lock 不一致"分类。
//
// 依据 observability.md §"预期更新" vs "非预期漂移"：
//
//	branch 快进（lock.commit 是 resolved 的祖先）→ expected（分支前进 N 个 commit）
//	branch 非快进                              → unexpected（历史被改写 / force push）
//	tag 指向变化                                → unexpected（tag 被重打）
//	其它 refType                                → unexpected（锁与声明不符）
//
// 注意两种迹象的可观测现象完全相同（ref 指向了别的 commit），区别只在祖先关系，
// 所以 fast-forward 判定是这里唯一的信息来源。
func classifyRefDrift(ctx context.Context, repo resolve.Canonical, d *lock.Dependency, resolved string, opts Options) (DriftKind, string) {
	switch resolve.RefType(d.RefType) {
	case resolve.RefTypeBranch:
		mirrorPath := vendor.NewMirror(opts.MirrorRoot, opts.GitOpts).PathFor(repo)
		ff, err := git.IsAncestor(ctx, opts.GitOpts, mirrorPath, d.Commit, resolved)
		if err != nil {
			// 无法证明祖先关系时保守处理：按"历史被改写"上报，交由人工确认。
			// 反向（当成快进而放行）会让 force push 悄悄通过门禁。
			return DriftUnexpected, fmt.Sprintf(
				"branch %s moved %s → %s and fast-forward could not be proven (%v); treating it as rewritten history",
				d.Ref, git.ShortSHA(d.Commit), git.ShortSHA(resolved), err)
		}
		if ff {
			return DriftExpected, fmt.Sprintf(
				"branch %s advanced: %s → %s (fast-forward)",
				d.Ref, git.ShortSHA(d.Commit), git.ShortSHA(resolved))
		}
		return DriftUnexpected, fmt.Sprintf(
			"branch %s was rewritten: %s is not an ancestor of %s (force push?)",
			d.Ref, git.ShortSHA(d.Commit), git.ShortSHA(resolved))

	case resolve.RefTypeTag:
		return DriftUnexpected, fmt.Sprintf(
			"tag %s was moved: ngm.lock pins %s but it now points at %s",
			d.Ref, git.ShortSHA(d.Commit), git.ShortSHA(resolved))

	default:
		return DriftUnexpected, fmt.Sprintf(
			"ref %s (%s) resolves to %s, which differs from the pinned commit %s",
			d.Ref, d.RefType, git.ShortSHA(resolved), git.ShortSHA(d.Commit))
	}
}

// checkDigest 是检查二：从 mirror 的同一 commit 重建清单、重算 digest，与 lock 对比。
//
// 完全本地、可离线（ADR-008；observability.md §ngm verify）。
// 它回答的是："本地 mirror 里那份内容，还是不是当初锁定的那一份。"
//
// 返回值约定：error 非 nil **仅表示操作性失败**（无法完成重放），调用方据此
// 区分"判定为不匹配"（critical，exit 2）与"没查成"（exit 4）。
func checkDigest(ctx context.Context, mirrorPath string, d *lock.Dependency, opts Options, cache *digestCache) (CheckResult, error) {
	// 模块条目的内容证明在 checkModuleProof 里完成（moduleDigest + subtreeOid）；
	// 这里不再要求整仓 blob。
	if d.IsModule() {
		return CheckResult{Check: CheckDigest, Status: StatusOK,
			Detail: "module-scoped digest is checked by the module proof"}, nil
	}

	// 先尝试重放，只有**失败**时才去判定"是操作性失败还是 commit 不存在"。
	//
	// 顺序是有意的：成功路径上因此少一次 git 子进程（100 个依赖就是 100 次 spawn，
	// 而 spawn 正是 verify 的主要成本，见复盘 §3.3）；失败时才补那一次判定。
	// 分类结论与之前完全一致——只是把它挪到了真正需要的分支上。
	replayed, err := cache.build(ctx, opts.GitOpts, mirrorPath, d.Commit)
	if err == nil {
		if replayed != d.ArchiveDigest {
			return CheckResult{Check: CheckDigest, Status: StatusFail, Drift: DriftCritical,
				Detail: fmt.Sprintf(
					"digest replay mismatch: ngm.lock says %s but the local mirror replays to %s "+
						"(manifest spec %s)",
					d.ArchiveDigest, replayed, digest.ManifestVersion)}, nil
		}
		return CheckResult{Check: CheckDigest, Status: StatusOK,
			Detail: "archiveDigest replays identically from the local mirror"}, nil
	}

	exists, eerr := git.CommitExists(ctx, opts.GitOpts, mirrorPath, d.Commit)
	if eerr == nil && !exists {
		// 只报"缺"，**不**下结论。分类在 verifyOne：只有它知道这次允许不允许取对象，
		// 而"上游丢弃了该提交"必须先取过才有证据（ADR-010）。
		return CheckResult{
			Check:       CheckDigest,
			Status:      StatusFail,
			Operational: true,
			Detail: fmt.Sprintf("commit %s from ngm.lock is not present in the local mirror",
				git.ShortSHA(d.Commit)),
		}, errCommitMissing
	}

	return CheckResult{Check: CheckDigest, Status: StatusFail, Operational: true,
		Detail: "digest replay failed: " + err.Error()}, err
}

// checkModuleProof 是模块条目的额外检查：binding + module scope digest + version。
//
// 它只读取目标子树的 tree/blob，不依赖兄弟模块内容。返回 error 仅表示
// “无法完成检查”（操作性失败）；内容不符写成 DriftCritical。
func checkModuleProof(ctx context.Context, mirrorPath string, d *lock.Dependency, opts Options) (CheckResult, error) {
	proof, err := modproof.Prove(ctx, modproof.Repo{
		Path: mirrorPath,
		Options: &modproof.Options{
			ExtraEnv:    opts.GitOpts.ExtraEnv,
			AllowPrompt: opts.GitOpts.AllowPrompt,
			Secrets:     opts.GitOpts.Secrets,
			Policy:      opts.GitOpts.Policy,
		},
	}, d.Commit, d.SubPath)
	if err != nil {
		return CheckResult{Check: CheckBinding, Status: StatusFail, Operational: true,
			Detail: "cannot compute the module proof: " + err.Error()}, err
	}
	if proof.SubtreeOID != d.SubtreeOid {
		return CheckResult{Check: CheckBinding, Status: StatusFail, Drift: DriftCritical,
			Detail: fmt.Sprintf("subtree binding mismatch: %s:%s is %s but ngm.lock says %s",
				git.ShortSHA(d.Commit), d.SubPath, proof.SubtreeOID, d.SubtreeOid)}, nil
	}
	if proof.ModuleDigest != d.ModuleDigest {
		return CheckResult{Check: CheckDigest, Status: StatusFail, Drift: DriftCritical,
			Detail: fmt.Sprintf("module digest mismatch: the local subtree replays to %s but ngm.lock says %s",
				proof.ModuleDigest, d.ModuleDigest)}, nil
	}

	if d.Version != "" {
		got, verr := moduleVersionAt(ctx, mirrorPath, d, opts)
		if verr != nil {
			return CheckResult{Check: CheckDigest, Status: StatusFail, Operational: true,
				Detail: "cannot read the module version: " + verr.Error()}, verr
		}
		if got != d.Version {
			return CheckResult{Check: CheckDigest, Status: StatusFail, Drift: DriftCritical,
				Detail: fmt.Sprintf("module version mismatch: %s/ngm.json says %q but ngm.lock says %q",
					d.SubPath, got, d.Version)}, nil
		}
	}

	return CheckResult{Check: CheckBinding, Status: StatusOK,
		Detail: fmt.Sprintf("subtree %s is bound to %s and replays to the module digest",
			git.ShortSHA(d.Commit)+":"+d.SubPath, d.ModuleDigest)}, nil
}

// moduleVersionAt 读模块清单的 version；清单缺失返回空串。
func moduleVersionAt(ctx context.Context, mirrorPath string, d *lock.Dependency, opts Options) (string, error) {
	content, exists, err := git.ReadFileAtCommit(ctx, opts.GitOpts, mirrorPath, d.Commit, path.Join(d.SubPath, "ngm.json"))
	if err != nil {
		return "", err
	}
	if !exists {
		return "", nil
	}
	var f struct {
		Version string `json:"version"`
	}
	// 审计 K-03：解析失败是操作性失败，不能被吞成空版本后升级成 critical 漂移。
	if err := json.Unmarshal(content, &f); err != nil {
		return "", fmt.Errorf("parse module ngm.json at %s: %w", d.SubPath, err)
	}
	return f.Version, nil
}

// checkLanding 是检查三：落地完整性。
//
// 默认（浅）——只做 stat 级比对，代价与树规模无关：
//
//  1. content store 里该 digest 就绪，且 meta.json 与 lock 完全一致
//  2. vendor 落地路径存在
//  3. vendor 树与 content 树结构一致（路径集合 / symlink 目标 / 文件大小）
//
// --deep 追加两项全量字节校验：
//
//  4. 用「Git 权威的路径与模式 + 落地字节」重算 digest，与 lock 的 archiveDigest 比对
//  5. vendor 树与 content 树逐文件 sha256 比对
//
// 第 4 项不可省：默认 layout（hardlink）下 vendor 与 content 是同一 inode，
// 就地篡改会同时改变两侧，第 5 项因此看不出异常；只有对着 lock 重放 digest
// 才能发现层 2 被篡改。
//
// 任何不一致都按完整性失败处理（driftKind: critical → exit 2）。
// 依据：observability.md 的全局退出码表把 `2` 定义为"完整性失败"，
// digest 重放不匹配只是它的典型来源。
func checkLanding(ctx context.Context, mirrorPath string, d *lock.Dependency, store *vendor.ContentStore, opts Options) (CheckResult, *ContentProof) {
	var critical []string    // 内容已确证不符：只能由"比对得出不同"产生
	var operational []string // 资源缺失/未安装：没能完成比对，不是"不符"
	var notes []string
	var proof *ContentProof
	if opts.Deep {
		proof = &ContentProof{
			Level:          "content",
			ExpectedDigest: d.ContentDigest(),
			ExpectedSource: "ngm.lock aggregate digest; per-file expected hashes come from the installed content store",
			Mismatches:     []ContentMismatch{},
		}
	}

	// 1) content store 的存在性、逐条目字节状态与 meta 一致性
	//
	// 判据拆成两层（D1）：CheckEntry 分开回答"条目是否存在"与"字节对不对"。
	// 前者是资源问题（exit 4）；后者一旦是长度不符，就是**已确证的篡改/截断**
	// （critical exit 2）。不能沿用 `Has()` 的单一 bool：默认 hardlink 布局下
	// 就地篡改 vendor 会同步改变 blob 大小，`Has()` 于是为假——把那个假读作
	// "资源缺失"正是本项要修的错误分类。
	storeKey := d.ContentDigest()
	present, storeIssues := store.CheckEntry(storeKey)
	hasStore := present && len(storeIssues) == 0
	if !present {
		operational = append(operational, fmt.Sprintf(
			"content store has no usable entry for %s (looked in %s); run `ngm install` to populate it",
			storeKey, store.Root()))
	} else {
		if meta, err := store.ReadMeta(storeKey); err != nil {
			operational = append(operational, "content store meta.json is unreadable: "+err.Error())
		} else {
			critical = append(critical, metaMismatches(d, meta)...)
		}
		for _, issue := range storeIssues {
			if issue.Kind == vendor.EntryIssueMissing {
				// blob 文件不在：这是"没装完/被清掉"的资源问题，不是篡改结论。
				operational = append(operational, fmt.Sprintf(
					"content store has no usable entry for %s: %s is missing; run `ngm install` to populate it",
					storeKey, issue.Path))
				continue
			}
			// 长度不符：blob 在、字节却不是清单记录的那一份。这是**结论**，
			// 不是"没法比"——必须按完整性失败处理（exit 2）。
			critical = append(critical, fmt.Sprintf(
				"content store entry %s is damaged: %s is %d bytes but the manifest records %d "+
					"(truncated or tampered content)", storeKey, issue.Path, issue.Got, issue.Want))
			if proof != nil {
				proof.Mismatches = append(proof.Mismatches, ContentMismatch{
					Path: issue.Path, Kind: "size",
					Expected: fmt.Sprintf("%d", issue.Want), Actual: fmt.Sprintf("%d", issue.Got),
				})
			}
		}
	}

	// 2) --deep：用「Git 权威的路径与模式 + 落地字节」重算 digest，与 lock 比对。
	//
	// 这是唯一能发现**层 2 内容被就地篡改**的检查：默认 layout 下 vendor 与
	// content 是同一 inode，篡改会同时改变两侧，因此"vendor ↔ content 比对"
	// （第 3 步）看不出任何异常；只有对着 lock 里的 digest 重放才能发现。
	// store 的条目（已按 monorepo 子路径收窄）：层 2 换布局后它不再是一棵目录树
	// （ADR-019），因此下面两处都吃条目，不吃路径。
	var allEntries []vendor.ContentEntry
	var storeEntries []vendor.ContentEntry
	entriesOK := false
	if hasStore {
		all, eerr := store.Entries(storeKey)
		if eerr != nil {
			operational = append(operational, "cannot read the content store: "+eerr.Error())
		} else {
			entriesOK = true
			allEntries = all
			storeEntries = all
			if !d.IsModule() {
				storeEntries = vendor.EntriesUnder(all, d.SubPath)
			}
		}
	}

	// 2b) 逃逸 symlink 是 critical（v0.66）。
	//
	// 落地侧已经在 Materialize 前拒绝这类条目（fail-closed），但 verify 必须
	// 独立地把它报出来：一个由**旧版本**落地的 vendor 树（或手工构造的 store）
	// 里可能已经有逃逸链接，而"检查"是用户唯一的证据来源。
	// 判据与落地侧同源（vendor.EscapesPackageTree）——两处各写一份，
	// 迟早在某个边界上分叉。
	for _, e := range storeEntries {
		if e.Symlink && vendor.EscapesPackageTree(e.Path, e.LinkTarget) {
			critical = append(critical, fmt.Sprintf(
				"symlink %s escapes the dependency tree (target %q): the vendored link resolves "+
					"against files that are not part of this dependency", e.Path, e.LinkTarget))
			if proof != nil {
				proof.Mismatches = append(proof.Mismatches, ContentMismatch{
					Path: e.Path, Kind: "symlink-escape", Expected: "within the dependency tree",
					Actual: e.LinkTarget,
				})
			}
		}
	}

	if opts.Deep {
		// 2c) (store 清单 ⊆ Git tree) 的**反向集合**校验（2026-11-18）。
		//
		// replayDigestFromEntries 只按 Git tree 的条目去 store 取值：它能发现
		// "Git 有、store 没有"，但看不到"store 多了一个文件"。而 Materialize
		// 会落地 store 清单的**全部**条目，第 3 步又拿同一份 storeEntries 与
		// vendor 比——两侧一致，于是注入的文件在 `--deep` 下全绿。
		// 根条目的形状权威在 Git tree；模块条目的 moduleDigest 是**按 store 清单
		// 重放**的（`replayModuleDigestFromEntries`），多一条记录就会改变重放结果，
		// 于是被下面的 digest 比对抓住（kind 是 `module-digest`，不是
		// `extra-store-entry`），因此这里只需覆盖根条目。
		//
		// 这句推理**有判据**：`TestV135ModuleExtraStoreEntryIsCritical` 往模块的
		// store 清单里注入一条额外记录，断言 exit 2 且 kind=module-digest。
		// 若哪天模块改成不重放清单，那条会红——那时必须把本函数扩展到模块分支，
		// 否则"多一个条目"会重新变成不可见。
		if !d.IsModule() && hasStore && entriesOK && mirrorPath != "" {
			if extras := extraStoreEntries(ctx, mirrorPath, allEntries, d, opts); len(extras) > 0 {
				for _, p := range extras {
					critical = append(critical, fmt.Sprintf(
						"content store has an entry not present in the locked tree: %s "+
							"(the store manifest was modified after install)", p))
					if proof != nil {
						proof.Mismatches = append(proof.Mismatches, ContentMismatch{
							Path: p, Kind: "extra-store-entry",
							Expected: "an entry in the locked commit tree", Actual: "present only in the content store",
						})
					}
				}
			}
		}

		switch {
		case mirrorPath == "" && !d.IsModule():
			// 内容级承诺要求聚合 digest 真的与 lock 对齐。根条目的 shape 来自
			// mirror 的 Git tree；没有它，store 里的字节就算全对，也无法证明
			// “这份内容还是 lock 钉的那一份”。因此这是**未完成**（exit 4），
			// 不是一条可以忽略的 note。
			operational = append(operational,
				"cannot replay archiveDigest without the local mirror; run `ngm install` to restore it")
		case hasStore && allEntries != nil:
			var got string
			var derr error
			if d.IsModule() {
				// 模块 scope：条目已经相对模块根；直接用 store 字节重放
				// moduleDigest，不需要兄弟模块，也不需要 Git tree。
				got, derr = replayModuleDigestFromEntries(storeEntries)
			} else {
				// 重放整仓 archiveDigest 必须用**整仓条目**；storeEntries 已按
				// subPath 收窄，只适合 vendor 比对与逃逸 symlink 检查。
				got, derr = replayDigestFromEntries(ctx, mirrorPath, allEntries, d, opts)
			}
			if proof != nil {
				proof.ComputedDigest = got
			}
			if derr != nil {
				var badManifest *invalidManifestError
				if errors.As(derr, &badManifest) {
					// 清单被篡改是已确证的完整性失败，不能被资源缺失的口径压过。
					critical = append(critical, derr.Error())
				} else {
					operational = append(operational, "cannot replay the digest from the content store: "+derr.Error())
				}
			} else if got != d.ContentDigest() {
				critical = append(critical, fmt.Sprintf(
					"content store digest mismatch: the installed tree hashes to %s but ngm.lock says %s",
					got, d.ContentDigest()))
				if proof != nil {
					kind := "digest"
					if d.IsModule() {
						kind = "module-digest"
					}
					proof.Mismatches = append(proof.Mismatches, ContentMismatch{
						Path: ".", Kind: kind,
						Expected: d.ContentDigest(), Actual: got,
					})
				}
			}
		}
	}

	// 3) vendor 树 vs content 树（结构；--deep 时追加逐文件字节比对）
	//
	// 路径白名单是**读取端**的第二道门：lock.Read 已经校验过，但 verify 也可能
	// 被直接喂一个内存里构造的 lock。拼接到 vendor 根之前再判一次，越界的条目
	// 不参与任何 os.Stat / 哈希（S1-4）。
	rel := vendor.VendorPathFor(d.VendorPath, d.SubPath)
	if !lock.IsSafeVendorPath(rel) {
		critical = append(critical, "lock path escapes the vendor root: "+rel+" (refused to look at it)")
		if proof != nil {
			proof.Mismatches = append(proof.Mismatches, ContentMismatch{
				Path: rel, Kind: "path", Expected: "a relative path inside vendor", Actual: rel,
			})
		}
		return CheckResult{Check: CheckLanding, Status: StatusFail, Drift: DriftCritical,
			Detail: strings.Join(critical, "; ")}, proof
	}
	vendorTree := filepath.Join(opts.VendorRoot, filepath.FromSlash(rel))
	vr := vendor.VerifyResult{}
	if _, err := os.Stat(vendorTree); err != nil {
		// "没有落地"不是"内容被改"：它是一次未完成的安装（exit 4），
		// 而不是已确证的篡改（exit 2）。--offline 冷 mirror 的实测形态正是
		// "lock 在、mirror 不在、vendor 也没装"三类资源缺失同时出现。
		operational = append(operational, "vendor path is missing: "+vendorTree+
			"; run `ngm install` to materialize it")
	} else if !hasStore || !entriesOK {
		// 有 vendor 但没有可比对的另一侧：没有 store 条目，或条目读不出来。
		// 这仍然只是资源不全——不能因为"找不到参照物"就说内容被改了。
		operational = append(operational, "cannot compare the vendor tree: the content store entry is missing")
	} else {
		var verr error
		vr, verr = vendor.VerifyVendorAgainstEntries(vendorTree, storeEntries, opts.Deep)
		if verr != nil {
			operational = append(operational, "cannot compare vendor with the content store: "+verr.Error())
		} else {
			critical = append(critical, vr.Mismatches...)
			if proof != nil {
				for _, m := range vr.Details {
					proof.Mismatches = append(proof.Mismatches, ContentMismatch{
						Path: m.Path, Kind: m.Kind, Expected: m.Expected, Actual: m.Actual,
					})
				}
			}
		}
	}
	if proof != nil {
		proof.Files = vr.Files
		proof.Symlinks = vr.Symlinks
	}

	switch {
	case len(critical) > 0:
		return CheckResult{Check: CheckLanding, Status: StatusFail, Drift: DriftCritical,
			Detail: strings.Join(critical, "; ")}, proof
	case len(operational) > 0:
		// Operational 为 true：这表示"没能完成比对"，不是"比对结果不符"。
		// Report.ExitCode 据此退 4，而不是 2。
		return CheckResult{Check: CheckLanding, Status: StatusFail, Operational: true,
			Detail: strings.Join(operational, "; ")}, proof
	}

	mode := "structure only"
	if opts.Deep {
		mode = "structure + digest replay + content hashes"
	}
	detail := fmt.Sprintf("vendor tree matches the content store (%d files, %d symlinks; %s)",
		vr.Files, vr.Symlinks, mode)
	if len(notes) > 0 {
		detail += "; note: " + strings.Join(notes, "; ")
	}
	return CheckResult{Check: CheckLanding, Status: StatusOK, Detail: detail}, proof
}

// replayDigestFromStore 用「Git 权威的形状 + content store 的实际字节」重算 digest。
//
// 为什么形状（路径与模式）取自 Git，而不是直接遍历落地目录：
//
//	文件系统无法完整还原 Git 语义。最典型的是可执行位——Windows 上 100755
//	不可表示，若按目录推断模式，同一份内容在不同平台会算出不同 digest，
//	把正常的构建判成完整性失败。所以：**形状来自 mirror 的 commit tree，
//	字节来自落地内容树**。这样既不依赖文件系统元数据，又能检出任何字节篡改。
//
// 传入的 storeRoot 必须是 **完整内容树根**（不含 monorepo 子路径）：lock 里的
// archiveDigest 覆盖整仓，子路径只在 vendor/mappings 层收窄。
//
// 返回的 error 表示"无法完成重放"（文件缺失、无法读取）——调用方按完整性失败
// 处理：证明不出来就必须阻断。
// replayDigestFromEntries 用「Git 权威的路径与模式 + store 条目的字节」重算 digest。
//
// 参数从"store 根目录"改成"条目集合"，理由与上面一致：层 2 换布局后（ADR-019）
// 不再有一个可以拼路径的目录根；而这里真正需要的只是"每个 Git 条目对应的字节"。
// invalidManifestError 标记"不可信清单已被确证篡改"，与"文件读不出来"分开。
// 审计 K-02：两者此前都归 operational(exit 4)，把完整性失败说成可重试的资源缺失。
type invalidManifestError struct{ err error }

func (e *invalidManifestError) Error() string { return e.err.Error() }
func (e *invalidManifestError) Unwrap() error { return e.err }

func replayModuleDigestFromEntries(entries []vendor.ContentEntry) (string, error) {
	records := make([]digest.Record, 0, len(entries))
	for _, e := range entries {
		var content []byte
		if e.Symlink {
			content = []byte(e.LinkTarget)
		} else {
			if e.Full == "" {
				return "", fmt.Errorf("%s: no byte location in the content store", e.Path)
			}
			b, err := os.ReadFile(e.Full)
			if err != nil {
				return "", fmt.Errorf("%s: %w", e.Path, err)
			}
			content = b
		}
		rec := digest.Record{
			Path:       e.Path,
			Mode:       e.Mode,
			BlobSHA256: digest.HashBytes(content),
		}
		// 根条目那一支的 Path/Mode 来自 `git ls-tree`（权威，见 replayDigestFromEntries）；
		// 模块这一支**来自 content store 的清单 JSON**，而那是磁盘上可改写的文件。
		// 清单的字节流以 NUL 分隔字段，所以一个带 NUL 的 Path 能把一条记录改成两条——
		// 于是"重放"可以通过，而它通过的理由是它读的不是锁定内容（v0.107）。
		// 格式的守卫必须在这一层生效：这是**不可信输入**进入摘要计算的唯一位置。
		if err := digest.ValidateRecord(rec); err != nil {
			return "", &invalidManifestError{fmt.Errorf("content store manifest is not a valid manifest: %w", err)}
		}
		records = append(records, rec)
	}
	if err := digest.ValidateUniquePaths(records); err != nil {
		return "", &invalidManifestError{fmt.Errorf("content store manifest is not a valid manifest: %w", err)}
	}
	return digest.Digest(digest.BuildModuleManifest(records)), nil
}

// extraStoreEntries 返回"在 content store 清单里、却不在 lock 钉住的 Git tree 里"的路径。
//
// 与 replayDigestFromEntries 的分工：那一个按 Git tree 正向取字节算 digest，
// 本函数做**反向集合**比对。只有两者合起来才能同时抓住"少了"与"多了"——
// 聚合 digest 对"多了"不敏感（重放只遍历权威 tree），而落地层按 store 清单
// 全部物化，所以"多了"会真实出现在 vendor 里。
//
// 无法读取 Git tree 时返回 nil：这不是"没有多余条目"的结论，而是一次没查成；
// 调用方另有 mirror 缺失/不可读的 operational 分支负责报资源缺失（exit 4），
// 本函数绝不能把"没查成"伪装成"查过了、没问题"。
func extraStoreEntries(ctx context.Context, mirrorPath string, storeEntries []vendor.ContentEntry,
	d *lock.Dependency, opts Options) []string {
	entries, err := git.ListTree(ctx, opts.GitOpts, mirrorPath, d.Commit)
	if err != nil {
		return nil
	}
	inTree := make(map[string]bool, len(entries))
	for _, e := range entries {
		if e.Mode == digest.ModeTree {
			continue
		}
		inTree[e.Path] = true
	}
	var extra []string
	seen := map[string]bool{}
	for _, e := range storeEntries {
		if !inTree[e.Path] && !seen[e.Path] {
			extra = append(extra, e.Path)
			seen[e.Path] = true
		}
	}
	sort.Strings(extra)
	return extra
}

func replayDigestFromEntries(ctx context.Context, mirrorPath string, storeEntries []vendor.ContentEntry,
	d *lock.Dependency, opts Options) (string, error) {
	entries, err := git.ListTree(ctx, opts.GitOpts, mirrorPath, d.Commit)
	if err != nil {
		return "", err
	}

	// archiveDigest 覆盖整仓，因此这里吃到的是**整仓条目**（由 checkLanding
	// 传入 allEntries，而不是按 subPath 收窄后的 storeEntries）。这样路径口径
	// 与 lock 的清单一致，subPath 的 --deep 不会再把文件报成 missing。
	byPath := make(map[string]vendor.ContentEntry, len(storeEntries))
	for _, e := range storeEntries {
		byPath[e.Path] = e
	}

	records := make([]digest.Record, 0, len(entries))
	for _, e := range entries {
		if e.Mode == digest.ModeTree {
			continue
		}
		se, ok := byPath[e.Path]
		if !ok {
			return "", fmt.Errorf("%s: missing from the content store", e.Path)
		}

		var content []byte
		if e.Mode == digest.ModeSymlink {
			if !se.Symlink {
				return "", fmt.Errorf("%s: expected a symlink in the content store", e.Path)
			}
			content = []byte(se.LinkTarget)
		} else {
			if se.Full == "" {
				return "", fmt.Errorf("%s: has no content location in the store", e.Path)
			}
			content, err = os.ReadFile(se.Full)
			if err != nil {
				return "", fmt.Errorf("%s: %w", e.Path, err)
			}
		}

		records = append(records, digest.Record{
			Path:       e.Path,
			Mode:       e.Mode,
			BlobSHA256: digest.HashBytes(content),
		})
	}

	return digest.Digest(digest.BuildManifest(records)), nil
}

// metaMismatches 比对 content store 的 meta.json 与 lock 声明。
//
// **只校验身份类字段，不校验来源类字段**（repo / commit / subPath）。
//
// 原因：层 2 是内容寻址的——相同内容只能存在一份，因此两个依赖（乃至两个
// 项目）内容相同时**合法地共享同一个条目**，而 meta.json 记录的是**首次写入者**
// 的来源。把 repo / commit 差异当成失败，等于把"内容去重生效"误报成
// "完整性被破坏"，会让 verify 在正常仓库上大面积假阳性。
//
// 真正需要拦住的只有两件事：
//
//   - digest 目录名与 meta 自述不符 → store 被手工搬动/拼接（目录名不再是内容的身份）
//   - 清单规范版本变化 → ADR-008 升级后旧 digest 不再可解释
//
// "层 2 里的字节是否仍是 lock 声明的那一份"由 --deep 的 digest 重放回答；
// 只靠 meta.json 是答不了的（那是自述，不是证据）。
func metaMismatches(d *lock.Dependency, meta *vendor.Meta) []string {
	var out []string
	wantDigest := d.ContentDigest()
	if meta.Digest != wantDigest {
		out = append(out, fmt.Sprintf(
			"content store entry %s describes itself as %s (the store is inconsistent)",
			wantDigest, meta.Digest))
	}
	wantManifest := digest.ManifestVersion
	if d.IsModule() {
		wantManifest = digest.ModuleManifestVersion
	}
	if meta.ManifestVersion != wantManifest {
		out = append(out, fmt.Sprintf(
			"content store entry was written with manifest spec %q but this build uses %q",
			meta.ManifestVersion, wantManifest))
	}
	return out
}

// （原 contentTreeFor 已移除：它返回的是"store 里的目录根"，而层 2 换布局后
// 不再有这样一个目录（ADR-019）。子路径的收窄改由 vendor.EntriesUnder 在**条目层**做，
// 与 cmd 层 env.ContentReader 的口径一致：monorepo 只落地并校验子目录。）

// aggregateDrift 取各检查中最严重的分类（critical > unexpected > expected）。
func aggregateDrift(checks []CheckResult) DriftKind {
	worst := DriftNone
	for _, c := range checks {
		if c.Drift.Rank() > worst.Rank() {
			worst = c.Drift
		}
	}
	return worst
}

// remediationFor 给出下一步建议（observability.md 输出示例里的 `→` 行）。
//
// 语气按严重度递进：expected 是"可以接受"，unexpected 是"去确认"，
// critical 是"禁止构建，先查清楚"。
func remediationFor(res *DepResult) string {
	switch {
	case res.Err != "":
		// **最贴近成因的那一层**写下的建议优先（v0.35）。
		//
		// 这是 v0.28 那条原则（"建议沿包装链找第一句非空的"）在**报告**这一侧的同一句话：
		// 权限层知道该往哪个键里加哪个 host，mirror 层知道"跑一次在线就好"——
		// 这个函数**猜不出来**。只有链上没有建议时才退回下面那句通用话。
		if res.ErrHint != "" {
			return res.ErrHint
		}
		// **点名命令**（v0.34）：原来写的是 "re-run without --offline"——
		// 说了要做什么，却没说**用什么做**。实测（v0.34）两条触发路径：
		//   · mirror 不在（--offline 冷启动）⇒ `ngm install` 会把它取下来；
		//   · 网络被策略拒（permission denied: net:github.com）⇒ 去掉 --offline 重跑仍会被拒，
		//     但那时用户看到的是**权限层**的报错与它自己的建议，比这句话准。
		// 两条命令都真实存在，连起来能覆盖实测到的两种成因。
		return "the check could not complete; run `ngm install` to refresh the local mirror, " +
			"or re-run `ngm verify` without --offline"
	case res.DriftKind == DriftExpected:
		return fmt.Sprintf("expected update, not blocking; run `ngm update %s` to accept it", res.Name)
	case res.DriftKind == DriftUnexpected:
		return fmt.Sprintf("confirm the change with the upstream owner, then run `ngm update %s`; "+
			"if nobody moved it, the upstream repository may be compromised", res.Name)
	case res.DriftKind == DriftCritical:
		return "do NOT build from this tree; investigate how the bytes changed, " +
			"then re-run `ngm install` to restore provable content"
	default:
		return ""
	}
}

// 这里原本有一个 `codeOf`：按错误码把解析失败分成"网络类"与"其余"。
//
// v0.112 把它删掉了，因为那条策略本身是错的：它把**未知失败的默认值**定成
// "非预期漂移"（exit 1），理由是"别让真正的缺陷被当成可重试"。但漂移是一个
// **结论**——它说"上游变了、你的树与 lock 对不上"——而结论必须有证据。
// 权限拒绝恰恰不是网络码，于是落进"其余"，被说成漂移（实测：
// `permission denied: net:gitee.com` ⇒ `driftKind: unexpected`）。
//
// 新规则只看**问到没有**（`resolve.IsRefNotFound`），其余一律 operational。
// 代价是"未知失败"现在会被标成可重试——但那仍然是失败（exit 4），
// 只是不再冒充一个我们没有证据的判断。
