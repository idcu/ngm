package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/idcu/ngm/internal/adapter"
	"github.com/idcu/ngm/internal/config"
	"github.com/idcu/ngm/internal/core/errs"
	"github.com/idcu/ngm/internal/core/git"
	"github.com/idcu/ngm/internal/core/lock"
	"github.com/idcu/ngm/internal/core/resolve"
	"github.com/idcu/ngm/internal/core/vendor"
	"github.com/idcu/ngm/internal/core/verify"
	"github.com/idcu/ngm/internal/receipt"
	"github.com/idcu/ngm/internal/version"
)

// `--format` 的取值。放成常量而不是散在字符串里：
// 校验、渲染分支与帮助文本读同一份，三者不会各自漂移。
const (
	reportFormatSARIF  = "sarif"
	reportFormatGitHub = "github"
)

const verifyUsage = `ngm verify — check ref drift and replay the content digest

USAGE:
  ngm verify [<dep>...] [--dir=<dir>] [--offline] [--content | --level=structure|content]
             [--strict] [--allow-drift] [--json] [--receipt]
             [--format=sarif|github] [--sandbox] [--signatures] [--require-signed]

ARGS:
  <dep>   verify only these dependency slugs (default: everything in ngm.lock)

FLAGS:
  --dir          project directory containing ngm.json/ngm.lock (default: .)
  --offline      never touch the network; compare against the local mirror snapshot.
                 Results are marked stale, and a cold mirror fails with exit 4.
  --content      verify bytes, not just structure: replay archiveDigest/moduleDigest
                 from the installed content tree, hash every vendor file and compare
                 it with the content store, and report path + expected/actual hash
                 for the first mismatches. Fully local; no network.
                 Cost scales with the number of files (one read per file on both
                 sides). Use it for release gates / post-restore audits; keep the
                 default (structure) for per-push CI.
  --level        explicit spelling of the same switch:
                   structure  paths + symlink targets + sizes (default; no byte reads)
                   content    same as --content
                 --content and --level=content are aliases; do not give
                 --content together with --level=structure.
  --deep         deprecated alias for --content (kept for existing scripts)
  --strict       treat expected updates as failures, and a dependency whose
                 landing could not be compared as incomplete (exit 4)
  --allow-drift  do not fail on unexpected drift (critical still returns 2)
  --json         write a machine-readable report to stdout (CI should use this)
  --format       render the report for another consumer (stdout), instead of the
                 human text and instead of ngm's own --json schema:
                   sarif   SARIF 2.1.0 - upload with github/codeql-action/upload-sarif
                           or open in any SARIF viewer. No region/line is emitted:
                           ngm does not know line numbers, and a fake "line: 1" would
                           pin every annotation to the first line of the file.
                   github  GitHub Actions workflow commands - one error/notice
                           annotation per failing check. Needs no extra permission.
                 Mutually exclusive with --json (same channel, two spellings).
                 If the run produced no report at all (bad lock, missing config),
                 stdout stays empty and the error goes to stderr as usual.
  --sandbox      additionally run each dependency's own verify.js inside a Deno
                 sandbox, with no network, no run, no env and read access limited
                 to that dependency's own vendor subtree.
                 It only ever adds: a script that fails returns 2, a script that
                 passes changes nothing ngm concluded (ADR-012)
  --signatures   report each dependency's Git signature status: the commit, or the
                 tag when the commit is unsigned (most projects sign tags, not every
                 commit). Verdicts come from **your own** Git key configuration
                 (GPG keyring / gpg.ssh.allowedSignersFile) - ngm manages no keys.
                 An unsigned dependency is a fact, not a failure; this is a report.
  --require-signed
                 make it a gate: anything unsigned, unverifiable with your keys, or
                 with a broken signature returns 2. Implies --signatures.
  --receipt      read-only replay of ngm.build.json: recompute the artifact digest
                 and check the recorded engine tool. It NEVER re-runs the build,
                 never starts an engine and never writes a file. Artifact mismatch
                 exits 2; a missing/changed engine tool exits 5; when both happen
                 the integrity failure wins (ADR-039). Incompatible with dependency
                 arguments and with --format/sandbox/signature layers.

CHECK LEVELS (architecture/observability.md):
  ref      re-resolve refType and compare with the commit pinned in ngm.lock
  digest   rebuild the manifest from the local mirror at that commit and replay
           archiveDigest (root) or moduleDigest (subPath); fully local, works offline
  landing  content store metadata + vendor tree structure; --content/--level=content
           adds digest replay + per-file byte hashes
  signature
           Git signature of the pinned commit (or of the tag it came from). Reported
           only with --signatures; a gate only with --require-signed. Fully local.

EXIT CODES:
  0  everything matches (or only expected updates, unless --strict)
  1  unexpected drift: a tag was moved, or a branch history was rewritten
  2  integrity failure: digest replay mismatch, tampered bytes, a dependency's own
     verify.js failing / timing out under --sandbox, or --require-signed given and
     some dependency is not signed by a key you trust
  3  configuration or lock error (including a permission denial)
  4  Git or network failure (including --offline with a cold mirror), a dependency
     whose landing could not be compared, or --strict with such a dependency
  5  --sandbox was requested, some dependency provides verify.js, and Deno is
     missing or too old — ngm does not run such a script outside a sandbox
	6  internal failure: the conclusion was reached but could not be delivered (writing stdout, encoding JSON, reading stdin), or ngm panicked

driftKind in --json: expected | unexpected | critical
`

// runVerify 处理 `ngm verify`。
//
// 与 install/update 的分工（architecture/locking.md §更新策略）：
//
//	install  尊重 lock：让内容落地
//	update   重新解析 ref：改写 lock
//	verify   只检查、绝不改写：报告 ref 漂移与 digest 是否可重放
func runVerify(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("verify", stderr)
	dirFlag := fs.String("dir", ".", "project directory")
	offline := fs.Bool("offline", false, "never touch the network")
	content := fs.Bool("content", false, "verify bytes: replay the digest and hash every vendor file")
	level := fs.String("level", "", "verification level: structure or content")
	deep := fs.Bool("deep", false, "deprecated alias for --content")
	strict := fs.Bool("strict", false, "treat expected updates as failures")
	allowDrift := fs.Bool("allow-drift", false, "do not fail on unexpected drift")
	jsonOut := fs.Bool("json", false, "machine-readable report")
	format := fs.String("format", "", "render the report for another consumer: sarif or github")
	sandbox := fs.Bool("sandbox", false, "run dependency self-check scripts in a Deno sandbox")
	signatures := fs.Bool("signatures", false, "report each dependency's Git signature status")
	requireSigned := fs.Bool("require-signed", false,
		"fail (exit 2) unless every dependency's commit or tag is signed by a key you trust")
	receiptFlag := fs.Bool("receipt", false, "replay ngm.build.json against the on-disk artifact (read-only)")

	c := newCmdContext(ctx, args, stdout, stderr, fs)
	c.usage(verifyUsage)
	if !c.parse([]flagSpec{
		{Name: "dir"},
		{Name: "offline", Bool: true},
		{Name: "content", Bool: true},
		{Name: "level"},
		{Name: "deep", Bool: true},
		{Name: "strict", Bool: true},
		{Name: "allow-drift", Bool: true},
		{Name: "json", Bool: true},
		{Name: "format"},
		{Name: "sandbox", Bool: true},
		{Name: "signatures", Bool: true},
		{Name: "require-signed", Bool: true},
		{Name: "receipt", Bool: true},
	}, nil) {
		// v0.54：解析失败发生在「命令还不知道 --json」之前——从**原始参数**里问一次。
		return 3
	}
	// v0.136：把 `--json` 标记**提前到校验之前**——下面 `--format` / `--level` 的
	// 失败也走 runErr(ctx)，若此刻 ctx 尚未标记，用户提了 --json 却拿不到信封
	// （与 root.go 的 jsonAskedEarly「值写坏也算提出」自相矛盾）。
	ctx = c.markJSON(*jsonOut)
	// `--format` 的两条校验都必须在**任何工作之前**完成：
	//
	//  1. 显式空值（`--format=` / `--format ""`）必须被拒绝。Go 的 flag 把它解析成
	//     空串，而空串与"没给这个 flag"在后续代码里无法区分——那正是 v0.41 那个
	//     "静默把空值当成默认值"的缺陷形状，只不过这次的默认值恰好是"不渲染"。
	//  2. `--json` 与 `--format` 是**同一条通道的两种写法**，同时给出说明调用方
	//     自己也不知道要什么；猜一个比报错更糟。
	formatSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "format" {
			formatSet = true
		}
	})
	if formatSet && strings.TrimSpace(*format) == "" {
		return runErr(ctx, stdout, stderr, errs.New(errs.CodeConfigInvalid,
			"`--format` was given an empty value",
			"use --format=sarif (Code Scanning) or --format=github (PR annotations)"))
	}
	switch *format {
	case "", reportFormatSARIF, reportFormatGitHub:
	default:
		return runErr(ctx, stdout, stderr, errs.New(errs.CodeConfigInvalid,
			"unknown --format "+strconv.Quote(*format),
			"supported: sarif, github (omit the flag for the human report)"))
	}
	if *jsonOut && *format != "" {
		return runErr(ctx, stdout, stderr, errs.New(errs.CodeConfigInvalid,
			"--json and --format are two spellings of the same channel",
			"keep one: --json for ngm's own schema, --format=sarif|github for a consumer's"))
	}

	// --content / --level 是**同一个开关**的两种写法（决策：不搞两套开关）。
	// 默认 structure 保持既有 CI 的成本契约；--deep 作为旧写法继续工作。
	levelSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "level" {
			levelSet = true
		}
	})
	if levelSet && strings.TrimSpace(*level) == "" {
		return runErr(ctx, stdout, stderr, errs.New(errs.CodeConfigInvalid,
			"`--level` was given an empty value",
			"use --level=structure or --level=content"))
	}
	effectiveLevel := "structure"
	if *content || *deep {
		effectiveLevel = "content"
	}
	switch {
	case *level == "":
		// 保持 effectiveLevel
	case *level == "structure", *level == "content":
		if (*content || *deep) && *level == "structure" {
			return runErr(ctx, stdout, stderr, errs.New(errs.CodeConfigInvalid,
				"--content/--deep and --level=structure ask for different levels",
				"keep one: --level=content (or --content) for byte checks, --level=structure for the default"))
		}
		effectiveLevel = *level
	default:
		return runErr(ctx, stdout, stderr, errs.New(errs.CodeConfigInvalid,
			"unknown --level "+strconv.Quote(*level),
			"supported: structure, content"))
	}

	// --receipt 是一条只读的旁车复验通道：它不读 lock、不重跑构建、不启动引擎、
	// 不创建文件。因此必须在常规 verify 的所有工作之前短路返回。
	if *receiptFlag {
		if fs.NArg() > 0 {
			return c.rejectExtraArgs(verifyUsage, "verify --receipt takes no dependency arguments")
		}
		if *format != "" || *sandbox || *signatures || *requireSigned {
			return c.fail(errs.New(errs.CodeConfigInvalid,
				"--receipt cannot be combined with --format/--sandbox/--signatures/--require-signed",
				"run `ngm verify --receipt [--json]` on its own"))
		}
		return runReceiptVerify(c, *dirFlag, stdout, stderr)
	}

	env, envCode := c.env(*dirFlag)
	if envCode != 0 {
		return envCode
	}
	pf, err := env.ReadManifest()
	if err != nil {
		return runErr(ctx, stdout, stderr, err)
	}

	lf, err := lock.Read(env.LockPath())
	if err != nil {
		return runErr(ctx, stdout, stderr, err)
	}
	if lf == nil {
		return runErr(ctx, stdout, stderr, errs.New(
			errs.CodeConfigInvalid,
			"no ngm.lock found at "+env.LockPath(),
			"run `ngm install` to resolve dependencies and create the lock"))
	}

	var filterNotes []string
	if names := fs.Args(); len(names) > 0 {
		filtered, dropped, ferr := filterLock(lf, names)
		if ferr != nil {
			return runErr(ctx, stdout, stderr, ferr)
		}
		lf = filtered
		if dropped > 0 {
			filterNotes = append(filterNotes, fmt.Sprintf(
				"requiredBy was trimmed to the selected subset: %d edge(s) "+
					"point outside this verify set and were removed", dropped))
		}
	}

	opts := verify.Options{
		Offline:         *offline,
		Deep:            effectiveLevel == "content",
		Strict:          *strict,
		AllowDrift:      *allowDrift,
		MirrorRoot:      env.Layout.MirrorRoot(),
		ModuleCacheRoot: env.Layout.ModuleCacheRoot(),
		ContentRoot:     env.Layout.ContentRoot(),
		VendorRoot:      env.VendorRoot(pf),
		GitOpts:         env.GitOpts,
		Protocol:        env.Protocol,
		// --offline 的"绝不触网"承诺在这里落地：换成一个只认既有 mirror 的实现。
		EnsureMirror:     env.EnsureMirror,
		ProjectRoot:      env.ProjectDir,
		ResolveLocalDir:  env.ResolveLocalDir,
		ResolveLocalRepo: env.ResolveLocalRepo,
	}
	if *offline {
		opts.EnsureMirror = offlineEnsureMirror(env)
	} else {
		// 在线：ref 问远端（一次 ls-remote，不传对象），对象按需才取（ADR-010）
		opts.ResolveRemoteRef = env.RemoteRefResolver()
	}

	rep, verr := verify.Run(ctx, lf, opts)
	if verr != nil {
		return runErr(ctx, stdout, stderr, verr)
	}
	rep.Notes = append(rep.Notes, filterNotes...)

	// 三种渲染共享同一份判定（`rep` 与 `rep.Summary.ExitCode`），差别只在字节上。
	// 这也是"判定与渲染分离"的可测形态：三个出口的退出码必然相同。
	machine := *jsonOut || *format != ""
	switch *format {
	case reportFormatSARIF:
		data, rerr := verify.RenderSARIF(&rep, version.Version)
		if rerr != nil {
			return runErr(ctx, stdout, stderr, errs.Wrap(errs.CodeInternal,
				"encode SARIF", "this is an internal error; report it", rerr))
		}
		if _, werr := stdout.Write(data); werr != nil {
			fmt.Fprintf(stderr, "write report: %v\n", werr)
			return errs.CodeInternal.ExitCode()
		}
		return finishVerify(ctx, env, pf, lf,
			rep.Summary.ExitCode, *sandbox, *signatures, *requireSigned, machine, stdout, stderr, nil)
	case reportFormatGitHub:
		if _, werr := io.WriteString(stdout, verify.RenderGitHub(&rep)); werr != nil {
			fmt.Fprintf(stderr, "write report: %v\n", werr)
			return errs.CodeInternal.ExitCode()
		}
		return finishVerify(ctx, env, pf, lf,
			rep.Summary.ExitCode, *sandbox, *signatures, *requireSigned, machine, stdout, stderr, nil)
	}

	if *jsonOut {
		// 先跑附加层再序列化：`summary.exitCode` 必须与进程的返回码同源。
		// 附加层在 jsonMode 下只写 stderr（extraOut），因此 stdout 仍是单文档。
		code := finishVerify(ctx, env, pf, lf,
			rep.Summary.ExitCode, *sandbox, *signatures, *requireSigned, *jsonOut, stdout, stderr, &rep.Gates)
		rep.Summary.ExitCode = code
		return c.writeReport(&rep, code)
	}

	for i := range rep.Dependencies {
		renderVerifyDep(stdout, &rep.Dependencies[i])
	}
	for _, note := range rep.Notes {
		fmt.Fprintf(stdout, "note: %s\n", note)
	}
	code := finishVerify(ctx, env, pf, lf,
		rep.Summary.ExitCode, *sandbox, *signatures, *requireSigned, *jsonOut, stdout, stderr, &rep.Gates)
	fmt.Fprintf(stdout, "\n%s\n", verifySummaryLine(rep, *offline, code))
	return code
}

// runReceiptVerify 回答"当前产物是否仍由回执记录的输入+引擎+参数产生"。
//
// 只读两样东西：ngm.build.json 与它指向的产物文件、引擎工具文件。
// 它不重跑构建、不启动引擎、不写任何文件（连回执也不改写）。
//
// 两类失败分开结论（spec §3.2 / ADR-039）：
//   - 产物摘要不符（含产物不存在）→ exit 2，完整性失败；
//   - 引擎工具缺失或摘要变了     → exit 5，资源缺失。
//
// 两者同时发生时用 errs.MergeCodes 合成，2 恒胜 5——已确证的篡改不能被
// "机器上没装那个工具"盖过去。
func runReceiptVerify(c *cmdContext, dirFlag string, stdout, stderr io.Writer) int {
	proj, err := filepath.Abs(dirFlag)
	if err != nil {
		return c.fail(errs.Wrap(errs.CodeConfigInvalid, "resolve --dir",
			"pass an existing project directory to --dir, or run from inside the project", err))
	}
	rec, err := receipt.Read(filepath.Join(proj, receipt.FileName))
	if err != nil {
		return c.fail(errs.Wrap(errs.CodeConfigInvalid, "read "+receipt.FileName,
			"run `ngm build --provenance` first to create it", err))
	}

	var notes []string
	outputCode := verifyReceiptOutput(proj, rec, &notes)
	engineCode := verifyReceiptEngine(proj, rec, &notes)
	code := errs.MergeCodes(outputCode, engineCode)

	rep := verify.Report{
		Version:      1,
		Level:        "receipt",
		Offline:      true,
		Dependencies: []verify.DepResult{},
		Summary: verify.Summary{
			Total:    1,
			OK:       0,
			Critical: 0,
			ExitCode: code,
		},
		Notes: notes,
		Gates: []verify.GateResult{
			{Name: "receipt-output", Enabled: true, ExitCode: outputCode, Status: gateStatus(outputCode, 0)},
			{Name: "receipt-engine", Enabled: true, ExitCode: engineCode, Status: gateStatus(engineCode, 0)},
		},
	}
	if outputCode == 0 && engineCode == 0 {
		rep.Summary.OK = 1
	} else if outputCode != 0 {
		rep.Summary.Critical = 1
	}

	if wantsJSON(c.ctx) {
		return c.writeReport(&rep, code)
	}
	fmt.Fprintf(stdout, "receipt: %s (level: receipt)\n", receipt.FileName)
	if code == 0 {
		fmt.Fprintln(stdout, "artifact matches receipt")
		return 0
	}
	for _, n := range notes {
		fmt.Fprintf(stderr, "  %s\n", n)
	}
	fmt.Fprintf(stderr, "receipt verification failed (exit %d)\n", code)
	return code
}

// verifyReceiptOutput 只读重算产物摘要，绝不调用引擎。
func verifyReceiptOutput(proj string, rec *receipt.Receipt, notes *[]string) int {
	if rec.Output.Path == "" || rec.Output.Path == receipt.StdoutPath {
		*notes = append(*notes, "receipt has no on-disk output path (stdout artifacts cannot be replayed)")
		return errs.CodeDigestMismatch.ExitCode()
	}
	path := rec.Output.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(proj, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		*notes = append(*notes, "output "+rec.Output.Path+" is unreadable: "+err.Error())
		return errs.CodeDigestMismatch.ExitCode()
	}
	actual := receipt.Digest(data)
	if actual != rec.Output.Digest {
		*notes = append(*notes, "output digest mismatch: expected "+rec.Output.Digest+", got "+actual)
		return errs.CodeDigestMismatch.ExitCode()
	}
	return 0
}

// verifyReceiptEngine 检查回执记录的引擎工具是否还在、字节是否仍是那一套。
//
// 这里只做 LookPath + 读文件；`Catalog.Load` 与 `Probe` 都不 spawn，
// 因此 --receipt 的"不启动引擎"承诺在代码层面成立。
func verifyReceiptEngine(proj string, rec *receipt.Receipt, notes *[]string) int {
	layout, err := vendor.DefaultLayout()
	if err != nil {
		*notes = append(*notes, "cannot resolve ngm home: "+err.Error())
		return errs.CodeEngineNotFound.ExitCode()
	}
	cat, err := adapter.LoadCatalog(proj, layout.Home)
	if err != nil {
		*notes = append(*notes, "cannot read engine catalog: "+err.Error())
		return errs.CodeEngineNotFound.ExitCode()
	}
	entry, ok := cat.Find(adapter.EngineKind(rec.Engine.Kind), rec.Engine.Name)
	if !ok {
		*notes = append(*notes, "engine tool missing from catalog: "+rec.Engine.Name)
		return errs.CodeEngineNotFound.ExitCode()
	}
	digest, err := engineDigestFor(proj, entry)
	if err != nil {
		*notes = append(*notes, "engine tool unavailable: "+errs.Hint(err)+" "+err.Error())
		return errs.ExitCode(err)
	}
	if digest != rec.Engine.Digest {
		*notes = append(*notes, "engine tool digest changed: expected "+rec.Engine.Digest+", got "+digest)
		return errs.CodeEngineNotFound.ExitCode()
	}
	return 0
}

// finishVerify 追加可选的两层（签名、沙箱）并合成退出码。
//
// 两层都**只追加**：常规 verify 的判定对象与结论完全不变。任一层失败都返回 2
// （完整性/信任类），`--allow-drift` 对它们无效。
//
// `--json` 时两层都写 **stderr**：stdout 必须是纯 JSON——那份输出标着
// "CI should use this"。这一点此前是错的：`--json --sandbox` 会把沙箱段落
// 混进 JSON 里，而 CI 正是要解析它。
func finishVerify(
	ctx context.Context,
	env *projectEnv,
	pf *config.ProjectFile,
	lf *lock.File,
	baseCode int,
	sandbox, signatures, requireSigned, jsonMode bool,
	stdout, stderr io.Writer,
	gates *[]verify.GateResult,
) int {
	extraOut := io.Writer(stdout)
	if jsonMode {
		extraOut = stderr
	}

	code := baseCode
	if signatures || requireSigned {
		before := code
		code = verifyWithSignatures(ctx, env, lf, code, requireSigned, jsonMode, extraOut, stderr)
		if gates != nil {
			*gates = append(*gates, verify.GateResult{
				Name: "signatures", Enabled: true, ExitCode: code, Status: gateStatus(code, before),
			})
		}
	}
	before := code
	code = verifyWithSandbox(ctx, env, pf, lf, code, sandbox, extraOut, stderr)
	if gates != nil && sandbox {
		*gates = append(*gates, verify.GateResult{
			Name: "sandbox", Enabled: true, ExitCode: code, Status: gateStatus(code, before),
		})
	}
	return code
}

// gateStatus 用这一层是否抬高了退出码判断 pass/fail，
// 而不是拿绝对码比 0——基础层可能已经是 2，附加层没有新增失败仍应记为 pass。
func gateStatus(code, before int) string {
	if code > before {
		return "fail"
	}
	return "pass"
}

// verifyWithSandbox 在常规判定之后追加"依赖自检"这一层（`--sandbox`）。
//
// 关键性质：它**只追加**。常规 verify 的判定对象与结论完全不变，沙箱只是多跑了一层；
// 而脚本失败会把退出码提升为 2（完整性/信任类，`--allow-drift` 无效）。
func verifyWithSandbox(
	ctx context.Context,
	env *projectEnv,
	pf *config.ProjectFile,
	lf *lock.File,
	baseCode int,
	sandbox bool,
	stdout, stderr io.Writer,
) int {
	if !sandbox {
		return baseCode
	}

	fmt.Fprintln(stdout, "\n— dependency self-checks (--sandbox) —")
	serr := runSandboxChecks(ctx, env, pf, lf, stdout, stderr)
	if serr != nil {
		// 附加层**不得覆盖**基础判定：已经不是"后写赢"了。
		//
		// 此前这里直接 `return runErr(...)`，于是基础层已判 2（内容被篡改）
		// 时，缺 Deno 的 5 会把 2 覆盖掉——CI 于是把"已证明被篡改"当成
		// "环境缺工具"。现在两层用 MergeCodes 合成，2 恒胜。
		fmt.Fprintln(stderr, errs.FormatHuman(serr))
		return errs.MergeCodes(baseCode, errs.ExitCode(serr))
	}
	return baseCode
}

// renderVerifyDep 渲染单个依赖的结果。
//
// 结构对齐 observability.md §ngm verify 的输出示例：
//
//	✓ <name>@<ref> (<refType>) → <short commit> — match
//	⚠ ... (now <short>) — expected update
//	  → driftKind: expected; <remediation>
//
// 符号语义（与文档一致）：✓ 通过、⚠ 预期更新、✗ 非预期漂移或完整性失败。
func renderVerifyDep(w io.Writer, d *verify.DepResult) {
	mark, headline := "✓", "match"
	switch {
	case d.Err != "":
		mark, headline = "✗", "check incomplete"
	case d.DriftKind == verify.DriftExpected:
		mark, headline = "⚠", "expected update"
	case d.DriftKind == verify.DriftUnexpected:
		mark, headline = "✗", "unexpected drift"
	case d.DriftKind == verify.DriftCritical:
		mark, headline = "✗", "integrity failure"
	}

	where := ""
	if d.SubPath != "" {
		where = "#" + d.SubPath
	}
	// local-dir 没有 commit：此前这一列渲染成空，输出里出现 `→  — match` 这种
	// 既没有身份也没有意义的空洞（v0.138 修）。它的身份是 dirDigest。
	ident := git.ShortSHA(d.Commit)
	if ident == "" && d.DirDigest != "" {
		ident = shortAnchor(d.DirDigest)
	}
	fmt.Fprintf(w, "%s %s%s@%s (%s) → %s", mark, d.Name, where, d.Ref, d.RefType, ident)
	if d.ResolvedCommit != "" && d.ResolvedCommit != d.Commit {
		fmt.Fprintf(w, " (now %s)", git.ShortSHA(d.ResolvedCommit))
	}
	if d.Stale {
		fmt.Fprintf(w, " [stale]")
	}
	fmt.Fprintf(w, " — %s\n", headline)

	// 只展开未通过的检查：通过的检查对用户没有信息量，失败细节才是行动依据
	for _, c := range d.Checks {
		if c.Status == verify.StatusOK {
			continue
		}
		fmt.Fprintf(w, "    %s: %s\n", c.Check, c.Detail)
	}
	if d.Content != nil {
		// 内容级证明：把“证明到了哪一层”和“第一处不符在哪”直接摆出来。
		// 哈希截断到 12 位用于定位；完整值在 --json 的 content.mismatches。
		fmt.Fprintf(w, "    content: %d file(s), %d symlink(s) checked; digest %s\n",
			d.Content.Files, d.Content.Symlinks, shortHash(d.Content.ComputedDigest))
		const maxDetail = 20
		for i, m := range d.Content.Mismatches {
			if i >= maxDetail {
				fmt.Fprintf(w, "    content: ... %d more mismatch(es) in --json\n",
					len(d.Content.Mismatches)-maxDetail)
				break
			}
			fmt.Fprintf(w, "    content mismatch: %s (%s) expected %s actual %s\n",
				m.Path, m.Kind, shortHash(m.Expected), shortHash(m.Actual))
		}
	}
	if d.Err != "" {
		fmt.Fprintf(w, "    error: %s\n", d.Err)
	}
	// 有建议就**一定要送到用户眼前**（v0.34）。
	//
	// 原来的门是 `d.DriftKind != DriftNone && d.Remediation != ""`，
	// 于是"检查未能完成"（mirror 不在、权限被拒）这一类被整块吞掉：
	// `remediationFor` 明明为它算好了建议，而它的 DriftKind 是 `None`——
	// **算出来，又丢掉**。用户看到 `✗ … — check incomplete`（exit 4），
	// 却看不到任何下一步。这与 v0.28 修的那类缺陷是同一形状，
	// 只是丢的地方从"包错的链"换成了"渲染的门"。
	if d.Remediation != "" {
		if d.DriftKind != verify.DriftNone {
			fmt.Fprintf(w, "  → driftKind: %s; %s\n", d.DriftKind, d.Remediation)
		} else {
			// 没有可分类的漂移，但仍然有话要说——那就不摆 driftKind，只给建议。
			fmt.Fprintf(w, "  → %s\n", d.Remediation)
		}
	}
}

// shortHash 把哈希截断到 12 位用于人类输出；短标记（present/missing/字节数）原样返回。
func shortHash(s string) string {
	if len(s) <= 12 {
		return s
	}
	return s[:12]
}

// shortAnchor 把内容锚点（`sha256:<64hex>`）渲染成 7 位短形。
//
// 不能直接用 ShortSHA：它截前 7 个字符，而锚点以 "sha256:" 开头，
// 渲染出来是 `sha256:`——一个看起来像哈希却不是哈希的空壳（v0.138）。
func shortAnchor(s string) string {
	return git.ShortSHA(strings.TrimPrefix(s, "sha256:"))
}

// verifySummaryLine 生成末行汇总。
//
// code 是**合成后**的退出码（常规判定 + 签名/沙箱附加层），不是
// `rep.Summary.ExitCode`：两者此前可能不同，于是同一份输出里出现两个数字。
func verifySummaryLine(rep verify.Report, offline bool, code int) string {
	s := rep.Summary
	var parts []string
	for _, p := range []struct {
		n    int
		word string
	}{
		{s.OK, "ok"},
		{s.Expected, "expected"},
		{s.Unexpected, "unexpected"},
		{s.Critical, "critical"},
		{s.Operational, "incomplete"},
	} {
		if p.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", p.n, p.word))
		}
	}
	if len(parts) == 0 {
		parts = append(parts, "nothing to verify")
	}

	out := fmt.Sprintf("verified %d dependency(ies): %s (exit %d)",
		s.Total, strings.Join(parts, ", "), code)
	if offline {
		out += "\nnote: --offline — refs were compared against the local mirror snapshot (stale)"
	}
	if rep.Deep {
		// v0.138：这句话此前只看 `rep.Deep`，于是 local-dir 依赖**一个文件都没比**
		// 也照样打印 "every vendor file was hashed"。断言必须从覆盖率数出来。
		c := rep.Coverage
		if c.NotCompared == 0 {
			out += "\nnote: content-level — every vendor file was hashed and compared with " +
				"its locked anchor (content store, or the source dirDigest for local-dir)"
		} else {
			out += fmt.Sprintf("\nnote: content-level — landing was compared for %d of %d dependency(ies); "+
				"not compared: %s", c.Compared, c.Deps, coverageNames(c.NotComparedNames))
		}
	}
	if !rep.Deep {
		// v0.66：把浅校验的边界**说出来**（评估报告 P2#17）。
		//
		// 与 OSV 的 CoverageNote 同一形态：不写这句，"全部 ✓" 会被读成
		// "字节级证明"——而默认模式只比结构与大小（stat 级），
		// **等长字节篡改检不出来**（hardlink 下 vendor 与 blob 是同一 inode，
		// 篡改同时改变两侧）。CI 默认跑 `ngm verify` 时这是最容易被误读的一句。
		// 这条 note 不改判定、不改退出码，只把"证明到了哪一层"讲清楚。
		out += "\nnote: structure-only (no byte hashes): same-length byte edits are " +
			"detectable only with `ngm verify --content` (alias: --deep)"
		if c := rep.Coverage; c.NotCompared > 0 {
			out += fmt.Sprintf("\nnote: landing was compared for %d of %d dependency(ies); "+
				"not compared: %s", c.Compared, c.Deps, coverageNames(c.NotComparedNames))
		}
	}
	return out
}

// coverageNames 把"没比对的依赖名"渲染成一行，超过 3 个就截断并报总数。
//
// 截断而不是全量列出：这一行是 note，不是清单；完整名单在 --json 的
// coverage.notComparedNames 里（CI 才需要它）。
func coverageNames(names []string) string {
	const max = 3
	if len(names) == 0 {
		return "none"
	}
	if len(names) <= max {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:max], ", ") + fmt.Sprintf(", +%d more (see --json coverage)", len(names)-max)
}

// filterLock 把 lock 过滤为只含指定依赖的子集。
//
// 用于 `ngm verify <dep>...`：CI 可以只对变更的依赖做门禁。
// 未在 lock 中出现的名字按配置错误处理（exit 3）——静默忽略会让
// "我验过了"变成假象。只给仓库名且它对应多个子路径时，报歧义而不是全选。
//
// 返回的 int 是被裁掉的 requiredBy 边数（v0.102）。
//
// 为什么裁剪而不是"跳过边校验"：过滤后的 lock 仍要通过 lock.Validate，
// 而它的幽灵边判据要求每个 requiredBy 都指向本 lock 里的条目。跳过校验
// 等于让一份**损坏的**子集也能通过；裁剪则是把"这份子集真实的图"写出来。
// 被裁掉的边（父节点不在子集内）无法在子集内表达，于是它们被移除，
// 数量由调用方写进报告——"少了什么"必须可见。
func filterLock(lf *lock.File, names []string) (*lock.File, int, error) {
	out := lock.NewFile()
	selected := map[string]bool{}
	for _, name := range names {
		target, err := resolve.ParseTarget(name)
		if err != nil {
			return nil, 0, err
		}

		var matches []lock.Dependency
		for i := range lf.Dependencies {
			d := lf.Dependencies[i]
			got, perr := resolve.DepIdentity(d.Name, resolve.RefType(d.RefType))
			if perr != nil {
				continue
			}
			if !got.Equal(target.Repo) {
				continue
			}
			if target.HasPath && d.SubPath != target.SubPath {
				continue
			}
			matches = append(matches, d)
		}

		switch {
		case len(matches) == 0:
			return nil, 0, errs.New(
				errs.CodeConfigInvalid,
				fmt.Sprintf("dependency %q is not present in ngm.lock", name),
				"run `ngm install` first, or omit the argument to verify every dependency")
		case len(matches) > 1 && !target.HasPath:
			keys := make([]string, 0, len(matches))
			for _, d := range matches {
				keys = append(keys, d.Key())
			}
			return nil, 0, errs.New(
				errs.CodeConfigInvalid,
				fmt.Sprintf("%s is ambiguous: %v", name, keys),
				fmt.Sprintf("pass the full target, e.g. %q", target.Repo.Slug()+"#path="+matches[0].SubPath))
		default:
			for _, d := range matches {
				if selected[d.Key()] {
					continue // 同一个 dep 被重复点名：去重，避免 lock 出现重复条目
				}
				selected[d.Key()] = true
				out.Dependencies = append(out.Dependencies, d)
			}
		}
	}

	dropped := 0
	for i := range out.Dependencies {
		d := &out.Dependencies[i]
		kept := make([]string, 0, len(d.RequiredBy))
		for _, from := range d.RequiredBy {
			// `(root)` 永远保留：它表示这份子集里的条目仍由项目根声明。
			if from == lock.RootRequirer || selected[from] {
				kept = append(kept, from)
				continue
			}
			dropped++
		}
		d.RequiredBy = kept
	}
	return out, dropped, nil
}
