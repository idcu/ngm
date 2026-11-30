package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/idcu/ngm/internal/config"
	"github.com/idcu/ngm/internal/core/atomicfile"
	"github.com/idcu/ngm/internal/core/digest"
	"github.com/idcu/ngm/internal/core/errs"
	"github.com/idcu/ngm/internal/core/git"
	"github.com/idcu/ngm/internal/core/localfs"
	"github.com/idcu/ngm/internal/core/lock"
	"github.com/idcu/ngm/internal/core/resolve"
	"github.com/idcu/ngm/internal/core/vendor"
	"github.com/idcu/ngm/internal/mappings"
)

const installUsage = `ngm install — resolve dependencies and produce ngm.lock

USAGE:
  ngm install [--dir=<dir>] [--digest] [--frozen-lockfile] [--offline] [--allow-fresh] [--json]

FLAGS:
  --dir               project directory containing ngm.json (default: .)
  --digest            also print each dependency's archiveDigest
  --frozen-lockfile   never resolve a new ref and never write ngm.lock
  --offline           never touch the network
  --allow-fresh       skip minimumReleaseAge for this install (ADR-050; default P1D
                      when supplyChain is configured). Whitelists still apply.
  --json              write a machine-readable report to stdout (CI should use this);
                      progress text and warnings then go to stderr

BEHAVIOR (architecture/locking.md §更新策略):
  no ngm.lock   resolve from ngm.json → write lock → populate content store
  has ngm.lock  trust the lock (do NOT re-resolve refs); verify it still matches
                ngm.json, and make sure the content store is populated

CI MODES (v0.2 F):
  --frozen-lockfile         fail (exit 3) if ngm.lock is missing or does not
                            match ngm.json. Downloading is still allowed: a cold
                            content store may fetch. What it forbids is deciding
                            a new commit - that must come from the committed lock.
  --offline                 no network at all. A cold content store and a cold
                            mirror both fail (exit 4): "offline" must never mean
                            "installed something slightly different".
  --frozen-lockfile --offline
                            fully reproducible offline install - the CI default.
                            Needs ngm.lock committed and a warm content store.

EXIT CODES:
  0  installed
  1  verifyOnLock is on and the post-install re-check found drift or a policy failure
  2  integrity: a postinstall hook failed or timed out, or the vendored bytes did not verify
  3  configuration, policy or lock error (a definition that does not parse,
     --frozen-lockfile with a missing or out-of-sync lock, a policy that rejects the graph)
  4  Git or network failure (including --offline with a missing local mirror);
     another ngm install held this project's lock past the wait limit
  5  a dependency declares a postinstall hook and Deno is missing or unusable
`

// runInstall 处理 `ngm install`。
//
// 与 `ngm update` 的分工（locking.md §更新策略）：
//
//	install  尊重既有 lock：不重新解析 ref，只确保内容落地
//	update   重新解析 ref → 新 commit → 新 digest → 刷新 lock
func runInstall(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("install", stderr)
	dirFlag := fs.String("dir", ".", "project directory")
	digestFlag := fs.Bool("digest", false, "also print each archiveDigest")
	frozen := fs.Bool("frozen-lockfile", false, "never resolve a new ref or write ngm.lock")
	offline := fs.Bool("offline", false, "never touch the network")
	allowFresh := fs.Bool("allow-fresh", false, "skip the minimumReleaseAge gate for this install (ADR-050)")
	jsonOut := fs.Bool("json", false, "machine-readable report")

	c := newCmdContext(ctx, args, stdout, stderr, fs)
	c.usage(installUsage)
	if !c.parse([]flagSpec{
		{Name: "dir"}, {Name: "digest", Bool: true},
		{Name: "frozen-lockfile", Bool: true}, {Name: "offline", Bool: true},
		{Name: "allow-fresh", Bool: true}, {Name: "json", Bool: true},
	}, jsonOut) {
		return 3
	}
	ctx = c.ctx
	if fs.NArg() > 0 {
		return c.rejectExtraArgs(installUsage, "install takes no positional arguments")
	}

	env, envCode := c.env(*dirFlag)
	if envCode != 0 {
		return envCode
	}
	// 项目级互斥：install 会改 ngm.lock / ngm.mappings.json / ngm.vendor，两个进程
	// 交错执行时 cleanupStaleVendor 会按自己读到的旧 lock 删掉对方刚落地的目录，
	// 结局是"两个都报成功、磁盘上是两份安装的混合体"（见 internal/core/proclock）。
	// 锁在**读任何状态之前**取得，否则读到的 lock 可能在落地期间被另一个进程换掉。
	plock, lerr := acquireProjectLock(env, stderr)
	if lerr != nil {
		return runErr(ctx, stdout, stderr, lerr)
	}
	defer func() { _ = plock.Release() }()
	pf, err := env.ReadManifest()
	if err != nil {
		return runErr(ctx, stdout, stderr, err)
	}
	roots := patchedSpecs(pf)

	lf, err := lock.Read(env.LockPath())
	if err != nil {
		return runErr(ctx, stdout, stderr, err)
	}

	// --frozen-lockfile 是 CI 的核心承诺："装出来的东西必须与提交的 lock 一致"。
	// 因此缺 lock、或 lock 与声明不一致，都必须**失败**（exit 3）而不是退化成
	// 重新解析——后者会让 CI 在没人改 lock 的情况下装出别的内容，
	// 而"lock 已提交、安装即可复现"这个前提也就被悄悄绕过了。
	if *frozen {
		if lf == nil {
			return runErr(ctx, stdout, stderr, errs.New(
				errs.CodeConfigInvalid,
				"--frozen-lockfile: no ngm.lock at "+env.LockPath(),
				"commit ngm.lock to the repository, or run `ngm install` without --frozen-lockfile to create it"))
		}
		if missing := lockManifestMismatch(lf, roots); len(missing) > 0 {
			return runErr(ctx, stdout, stderr, errs.New(
				errs.CodeConfigInvalid,
				"--frozen-lockfile: ngm.lock does not match ngm.json ("+strings.Join(missing, ", ")+")",
				"run `ngm update` and commit the lock, or drop --frozen-lockfile"))
		}
	}
	// 离线且没有 lock：无从解析（读上游 manifest 需要网络），也不能凭空造一个
	if *offline && lf == nil {
		return runErr(ctx, stdout, stderr, errs.New(
			errs.CodeGitFetch,
			"--offline: no ngm.lock to install from",
			"commit ngm.lock; an offline install can only materialise what the lock already pins"))
	}

	// --json 时人类文本改走 stderr（cli.md 的全局约定："机器可读输出走 stdout，
	// 人类文本与诊断走 stderr"）——stdout 必须只含一份 JSON。
	humanOut := stdout
	if *jsonOut {
		humanOut = stderr
	}
	rep := &writeReport{Version: writeReportVersion, Command: "install", Offline: *offline}
	envelope := &jsonErrorSink{w: stdout}

	// 决策：lock 是否仍与 ngm.json 一致？
	if lf != nil {
		missing := lockManifestMismatch(lf, roots)
		if len(missing) == 0 {
			code := installFromLock(ctx, env, pf, lf, *digestFlag, *offline, rep, humanOut, stderr, envelope)
			return emitWriteReport(ctx, stdout, stderr, rep, code, *jsonOut, envelope)
		}
		fmt.Fprintf(humanOut,
			"ngm.lock does not match ngm.json (%s); re-resolving\n",
			strings.Join(missing, ", "))
	}

	code := installFresh(ctx, env, pf, roots, lf, *digestFlag, *offline, *allowFresh, rep, humanOut, stderr, envelope)
	return emitWriteReport(ctx, stdout, stderr, rep, code, *jsonOut, envelope)
}

// materializeVendor 落地 vendor 树、写出 ngm.mappings.json，然后按策略处理安装后钩子。
//
// vendor 与 mappings 由同一份 content 子树派生，因此"映射指向的路径"
// 与"vendor 里真实的文件"必然一致。
//
// install（两条路径）与 update 共用本函数，因此 postinstall 的执行入口只有这一处：
// 钩子的语义是"代码就位之后要做的事"，三个入口各写一遍必然会漏掉某个。
func materializeVendor(
	ctx context.Context,
	env *projectEnv,
	pf *config.ProjectFile,
	items []digestNode,
	previous *lock.File,
	stdout, stderr io.Writer,
) error {
	// 先于任何磁盘写入检查大小写折叠后的 vendor 路径冲突：在大小写敏感
	// 文件系统上它们是两个目录，在 Windows/macOS 上却是同一个——后者会在
	// 第二次 Materialize 时把前一个依赖的内容覆盖掉，而 install 仍报成功。
	if err := ensureNoCaseOnlyCollision(env, pf, items); err != nil {
		return err
	}
	// 先清理上一次 lock 中、本次已不再需要的 vendor 目录。必须在落地之前：
	// 旧根依赖被移除、但同仓库的模块子路径仍保留时，删掉旧根再落地模块，
	// 才不会把旧根文件留在模块目录旁（见 P1 回归：remove 后 install）。
	if err := cleanupStaleVendor(env, pf, previous, items); err != nil {
		return err
	}

	// 失败回滚的基线：哪些 vendor 目录**调用前就已经存在**（D2）。
	//
	// 只有"本次新建"的目录会被清掉——已有的目录可能被覆盖，无法逐字节恢复，
	// 但至少不会留下一个"新目录 + 半套文件"的状态。lock 在 fresh install 里
	// 要等钩子通过后才写，所以失败时 lock 与调用前一致。
	preexisting := existingVendorPaths(env, pf, items)
	mappingsPath := mappings.Find(env.ProjectDir)
	_, mstatErr := os.Stat(mappingsPath)
	// mappings 也要能回滚：它在钩子之前写、lock 在钩子之后写，钩子失败时
	// 若只回滚 vendor，磁盘上会留下"新 mappings + 旧 lock"——mappings 指向
	// 已经被回滚掉的 vendor 目录，`ngm build` 于是从"能跑"变成"找不到文件"。
	// 读不到就按不可回滚处理（只在原本不存在时删掉），不猜。
	prevMappings, mreadErr := os.ReadFile(mappingsPath)
	hadMappings := mreadErr == nil
	rollback := func() {
		// 共享 vendor：别的项目可能刚依赖我们写下的同一条目，不删目录。
		// 但 mappings 是本项目的文件，仍要回到调用前的样子。
		if pf == nil || pf.Vendor == nil || !strings.EqualFold(pf.Vendor.Mode, "global") {
			removeNewVendorDirs(env, pf, items, preexisting)
		}
		switch {
		case hadMappings:
			_ = atomicfile.Write(mappingsPath, prevMappings)
		case os.IsNotExist(mstatErr):
			_ = os.Remove(mappingsPath)
		}
	}

	mr, err := env.MaterializeVendorAndMappings(pf, items)
	if err != nil {
		rollback()
		return err
	}
	for _, w := range mr.Warnings {
		fmt.Fprintf(stderr, "warning: %s\n", w)
	}
	if werr := writeMappingsChecked(env, mr.Mappings); werr != nil {
		rollback()
		return werr
	}

	// 钩子在 vendor 与 mappings 都就位之后才跑：钩子看到的世界应当与最终状态一致。
	if herr := runPostInstall(ctx, env, pf, items, stdout, stderr); herr != nil {
		rollback()
		return herr
	}
	return nil
}

// ensureNoCaseOnlyCollision 在**目标文件系统**上确认没有"仅大小写不同"的落点。
//
// 两个调用点都要：materializeVendor 里带全量 items（能发现 git↔本地冲突），
// installFresh 开头带 nil（必须在 local-dir 逐条落地**之前**就拒绝，否则先落地
// 的那条已经被后一条覆盖，再报错也晚了——v0.139 实测）。
func ensureNoCaseOnlyCollision(env *projectEnv, pf *config.ProjectFile, items []digestNode) error {
	a, b, collides := caseOnlyVendorCollision(items, localVendorRels(pf))
	if !collides {
		return nil
	}
	root := env.VendorRoot(pf)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return errs.Wrap(errs.CodeConfigInvalid, "create vendor root "+root,
			"check directory permissions", err)
	}
	if !vendor.IsCaseInsensitiveDir(root) {
		// 大小写敏感的文件系统能装下两个真实目录：不按 GOOS 猜，按目标卷判。
		return nil
	}
	return errs.New(errs.CodeConfigInvalid,
		"two dependencies map to the same vendor path on a case-insensitive filesystem: "+
			a+" and "+b,
		"declare the repository with one casing; this filesystem cannot hold both directories")
}

// caseOnlyVendorCollision 找出第一对"仅大小写不同"的 vendor 路径。
//
// 纯检测、不碰磁盘：是否真的会冲突由 `vendor.IsCaseInsensitiveDir` 在
// **目标文件系统**上判定（与 ensureNoCaseCollisions 同一条纪律——不按 GOOS 猜，
// Linux 也能挂 case-insensitive 卷）。这样大小写敏感的文件系统仍然允许两个
// 真实目录共存，而不是被一条推测性的规则误拒。
//
// localRels 是本地目录来源的落点（`local/<name>`）：它们不经过 git 的
// digestNode，因此必须显式并入。否则 `local:Mod` 与 `local:mod` 会落到同一个
// 目录、后装者覆盖先装者，而 install 仍报"装好 2 个"（v0.139 实测）。
func caseOnlyVendorCollision(items []digestNode, localRels []string) (a, b string, ok bool) {
	seen := make(map[string]string, len(items)+len(localRels))
	record := func(rel string) (string, string, bool) {
		if rel == "" {
			return "", "", false
		}
		key := strings.ToLower(rel)
		if prev, dup := seen[key]; dup && prev != rel {
			return prev, rel, true
		}
		if _, dup := seen[key]; !dup {
			seen[key] = rel
		}
		return "", "", false
	}
	for _, dn := range items {
		if a, b, hit := record(vendor.VendorPathFor(dn.Repo.MirrorRelPath(), dn.SubPath)); hit {
			return a, b, true
		}
	}
	for _, rel := range localRels {
		if a, b, hit := record(rel); hit {
			return a, b, true
		}
	}
	return "", "", false
}

// existingVendorPaths 返回 items 中**当前已存在**的 vendor 目录（相对路径集合）。
func existingVendorPaths(env *projectEnv, pf *config.ProjectFile, items []digestNode) map[string]bool {
	out := make(map[string]bool, len(items))
	root := env.VendorRoot(pf)
	for _, dn := range items {
		rel := vendor.VendorPathFor(dn.Repo.MirrorRelPath(), dn.SubPath)
		if rel == "" || out[rel] {
			continue
		}
		if abs, ok := safeVendorChild(root, rel); ok {
			if info, err := os.Stat(abs); err == nil && info.IsDir() {
				out[rel] = true
			}
		}
	}
	return out
}

// removeNewVendorDirs 删除本次新建（调用前不存在）的 vendor 目录。
func removeNewVendorDirs(env *projectEnv, pf *config.ProjectFile, items []digestNode, preexisting map[string]bool) {
	root := env.VendorRoot(pf)
	seen := make(map[string]bool, len(items))
	for _, dn := range items {
		rel := vendor.VendorPathFor(dn.Repo.MirrorRelPath(), dn.SubPath)
		if rel == "" || preexisting[rel] || seen[rel] {
			continue
		}
		seen[rel] = true
		if abs, ok := safeVendorChild(root, rel); ok {
			_ = os.RemoveAll(abs)
		}
	}
}

// lockManifestMismatch 返回 ngm.json 中无法由现有 lock 满足的声明。
//
// 判定口径：根声明必须在 lock 中存在，且 ref / refType 一致——
// 否则说明 ngm.json 被改动过，lock 已过期。
//
// 反过来也要检查：lock 里标记为“根声明”的条目，如果 ngm.json 已经不再声明，
// 这份 lock 同样过期。没有这一半，`ngm remove` 之后 `ngm install` 会继续按旧
// lock 安装被删掉的依赖（P1 回归）。
//
// 只检查**直接根声明**：lock 还包含传递依赖，它们的增减由重新解析决定。
func lockManifestMismatch(lf *lock.File, roots []resolve.DepSpec) []string {
	var out []string
	declared := make(map[string]bool, len(roots))
	for _, r := range roots {
		declared[r.Key()] = true
	}
	for _, r := range roots {
		d, ok := lf.Find(r.Name, r.SubPath)
		if !ok {
			out = append(out, r.Name+" (missing from lock)")
			continue
		}
		if d.Ref != r.Ref || resolve.RefType(d.RefType) != r.RefType {
			out = append(out, r.Name+" ("+d.Ref+" ("+d.RefType+") → "+r.Ref+" ("+string(r.RefType)+"))")
		}
	}
	for i := range lf.Dependencies {
		d := &lf.Dependencies[i]
		if !requiredByRoot(d) || declared[d.Key()] {
			continue
		}
		label := d.Name
		if d.SubPath != "" {
			label += "#" + d.SubPath
		}
		out = append(out, label+" (in ngm.lock but no longer declared)")
	}
	return out
}

// requiredByRoot 报告该 lock 条目是否由项目根直接声明。
func requiredByRoot(d *lock.Dependency) bool {
	for _, from := range d.RequiredBy {
		if from == lock.RootRequirer {
			return true
		}
	}
	return false
}

// installFresh 从 ngm.json 完整解析并生成 lock。
// errOut 是 --json 错误信封的唯一出口（真正的 stdout）；stdout 形参只收进度文本。
// shortLocalDigest 把 sha256:<64hex> 截成可读短形，仅用于诊断文案。
func shortLocalDigest(s string) string {
	if len(s) > 22 {
		return s[:22] + "…"
	}
	return s
}

func installFresh(ctx context.Context, env *projectEnv, pf *config.ProjectFile, roots []resolve.DepSpec, previous *lock.File, showDigest, offline, allowFresh bool, rep *writeReport, stdout, stderr, errOut io.Writer) int {
	// 供应链策略：白名单在解析阶段生效（ADR-009），命中即 exit 3 并附来源链
	pol, perr := projectPolicy(pf)
	if perr != nil {
		return runErr(ctx, errOut, stderr, perr)
	}
	// ADR-050：--allow-fresh 只对本次解析跳过晾晒期，白名单等其他门禁仍生效；
	// 用副本改，避免"一次性逃生"泄漏给同进程后续命令。
	if allowFresh {
		pol = pol.WithoutMinimumAge()
		fmt.Fprintln(stderr, "warning: --allow-fresh skips the minimumReleaseAge gate for this install")
	}
	opts := env.GraphOptions()
	opts.CheckRepo = pol.CheckRepo
	if offline {
		// 解析要读上游 manifest，离线时只能来自本地 mirror（与 verify 同一语义）
		opts.EnsureMirror = offlineEnsureMirror(env)
	}

	g, err := resolve.ResolveGraph(ctx, roots, opts)
	if err != nil {
		return runErr(ctx, errOut, stderr, err)
	}
	// 落点预检必须早于**任何**落地：下面的循环会逐条 materialize local-dir，
	// 若等到 materializeVendor 才发现大小写冲突，先落地的那条已经被后一条
	// 覆盖掉了（v0.139 实测：`local:Mod` 与 `local:mod` 互相覆盖仍报成功）。
	if err := ensureNoCaseOnlyCollision(env, pf, nil); err != nil {
		return runErr(ctx, errOut, stderr, err)
	}
	// 晾晒期只能在解析**之后**判定：时间源是 commit 的 committer date
	if err := checkReleaseAges(ctx, env, g, pol); err != nil {
		return runErr(ctx, errOut, stderr, err)
	}

	// 上游把 Git 依赖写在 package.json 等情况：提示但不阻断
	for _, w := range g.Warnings {
		fmt.Fprintf(stderr, "warning: %s\n", w)
	}

	lf := lock.NewFile()
	now := time.Now()
	items := make([]digestNode, 0, len(g.Nodes))
	materials := newMaterialCache()
	proofs, pferr := buildModuleProofs(ctx, env, g.Nodes)
	if pferr != nil {
		return runErr(ctx, errOut, stderr, pferr)
	}

	for _, n := range g.Nodes {
		// local-dir 来源：不经 git content store，直接把源目录复制到 vendor/local/<name>。
		// 内容锚点是 dirDigest（n.Commit 已由 resolveLocalOne 算出），verify 重算目录摘要比对。
		if n.RefType == resolve.RefTypeLocalDir {
			name, nerr := localfs.RelName(n.Name)
			if nerr != nil {
				return runErr(ctx, errOut, stderr, errs.Wrap(errs.CodeConfigInvalid, nerr.Error(), "use local:<name> where <name> is a single safe path segment", nil))
			}
			rel := filepath.Join("local", name)
			dst := filepath.Join(env.VendorRoot(pf), rel)
			// 不跟随符号链接：linkMode=symlink 时 dst 本身是指向源目录的链接，
			// 走 RemoveAll 的通用路径等于把"删链接"寄托在 reparse point 的细节上。
			if err := removeVendorEntry(dst); err != nil {
				return runErr(ctx, errOut, stderr, err)
			}
			if err := localfs.Materialize(n.LocalRoot, dst, linkModeOf(pf)); err != nil {
				return runErr(ctx, errOut, stderr, err)
			}
			lf.Dependencies = append(lf.Dependencies, lock.Dependency{
				Name:       n.Name,
				Ref:        n.Ref,
				RefType:    string(n.RefType),
				DirDigest:  n.Commit, // resolveLocalOne 已把 dirDigest 放进 n.Commit
				SourcePath: n.SourcePath,
				ResolvedAt: lock.FormatResolvedAt(now),
				VendorPath: filepath.ToSlash(rel),
				RequiredBy: n.RequiredBy,
			})
			stampPatch(pf, lf, n.Name, n.Ref)
			if rep != nil {
				rep.Dependencies = append(rep.Dependencies, writeReportDep{
					Name: n.Name, Ref: n.Ref, RefType: string(n.RefType),
					ArchiveDigest: n.Commit, VendorPath: filepath.ToSlash(rel), Source: "local-dir",
				})
			}
			fmt.Fprintf(stdout, "%s@%s (local-dir) → %s\n", n.Name, n.Ref, n.Commit)
			continue
		}

		proof := proofs[n.Key]
		var archiveDigest string

		if n.SubPath == "" {
			// 根 scope：整仓 archiveDigest + archive content store。
			// v0.68：一次算出（条目 + 内容 + digest），把材料交给 Put 复用。
			// v0.101：同一 commit 的多个根依赖共享 material。
			material, derr := materials.get(ctx, env.GitOpts, n.MirrorPath, n.Commit)
			if derr != nil {
				return runErr(ctx, errOut, stderr, derr)
			}
			archiveDigest = material.Digest
			if _, perr := env.Store.Put(ctx, env.GitOpts, n.MirrorPath, vendor.Meta{
				Repo:     n.Name,
				Commit:   n.Commit,
				Digest:   archiveDigest,
				Material: material,
			}); perr != nil {
				return runErr(ctx, errOut, stderr, perr)
			}
		} else {
			// 模块 scope：只写模块 content store；不再为它写整仓条目。
			if proof.Material == nil {
				return runErr(ctx, errOut, stderr, errs.New(
					errs.CodeConfigInvalid,
					n.Key+": module proof material is missing",
					"this is an internal inconsistency; re-run `ngm install`"))
			}
			if _, perr := env.Store.Put(ctx, env.GitOpts, n.MirrorPath, vendor.Meta{
				Repo:            n.Name,
				Commit:          n.Commit,
				Digest:          proof.Digest,
				SubPath:         n.SubPath,
				ManifestVersion: digest.ModuleManifestVersion,
				Material:        proof.Material,
			}); perr != nil {
				return runErr(ctx, errOut, stderr, perr)
			}
		}

		contentDigest := archiveDigest
		if n.SubPath != "" {
			contentDigest = proof.Digest
		}
		// local-git 的来源字段与 vendor 命名空间（ADR-052）：
		// 证明链与 git 来源共用，但身份与落地走 local/ 命名空间。
		vendorPath := n.Repo.MirrorRelPath()
		var sourcePath, localRepo string
		if n.RefType == resolve.RefTypeLocalGit {
			vendorPath = "local/" + strings.TrimPrefix(n.Name, "local:")
			sourcePath = n.SourcePath
			localRepo = n.LocalRepo
		}
		lf.Dependencies = append(lf.Dependencies, lock.Dependency{
			Name:          n.Name,
			Ref:           n.Ref,
			RefType:       string(n.RefType),
			Commit:        n.Commit,
			ArchiveDigest: archiveDigest,
			ModuleDigest:  proof.Digest,
			SubtreeOid:    proof.SubtreeOid,
			Version:       proof.Version,
			ResolvedAt:    lock.FormatResolvedAt(now),
			VendorPath:    vendorPath,
			SourcePath:    sourcePath,
			LocalRepo:     localRepo,
			SubPath:       n.SubPath,
			// v0.73（ADR-028）：直接边写进 lock。n.RequiredBy 是解析出的
			// **直接引用者**节点 Key（根声明处为 "(root)"），序列化时由
			// Marshal 归一（排序 + 去重）——同一份解析 ⇒ 同一份字节。
			RequiredBy: n.RequiredBy,
		})
		stampPatch(pf, lf, n.Name, n.Ref)
		items = append(items, digestNodeFromResolved(n, archiveDigest, proof.Digest))
		if rep != nil {
			rep.Dependencies = append(rep.Dependencies, writeReportDep{
				Name: n.Name, Ref: n.Ref, RefType: string(n.RefType), SubPath: n.SubPath,
				Commit: n.Commit, ArchiveDigest: archiveDigest,
				ModuleDigest: proof.Digest, SubtreeOid: proof.SubtreeOid, Version: proof.Version,
				VendorPath: n.Repo.MirrorRelPath(), Source: "resolved",
			})
		}
		printResolved(stdout, n, contentDigest, showDigest)
	}

	// 因 root wins 被忽略的传递声明：必须在整张图展开完成后输出
	// （IgnoredRefs 在展开过程中逐步填充，循环内打印会漏掉后填充的）
	for _, n := range g.Nodes {
		for _, ig := range n.IgnoredRefs {
			fmt.Fprintf(stderr, "note: %s\n", ig)
		}
	}

	// vendor 落地 + mappings（从同一份 content 派生，保证指向一致）
	if err := materializeVendor(ctx, env, pf, items, previous, stdout, stderr); err != nil {
		return runErr(ctx, errOut, stderr, err)
	}

	lf.Sort()
	if err := writeLockChecked(env, lf); err != nil {
		return runErr(ctx, errOut, stderr, err)
	}

	fmt.Fprintf(stdout, "\ninstalled %d dependencies; wrote %s and %s\n",
		len(lf.Dependencies), env.LockPath(), mappings.FileName)
	return autoVerifyAfterLock(ctx, env, pf, pol, offline, rep, stdout, stderr, errOut)
}

// installFromLock 尊重既有 lock：不重新解析 ref，只确保内容就绪。
//
// 这是 v0.1 的可复现性核心——同一 lock 在不同机器上必须安装出相同内容。
func installFromLock(ctx context.Context, env *projectEnv, pf *config.ProjectFile, lf *lock.File, showDigest, offline bool, rep *writeReport, stdout, stderr, errOut io.Writer) int {
	// verifyOnLock 需要策略：在这里读一次，避免走到底再解析一遍配置
	pol, perr := projectPolicy(pf)
	if perr != nil {
		return runErr(ctx, errOut, stderr, perr)
	}
	items := make([]digestNode, 0, len(lf.Dependencies))
	fromStore := 0

	// --offline 的"绝不触网"在这里落地：换成一个只认既有 mirror 的实现，
	// mirror 冷就直接 exit 4（而不是退化成 clone）。
	ensure := env.EnsureMirror
	if offline {
		ensure = offlineEnsureMirror(env)
	}

	for i := range lf.Dependencies {
		d := &lf.Dependencies[i]

		// local-dir 来源：从 lock 记录的 sourcePath 复制目录到 vendor。
		// 内容由 dirDigest 证明（自动校验源是否与 lock 一致）。
		if resolve.RefType(d.RefType) == resolve.RefTypeLocalDir {
			name, nerr := localfs.RelName(d.Name)
			if nerr != nil {
				return runErr(ctx, errOut, stderr, errs.Wrap(errs.CodeConfigInvalid, nerr.Error(), "use local:<name> where <name> is a single safe path segment", nil))
			}
			abs, perr := env.ResolveLocalDirPath(d.SourcePath)
			if perr != nil {
				return runErr(ctx, errOut, stderr, perr)
			}
			actual, derr := localfs.BuildDirDigest(abs)
			if derr != nil {
				return runErr(ctx, errOut, stderr, derr)
			}
			if actual != d.DirDigest {
				return runErr(ctx, errOut, stderr, errs.New(errs.CodeDigestMismatch,
					fmt.Sprintf("%s: source directory changed since lock (locked %s, current %s)",
						d.Name, shortLocalDigest(d.DirDigest), shortLocalDigest(actual)),
					"re-run `ngm install` to re-pin the directory content"))
			}
			rel := filepath.Join("local", name)
			dst := filepath.Join(env.VendorRoot(pf), rel)
			if err := removeVendorEntry(dst); err != nil {
				return runErr(ctx, errOut, stderr, err)
			}
			if err := localfs.Materialize(abs, dst, linkModeOf(pf)); err != nil {
				return runErr(ctx, errOut, stderr, err)
			}
			if rep != nil {
				rep.Dependencies = append(rep.Dependencies, writeReportDep{
					Name: d.Name, Ref: d.Ref, RefType: string(d.RefType),
					ArchiveDigest: d.DirDigest, VendorPath: filepath.ToSlash(rel), Source: "local-dir",
				})
			}
			fmt.Fprintf(stdout, "%s@%s (local-dir) → %s\n", d.Name, d.Ref, d.DirDigest)
			continue
		}

		// local 来源走统一身份入口：ParseSlug 会拒绝 `local:` 命名空间（unknown host），
		// 让第一次 install 成功写进 lock 的条目在第二次 install 时自己读不回来。
		repo, perr := resolve.DepIdentity(d.Name, resolve.RefType(d.RefType))
		if perr != nil {
			return runErr(ctx, errOut, stderr, perr)
		}

		// content store 命中即直接落地 vendor：**不需要 mirror，也就不需要网络**。
		//
		// 这不是性能优化，而是承诺问题。locking.md 明确写着"配合 content store 或
		// vendor，环境无网络也能安装与构建"——若命中时仍然 fetch，无网络的 CI 会
		// 在**什么都没变**的情况下失败，而"什么都没变"正是 CI 最常见的场景。
		storeReady := false
		if d.SubPath != "" {
			storeReady = d.ModuleDigest != "" && env.Store.Has(d.ModuleDigest)
		} else {
			storeReady = env.Store.Has(d.ArchiveDigest)
		}
		if storeReady {
			fromStore++
			items = append(items, digestNodeFromLock(d, repo))
			if rep != nil {
				rep.Dependencies = append(rep.Dependencies, writeReportDepFromLock(d, "store"))
			}
			fmt.Fprintf(stdout, "%s@%s (%s) → %s\n", d.Name, d.Ref, d.RefType, d.Commit)
			if showDigest {
				label := "archiveDigest"
				if d.SubPath != "" {
					label = "moduleDigest"
				}
				fmt.Fprintf(stdout, "  %s: %s\n", label, d.ContentDigest())
			}
			continue
		}

		// 未命中：模块条目优先试 module cache（partial clone），失败再回退完整 mirror；
		// 根条目仍走 mirror。**按需取物**（v0.66，评估报告 P3）的哲学不变：
		// 已存在且已含 lock 的 commit 时不做任何 fetch。
		sourcePath := ""
		source := "fetched"
		if d.SubPath != "" {
			if ok, cerr := env.ModuleCache.HasCommit(ctx, repo, d.Commit); cerr != nil {
				return runErr(ctx, errOut, stderr, cerr)
			} else if ok {
				sourcePath = env.ModuleCache.PathFor(repo)
				source = "module-cache"
			} else if !offline {
				res, cerr := env.ModuleCache.Ensure(ctx, repo, moduleCacheRemoteURL(ctx, env, repo),
					env.Protocol, d.Commit, d.Ref, string(d.RefType))
				if cerr != nil {
					// 服务端不支持 filter / 网络失败都不阻断安装：回退完整 mirror。
					// 但必须说出来——否则“省流量”会 quietly 变成“没省”。
					fmt.Fprintf(stderr, "warning: module cache unavailable for %s; falling back to a full mirror: %v\n",
						d.Name, cerr)
				} else {
					sourcePath = res.Path
					source = "module-cache"
				}
			}
		}

		// local-git 的取数来源是清单声明的本地仓，不是 mirror：
		// 即使 content store 未命中也不能触发网络 fetch（ADR-052 离线契约）。
		if resolve.RefType(d.RefType) == resolve.RefTypeLocalGit && sourcePath == "" {
			lp, lerr := env.ResolveLocalDirPath(d.LocalRepo)
			if lerr != nil {
				return runErr(ctx, errOut, stderr, lerr)
			}
			sourcePath = lp
			source = "local-git"
		}

		if sourcePath == "" {
			mirrorPath := env.Mirror.PathFor(repo)
			present := false
			if git.IsBareMirror(mirrorPath) {
				if ok, cerr := git.CommitExists(ctx, env.GitOpts, mirrorPath, d.Commit); cerr == nil && ok {
					present = true
				}
			}
			if !present {
				var merr error
				mirrorPath, merr = ensure(ctx, repo)
				if merr != nil {
					return runErr(ctx, errOut, stderr, merr)
				}
			}
			sourcePath = mirrorPath
		}

		// lock 的 commit 必须在取数来源里可解析
		ok, cerr := git.CommitExists(ctx, env.GitOpts, sourcePath, d.Commit)
		if cerr != nil {
			return runErr(ctx, errOut, stderr, cerr)
		}
		if !ok {
			return runErr(ctx, errOut, stderr, errs.New(
				errs.CodeGitFetch,
				d.Name+": commit "+git.ShortSHA(d.Commit)+" from ngm.lock is not present in the local mirror or module cache",
				"the mirror/cache is incomplete or the lock points at a removed commit; "+
					"re-fetch (delete ~/.ngm/mirror/<host>/<org>/<repo>.git) or run `ngm update`"))
		}

		// Put 会重新计算 digest 并与 lock 比对，因此"lock 与内容不符"在这里被拒绝（exit 2）。
		//
		// v0.68 刻意**不**在这里传 Material：这里的 digest 是 lock 的**声明值**，
		// 而 Put 内部的重算**正是那条校验本身**（"这份内容真的是 lock 说的那个吗"）。
		// 复用上面的计算结果会把它变成同义反复——省下的 spawn 不值这个价。
		if d.SubPath != "" {
			if _, perr := env.Store.Put(ctx, env.GitOpts, sourcePath, vendor.Meta{
				Repo:            d.Name,
				Commit:          d.Commit,
				Digest:          d.ModuleDigest,
				SubPath:         d.SubPath,
				ManifestVersion: digest.ModuleManifestVersion,
			}); perr != nil {
				return runErr(ctx, errOut, stderr, perr)
			}
		} else if _, perr := env.Store.Put(ctx, env.GitOpts, sourcePath, vendor.Meta{
			Repo:    d.Name,
			Commit:  d.Commit,
			Digest:  d.ArchiveDigest,
			SubPath: d.SubPath,
		}); perr != nil {
			return runErr(ctx, errOut, stderr, perr)
		}

		items = append(items, digestNodeFromLock(d, repo))
		if rep != nil {
			rep.Dependencies = append(rep.Dependencies, writeReportDepFromLock(d, source))
		}
		fmt.Fprintf(stdout, "%s@%s (%s) → %s\n", d.Name, d.Ref, d.RefType, d.Commit)
		if showDigest {
			label := "archiveDigest"
			if d.SubPath != "" {
				label = "moduleDigest"
			}
			fmt.Fprintf(stdout, "  %s: %s\n", label, d.ContentDigest())
		}
	}

	// vendor 落地 + mappings（沿用 lock 的 digest，不重新解析）。
	//
	// previous 传本次读到的 lock：清理陈旧 vendor 目录的基线必须与"这次要落地的
	// 条目"同源，否则从 lock 安装时旧路径不会被识别为陈旧（P1-6）。
	if err := materializeVendor(ctx, env, pf, items, lf, stdout, stderr); err != nil {
		return runErr(ctx, errOut, stderr, err)
	}

	// 报告命中来源：用户需要一眼看出这次安装是不是完全离线的
	source := fmt.Sprintf("all %d served from the content store (no git access)", len(lf.Dependencies))
	if fromStore < len(lf.Dependencies) {
		source = fmt.Sprintf("%d from the content store, %d fetched",
			fromStore, len(lf.Dependencies)-fromStore)
	}
	if rep != nil {
		rep.FromStore = fromStore
	}
	fmt.Fprintf(stdout, "\ninstalled %d dependencies from %s (lock respected; %s); wrote %s\n",
		len(lf.Dependencies), env.LockPath(), source, mappings.FileName)
	return autoVerifyAfterLock(ctx, env, pf, pol, offline, rep, stdout, stderr, errOut)
}

// moduleCacheRemoteURL 返回 module cache 克隆/ fetch 应使用的远端地址。
//
// 优先复用**已有 mirror 的 origin URL**：那是本地读取的配置，不需要重新推导协议，
// 也不会把本地测试/CI 预置 mirror 当成网络地址。拿不到时返回空，由 ModuleCache
// 按 repo.CloneURL(protocol) 生成。
func moduleCacheRemoteURL(ctx context.Context, env *projectEnv, repo resolve.Canonical) string {
	mirrorPath := env.Mirror.PathFor(repo)
	if !git.IsBareMirror(mirrorPath) {
		return ""
	}
	url, err := git.MirrorRemoteURL(ctx, env.GitOpts, mirrorPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(url)
}

// printResolved 打印一条解析结果。
func printResolved(w io.Writer, n *resolve.Node, dg string, showDigest bool) {
	pathNote := ""
	if n.SubPath != "" {
		pathNote = "#" + n.SubPath
	}
	fmt.Fprintf(w, "%s%s@%s (%s) → %s\n", n.Name, pathNote, n.Ref, n.RefType, n.Commit)
	if showDigest {
		label := "archiveDigest"
		if n.SubPath != "" {
			label = "moduleDigest"
		}
		fmt.Fprintf(w, "  %s: %s\n", label, dg)
	}
}

// ---------- install / update 的 --json 报告（v0.66） ----------
//
// 评估报告 P3："install / update 两个写命令没有 --json（CI 最需要的恰好没有
// 机器可读输出）"。两个命令回答的是同一个问题——"这次运行把每个依赖
// 解析/落地成了什么"——因此共用同一形状，差别只在 `command`。

// writeReportVersion 是这份报告的 schema 版本（与 verify 的报告各自演进）。
const writeReportVersion = 1

// writeReport 是 `ngm install` / `ngm update` 的 --json 报告。
type writeReport struct {
	Version int    `json:"version"`
	Command string `json:"command"` // install | update
	Offline bool   `json:"offline"`
	// Dependencies 按 name + subPath 排序（与 lock 同一口径）——结果确定、可 diff。
	Dependencies []writeReportDep `json:"dependencies"`
	// Count 是报告的依赖条数。
	Count int `json:"count"`
	// FromStore 是**内容取自 content store**（该条未触网）的条数。
	// 它是"这次安装有多离线"的直接读数，与人类输出里那句同源。
	FromStore int `json:"fromStore"`
	// Verification 是 verifyOnLock 复检的结论（策略未开启时为 nil/省略）。
	//
	// 为什么要有它（v0.66）：install / update 在 verifyOnLock 下可能以漂移
	// （exit 1）结束，而人读那侧会给出行动行——v0.32~v0.53 立下的"每一条失败
	// 都要说得出下一步"契约在机器那侧此前没有落处（那时这两个命令还没有
	// `--json`）。字段与人读**同源**：`remediation` 就是渲染 `→` 行用的那句话。
	Verification *writeReportVerify `json:"verification,omitempty"`
}

// writeReportVerify 是 verifyOnLock 复检的机器可读形态。
type writeReportVerify struct {
	// ExitCode 是复检自己的退出码（0/1/2/4）——它也是进程的退出码。
	ExitCode int `json:"exitCode"`
	// Drifts 覆盖未通过（或未能完成）的依赖，一条一行。
	Drifts []writeReportDrift `json:"drifts,omitempty"`
}

// writeReportDrift 是复检里一条未通过的依赖。
type writeReportDrift struct {
	Name        string `json:"name"`
	DriftKind   string `json:"driftKind,omitempty"`
	Remediation string `json:"remediation,omitempty"`
	Err         string `json:"error,omitempty"`
}

// writeReportDep 是报告里的一条依赖。
type writeReportDep struct {
	Name          string `json:"name"`
	Ref           string `json:"ref"`
	RefType       string `json:"refType"`
	SubPath       string `json:"subPath,omitempty"`
	Commit        string `json:"commit"`
	ArchiveDigest string `json:"archiveDigest"`
	ModuleDigest  string `json:"moduleDigest,omitempty"`
	SubtreeOid    string `json:"subtreeOid,omitempty"`
	Version       string `json:"version,omitempty"`
	VendorPath    string `json:"vendorPath"`
	// Source 是这一条内容的来源：
	//
	//	resolved  install 的 fresh 路径 / update：本次重新解析
	//	store     content store 命中（未触网）
	//	fetched   从 mirror 取（install 的 lock 路径）
	Source string `json:"source"`
}

// writeReportDepFromLock 从 lock 条目构造报告行（install 的 lock 路径）。
func writeReportDepFromLock(d *lock.Dependency, source string) writeReportDep {
	return writeReportDep{
		Name: d.Name, Ref: d.Ref, RefType: d.RefType, SubPath: d.SubPath,
		Commit: d.Commit, ArchiveDigest: d.ArchiveDigest,
		ModuleDigest: d.ModuleDigest, SubtreeOid: d.SubtreeOid, Version: d.Version,
		VendorPath: d.VendorPath, Source: source,
	}
}

// Marshal 返回确定格式的 --json 字节流（与其余报告同一纪律）。
func (r *writeReport) Marshal() ([]byte, error) {
	out := *r
	if out.Dependencies == nil {
		out.Dependencies = []writeReportDep{}
	}
	sort.SliceStable(out.Dependencies, func(i, j int) bool {
		if out.Dependencies[i].Name != out.Dependencies[j].Name {
			return out.Dependencies[i].Name < out.Dependencies[j].Name
		}
		return out.Dependencies[i].SubPath < out.Dependencies[j].SubPath
	})
	data, err := json.MarshalIndent(&out, "", "  ")
	if err != nil {
		// 编码固定结构不该失败；真失败说明进程状态异常。
		return nil, errs.Wrap(errs.CodeConfigInvalid, "marshal install report",
			"re-run the command; if it persists, report it together with the output above", err)
	}
	return append(data, '\n'), nil
}

// jsonErrorSink 记录"错误信封已经写过 stdout"。
// 审计 A-01：--json 中途失败时若继续写 writeReport，stdout 会出现两份 JSON；
// 用写入标记而不是退出码判断（verifyOnLock 的漂移 exit 1 仍要写报告）。
type jsonErrorSink struct {
	w     io.Writer
	wrote bool
}

func (s *jsonErrorSink) Write(p []byte) (int, error) {
	s.wrote = true
	return s.w.Write(p)
}

// emitWriteReport 在 --json 时把报告写到 stdout 并保留原有退出码。
//
// 退出码不变（v0.16 第②条规矩）：报告是**附加**的通道，不参与判定。
// 人读文本此时已全部导向 stderr（见 runInstall / runUpdate）。
// 若 envelope 已经写过错误信封，则不再写报告，保证 stdout 恰好一份 JSON。
func emitWriteReport(ctx context.Context, stdout, stderr io.Writer, rep *writeReport, code int, jsonOut bool, envelope *jsonErrorSink) int {
	if !jsonOut || (envelope != nil && envelope.wrote) {
		return code
	}
	rep.Count = len(rep.Dependencies)
	data, merr := rep.Marshal()
	if merr != nil {
		return runErr(ctx, stdout, stderr, merr)
	}
	if _, werr := stdout.Write(data); werr != nil {
		fmt.Fprintf(stderr, "write report: %v\n", werr)
		return errs.CodeInternal.ExitCode()
	}
	return code
}
