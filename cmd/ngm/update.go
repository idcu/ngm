package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/idcu/ngm/internal/config"
	"github.com/idcu/ngm/internal/core/digest"
	"github.com/idcu/ngm/internal/core/errs"
	"github.com/idcu/ngm/internal/core/localfs"
	"github.com/idcu/ngm/internal/core/lock"
	"github.com/idcu/ngm/internal/core/resolve"
	"github.com/idcu/ngm/internal/core/vendor"
	"github.com/idcu/ngm/internal/mappings"
)

const updateUsage = `ngm update — re-resolve dependency refs to commits

USAGE:
  ngm update [<dep>] [--all] [--dir=<dir>] [--offline] [--allow-fresh] [--digest] [--store] [--json]

ARGS:
  <dep>       dependency slug (e.g. github:org/repo); repeatable

FLAGS:
  --all         update every dependency in ngm.json
  --dir         project directory containing ngm.json (default: .)
  --offline     never touch the network; require a warm local mirror (exit 4 if missing)
  --allow-fresh skip minimumReleaseAge for this update (ADR-053; P1D when the
                project has an explicit supplyChain section). Whitelists still apply.
  --digest      also compute and print the archiveDigest (ADR-008)
  --store     report content-store status (implies --digest);
              the store is always populated by update regardless of this flag
  --json      write a machine-readable report to stdout (CI should use this);
              progress text and warnings then go to stderr

NOTES:
  minimumReleaseAge is P1D for configured projects (ADR-053); the policy-layer
  global default does not gate unconfigured projects until the CLI switch lands.
  This is the *re-resolving* writer: it rewrites ngm.lock and materializes the
  vendor tree (install follows the lock and never re-resolves). A root declaration
  wins over a transitive one; the settlement is printed. Dependencies declare
  postinstall hooks that run in a Deno sandbox (see ngm install).

EXIT CODES:
  0  updated: the lock was rewritten and the vendor tree is in place
  1  verifyOnLock is on and the post-update re-check found drift or a policy failure
  2  integrity: a postinstall hook failed or timed out, or the vendored bytes did not verify
     (unlike install, update **rebuilds** the lock and the vendor tree rather than
     checking what is already there -- so tampering with either one is simply
     overwritten. Reaching this code without a hook failure needs verifyOnLock,
     whose post-update re-check is what can still fail. Measured in v0.23:
     a tampered archiveDigest and a tampered vendored file each exited 0.)
  3  configuration, policy or lock error (nothing selected, a definition that does not
     parse, or a policy that rejects the graph)
  4  Git or network failure (including --offline with a cold mirror);
     another ngm install held this project's lock past the wait limit
  5  a dependency declares a postinstall hook and Deno is missing or unusable
`

// runUpdate 处理 `ngm update [<dep>|--all]`。
//
// 流程：
//  1. 读取 ngm.json 的依赖声明
//  2. 选定目标（显式 <dep> 列表或 --all）
//  3. 确保 mirror 就绪（非 --offline 时允许 clone/fetch；--offline 时要求已存在）
//  4. 对每个目标执行 refType → commit 解析
//  5. 输出解析结果（M3 起会同时写入 ngm.lock）
func runUpdate(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("update", stderr)
	all := fs.Bool("all", false, "update every dependency")
	dirFlag := fs.String("dir", ".", "project directory")
	offline := fs.Bool("offline", false, "never touch the network")
	allowFresh := fs.Bool("allow-fresh", false, "skip the minimumReleaseAge gate for this update (ADR-050)")
	digestFlag := fs.Bool("digest", false, "also compute and print archiveDigest")
	// v0.136：Store.Put 在下面无条件执行；这个 flag 只控制是否**报告** store 状态。
	// 此前 help 写 "populate the content store" 会让用户误以为能跳过落盘。
	storeFlag := fs.Bool("store", false, "report content-store status (implies --digest)")
	jsonOut := fs.Bool("json", false, "machine-readable report")

	c := newCmdContext(ctx, args, stdout, stderr, fs)
	c.usage(updateUsage)
	if !c.parse([]flagSpec{
		{Name: "all", Bool: true}, {Name: "dir"}, {Name: "offline", Bool: true},
		{Name: "allow-fresh", Bool: true},
		{Name: "digest", Bool: true}, {Name: "store", Bool: true},
		{Name: "json", Bool: true},
	}, jsonOut) {
		return 3
	}
	ctx = c.ctx
	if !*all && fs.NArg() == 0 {
		return c.rejectExtraArgs(updateUsage, "update needs at least one dependency (or --all)")
	}
	if *all && fs.NArg() > 0 {
		return runErr(ctx, stdout, stderr, errs.New(
			errs.CodeConfigInvalid,
			"--all cannot be combined with explicit dependency names",
			"pass either `--all` or a list of dependency slugs"))
	}

	// 1) 运行环境 + 项目声明
	env, envCode := c.env(*dirFlag)
	if envCode != 0 {
		return envCode
	}
	// 与 install 共用同一把项目锁（同一个函数、同一条路径）：两个命令都会写
	// ngm.lock / ngm.mappings.json / ngm.vendor，各用各的锁等于没锁。
	plock, plerr := acquireProjectLock(env, stderr)
	if plerr != nil {
		return runErr(ctx, stdout, stderr, plerr)
	}
	defer func() { _ = plock.Release() }()
	pf, err := env.ReadManifest()
	if err != nil {
		return runErr(ctx, stdout, stderr, err)
	}
	// 旧 lock 用于清理本次重建后不再需要的 vendor 目录。读失败不阻断 update：
	// update 的职责就是从声明重建 lock，它必须能修复一份坏掉的旧 lock；
	// 只是这次没有可安全清理的旧 vendor 路径。
	previous, lerr := lock.Read(env.LockPath())
	if lerr != nil {
		fmt.Fprintf(stderr, "warning: ignoring unreadable ngm.lock for vendor cleanup: %v\n", lerr)
		previous = nil
	}

	// --json 时人类文本改走 stderr（与 install 同一约定），stdout 只留一份 JSON。
	humanOut := stdout
	if *jsonOut {
		humanOut = stderr
	}
	rep := &writeReport{Version: writeReportVersion, Command: "update", Offline: *offline}
	envelope := &jsonErrorSink{w: stdout}

	// 2) 选定目标（用于**输出过滤**；解析总是覆盖完整图）
	selected, err := selectTargets(pf, fs.Args(), *all)
	if err != nil {
		return runErr(ctx, stdout, stderr, err)
	}
	selectedKeys := make(map[string]bool, len(selected))
	for _, d := range selected {
		selectedKeys[resolve.DepSpec{Name: d.Name, SubPath: d.Path}.Key()] = true
	}

	// 3) 完整图解析。
	//
	// 为什么 update 也解析整张图：lock 必须与 ngm.json 的**声明闭包**一致。
	// 若只刷新被点名的条目，`ngm remove` 留下的孤儿会永远留在 lock 里。
	// update 的语义就是"重新计算锁定"，因此它以图结果**重建** lock。
	opts := env.GraphOptions()
	if *offline {
		opts.EnsureMirror = offlineEnsureMirror(env)
	}
	// 供应链策略在解析阶段生效（ADR-009）。它与 --offline 无关：
	// 策略判定是纯本地的，不该因为断网就被跳过——那会让离线成为绕过策略的通道。
	pol, perr := projectPolicy(pf)
	if perr != nil {
		return runErr(ctx, stdout, stderr, perr)
	}
	// ADR-050：--allow-fresh 只对本次解析跳过晾晒期；用副本改，白名单等其他门禁不变。
	if *allowFresh {
		pol = pol.WithoutMinimumAge()
		fmt.Fprintln(stderr, "warning: --allow-fresh skips the minimumReleaseAge gate for this update")
	}
	opts.CheckRepo = pol.CheckRepo
	g, rerr := resolve.ResolveGraph(ctx, patchedSpecs(pf), opts)
	if rerr != nil {
		return runErr(ctx, stdout, stderr, rerr)
	}
	// 晾晒期只能在解析**之后**判定：时间源是 commit 的 committer date
	if err := checkReleaseAges(ctx, env, g, pol); err != nil {
		return runErr(ctx, stdout, stderr, err)
	}
	// ADR-053：写新 lock 之前，用旧 lock 的锚点强度挡住"commit/tag 退到 branch/tag"。
	if err := checkTrustNoDowngrade(pol, previous, g); err != nil {
		return runErr(ctx, stdout, stderr, err)
	}
	for _, w := range g.Warnings {
		fmt.Fprintf(stderr, "warning: %s\n", w)
	}

	if len(g.Nodes) == 0 {
		// 空依赖也要走一次 vendor 清理与 mappings 生成：否则 remove 之后
		// 旧的 ngm.vendor 与 ngm.mappings.json 会原样留下（P1 回归）。
		if merr := materializeVendor(ctx, env, pf, nil, previous, humanOut, stderr); merr != nil {
			return runErr(ctx, stdout, stderr, merr)
		}
		lf := lock.NewFile()
		if werr := writeLockChecked(env, lf); werr != nil {
			return runErr(ctx, stdout, stderr, werr)
		}
		fmt.Fprintf(humanOut, "no dependencies to update; wrote empty %s\n", env.LockPath())
		return emitWriteReport(ctx, stdout, stderr, rep, 0, *jsonOut, envelope)
	}

	// 4) 计算 digest、落地 content store、重建 lock
	lf := lock.NewFile()
	now := time.Now()
	printed := 0
	items := make([]digestNode, 0, len(g.Nodes))
	materials := newMaterialCache()
	proofs, pferr := buildModuleProofs(ctx, env, g.Nodes)
	if pferr != nil {
		return runErr(ctx, stdout, stderr, pferr)
	}

	for _, n := range g.Nodes {
		// local-dir 来源：重算 dirDigest、直接复制目录到 vendor/local/<name>（ADR-052）。
		if n.RefType == resolve.RefTypeLocalDir {
			name, nerr := localfs.RelName(n.Name)
			if nerr != nil {
				return runErr(ctx, stdout, stderr, errs.Wrap(errs.CodeConfigInvalid, nerr.Error(), "use local:<name> where <name> is a single safe path segment", nil))
			}
			rel := filepath.Join("local", name)
			dst := filepath.Join(env.VendorRoot(pf), rel)
			if err := os.RemoveAll(dst); err != nil {
				return runErr(ctx, stdout, stderr, err)
			}
			if err := localfs.Materialize(n.LocalRoot, dst, linkModeOf(pf)); err != nil {
				return runErr(ctx, stdout, stderr, err)
			}
			lf.Dependencies = append(lf.Dependencies, lock.Dependency{
				Name: n.Name, Ref: n.Ref, RefType: string(n.RefType),
				DirDigest: n.Commit, SourcePath: n.SourcePath,
				ResolvedAt: lock.FormatResolvedAt(now), VendorPath: filepath.ToSlash(rel),
				RequiredBy: n.RequiredBy,
			})
			stampPatch(pf, lf, n.Name, n.Ref)
			if rep != nil {
				rep.Dependencies = append(rep.Dependencies, writeReportDep{
					Name: n.Name, Ref: n.Ref, RefType: string(n.RefType),
					ArchiveDigest: n.Commit, VendorPath: filepath.ToSlash(rel), Source: "local-dir",
				})
			}
			fmt.Fprintf(humanOut, "%s@%s (local-dir) → %s\n", n.Name, n.Ref, n.Commit)
			continue
		}

		proof := proofs[n.Key]
		var archiveDigest string
		var putRes vendor.PutResult

		if n.SubPath == "" {
			// 根 scope：整仓 material + archive store。
			material, derr := materials.get(ctx, env.GitOpts, n.MirrorPath, n.Commit)
			if derr != nil {
				return runErr(ctx, stdout, stderr, derr)
			}
			archiveDigest = material.Digest
			var perr error
			putRes, perr = env.Store.Put(ctx, env.GitOpts, n.MirrorPath, vendor.Meta{
				Repo:     n.Name,
				Commit:   n.Commit,
				Digest:   archiveDigest,
				Material: material,
			})
			if perr != nil {
				return runErr(ctx, stdout, stderr, perr)
			}
		} else {
			// 模块 scope：只写模块 content store。
			if proof.Material == nil {
				return runErr(ctx, stdout, stderr, errs.New(
					errs.CodeConfigInvalid,
					n.Key+": module proof material is missing",
					"this is an internal inconsistency; re-run `ngm update`"))
			}
			var perr error
			putRes, perr = env.Store.Put(ctx, env.GitOpts, n.MirrorPath, vendor.Meta{
				Repo:            n.Name,
				Commit:          n.Commit,
				Digest:          proof.Digest,
				SubPath:         n.SubPath,
				ManifestVersion: digest.ModuleManifestVersion,
				Material:        proof.Material,
			})
			if perr != nil {
				return runErr(ctx, stdout, stderr, perr)
			}
		}

		vendorPath := n.Repo.MirrorRelPath()
		var sourcePath, localRepo string
		if n.RefType == resolve.RefTypeLocalGit {
			vendorPath = "local/" + strings.TrimPrefix(n.Name, "local:")
			sourcePath = n.SourcePath
			localRepo = n.LocalRepo
		}
		items = append(items, digestNodeFromResolved(n, archiveDigest, proof.Digest))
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
			// v0.73（ADR-028）：同 installFresh——直接边写进 lock（序列化时归一）。
			RequiredBy: n.RequiredBy,
		})
		stampPatch(pf, lf, n.Name, n.Ref)
		contentDigest := archiveDigest
		if n.SubPath != "" {
			contentDigest = proof.Digest
		}

		// 报告覆盖**整张图**（与 lock 同一范围），而不只是被选中的条目——
		// 与人类输出刻意不同：人读聚焦"你让我更新的那几个"，机器读要完整状态。
		source := "resolved"
		if putRes.AlreadyPresent {
			source = "store"
			rep.FromStore++
		}
		rep.Dependencies = append(rep.Dependencies, writeReportDep{
			Name: n.Name, Ref: n.Ref, RefType: string(n.RefType), SubPath: n.SubPath,
			Commit: n.Commit, ArchiveDigest: archiveDigest,
			ModuleDigest: proof.Digest, SubtreeOid: proof.SubtreeOid, Version: proof.Version,
			VendorPath: n.Repo.MirrorRelPath(), Source: source,
		})

		// 输出只聚焦选中项（--all 时即全部）
		if !*all && !selectedKeys[n.Key] {
			continue
		}
		printed++
		printResolved(humanOut, n, contentDigest, *digestFlag || *storeFlag)
		if *storeFlag {
			status := "stored"
			if putRes.AlreadyPresent {
				status = "already present"
			}
			fmt.Fprintf(humanOut, "  content store: %s (%s)\n", putRes.Path, status)
		}
	}

	// 5) 被根声明覆盖的传递声明：必须在**整张图展开完成后**才能完整输出
	// （IgnoredRefs 是在展开过程中逐步填充的）
	for _, n := range g.Nodes {
		for _, ig := range n.IgnoredRefs {
			fmt.Fprintf(stderr, "note: %s\n", ig)
		}
	}

	// vendor 落地 + mappings
	if merr := materializeVendor(ctx, env, pf, items, previous, humanOut, stderr); merr != nil {
		return runErr(ctx, stdout, stderr, merr)
	}

	lf.Sort()
	if werr := writeLockChecked(env, lf); werr != nil {
		return runErr(ctx, stdout, stderr, werr)
	}

	fmt.Fprintf(humanOut, "\nupdated %d dependency(ies); wrote %s and %s\n",
		printed, env.LockPath(), mappings.FileName)
	// 注：本命令曾有一个 `--concurrency` flag，其值被 `_ = maxConc` 原样丢弃
	// （实际并发恒为 resolve.DefaultConcurrency）。v0.5 移除了它——一个接受参数却
	// 不影响任何行为的 flag 比没有更糟：用户会以为自己调过。需要时按真实需求重新引入。
	code := autoVerifyAfterLock(ctx, env, pf, pol, *offline, rep, humanOut, stderr, envelope)
	return emitWriteReport(ctx, stdout, stderr, rep, code, *jsonOut, envelope)
}

// offlineEnsureMirror 返回一个"只在 mirror 已存在时才可用"的 EnsureMirror 实现。
//
// `--offline` 的契约是"禁止一切网络访问"：mirror 缺失时立即失败（exit 4），
// 而不是退化为 clone。
func offlineEnsureMirror(env *projectEnv) func(context.Context, resolve.Canonical) (string, error) {
	return func(_ context.Context, repo resolve.Canonical) (string, error) {
		if !env.Mirror.Exists(repo) {
			return "", errs.New(
				errs.CodeGitFetch,
				fmt.Sprintf("--offline: no local mirror for %s", repo.Slug()),
				"run once without --offline to populate the mirror, or use `ngm install`")
		}
		return env.Mirror.PathFor(repo), nil
	}
}

// selectTargets 依据参数选定要更新的依赖。
//
// 匹配逻辑：显式 <dep> 参数先按 `slug` / `slug#path=<sub>` 解析，再按归一化后的
// 仓库地址比较（name 大小写与 host 折叠不敏感）。只给仓库名且它对应多个子路径时，
// **不静默全选**：列出候选并报歧义，让调用方给出完整目标。
func selectTargets(pf *config.ProjectFile, names []string, all bool) ([]config.Dependency, error) {
	if all {
		out := make([]config.Dependency, len(pf.Dependencies))
		copy(out, pf.Dependencies)
		return out, nil
	}

	var out []config.Dependency
	for _, name := range names {
		target, err := resolve.ParseTarget(name)
		if err != nil {
			return nil, err
		}

		var matches []config.Dependency
		for _, dep := range pf.Dependencies {
			got, perr := resolve.ParseSlug(dep.Name)
			if perr != nil {
				continue
			}
			if !got.Equal(target.Repo) {
				continue
			}
			if target.HasPath && dep.Path != target.SubPath {
				continue
			}
			matches = append(matches, dep)
		}

		switch {
		case len(matches) == 0:
			return nil, errs.New(
				errs.CodeConfigInvalid,
				fmt.Sprintf("dependency %q is not declared in ngm.json", name),
				"run `ngm add` first, or use `ngm update --all`")
		case len(matches) > 1 && !target.HasPath:
			keys := make([]string, 0, len(matches))
			for _, dep := range matches {
				keys = append(keys, resolve.DepSpec{Name: dep.Name, SubPath: dep.Path}.Key())
			}
			return nil, errs.New(
				errs.CodeConfigInvalid,
				fmt.Sprintf("%s is ambiguous: %v", name, keys),
				fmt.Sprintf("pass the full target, e.g. %q", target.Repo.Slug()+"#path="+matches[0].Path))
		default:
			out = append(out, matches...)
		}
	}
	return out, nil
}
