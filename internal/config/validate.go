package config

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/idcu/ngm/internal/core/errs"
	"github.com/idcu/ngm/internal/core/localfs"
	"github.com/idcu/ngm/internal/core/resolve"
)

// Validate 校验 ProjectFile 的字段语义。
//
// 返回的错误是给用户看的：包含字段路径与可操作 hint。
// 调用方应使用 errs.Wrap(CodeConfigInvalid, ...) 包装。
//
// 校验规则（与 guides/configuration.md 对齐）：
//   - schemaVersion == SchemaVersion（缺失按 SchemaVersion 补全；只接受 v3，旧 v1/v2 拒绝）
//   - name / version 非空
//   - runtime ∈ {node, deno}
//   - dependencies[].refType ∈ {commit, tag, branch}
//   - dependencies[].name 非空且符合 "host:org/repo" 格式
//   - dependencies[].ref 非空
//   - patches[]：why 必填、from/to 为合法锚点（非裸范围）、同一 name 仅一条
//   - postInstallPolicy ∈ {deny, prompt, allow}
//
// fieldErr 造一条"某个字段不合法"的错误：**消息说哪里不对，建议说该怎么改**。
//
// 为什么有这个函数（v0.49）：本包 `Validate` 的注释写着"返回的错误是给用户看的：
// 包含字段路径与可操作 hint"，而实现里三十处全是裸 `fmt.Errorf` / `errors.New`——
// 一句话也没告诉用户下一步该做什么，于是用户手里那句建议只能来自**调用方**的兜底
// （"fix the reported field, or run `ngm config validate`"），它讲的是"这文件整体坏了"，
// 而不是"这一行该改成什么"。
//
// 它同时是 `TestV49…` 的静态锚点：这个文件里**不许**再出现不带 `%w` 的裸造错误
// （带 `%w` 的包装不算——它把内层的建议原样带上来）。
func fieldErr(msg, hint string) error {
	return errs.New(errs.CodeConfigInvalid, msg, hint)
}

func (p *ProjectFile) Validate() error {
	if p == nil {
		// 例外（登记在 TestV49… 里）：这不是用户能写出来的状态——它是调用方的编程错误。
		return errors.New("project file is nil")
	}
	if !SupportedSchemaVersion(p.SchemaVersion) {
		return fieldErr(
			fmt.Sprintf("schemaVersion %d not supported; this build supports v%d",
				p.SchemaVersion, SchemaVersion),
			fmt.Sprintf("set `schemaVersion` to %d in ngm.json, or upgrade ngm", SchemaVersion),
		)
	}
	if strings.TrimSpace(p.Name) == "" {
		return fieldErr("name is required",
			"add a `name` like `github.com:my-org/app` to ngm.json")
	}
	if strings.TrimSpace(p.Version) == "" {
		return fieldErr("version is required",
			"add a `version` like `0.1.0` to ngm.json (it is free-form, but must not be empty)")
	}
	if !validRuntime(p.Runtime) {
		return fieldErr(
			fmt.Sprintf("runtime %q invalid; must be one of %v", p.Runtime, ValidRuntime()),
			fmt.Sprintf("set `runtime` to one of %v in ngm.json", ValidRuntime()),
		)
	}
	// 必须按下标写回：`for _, d := range` 拿到的是**副本**，而 `Validate` 会
	// 为"完整 40 位 commit 省略 refType"补上窄默认（见该方法内的注释）。
	// v0.105 实测的后果：同一份 ngm.json，`ngm config validate` 打印
	// `ngm.json OK`（exit 0），而 `ngm tree` / `ngm install` 报
	// `ConfigInvalid: invalid refType ""`（exit 3）——两个命令对同一份清单
	// 给出相反结论，而 CI 只会跑到前者。
	for i := range p.Dependencies {
		if err := p.Dependencies[i].Validate(); err != nil {
			return fmt.Errorf("dependencies[%d]: %w", i, err)
		}
	}
	// 重复的根声明必须拒绝（v0.102）。
	//
	// 旧行为是"最后一条赢"：解析阶段 rootSet 按顺序覆盖，于是同一份 ngm.json 里
	// `github:acme/lib@v1` 与 `github:acme/lib@v2` 会静默锁到后者，而用户在文件里
	// 看到的仍是两条声明。它没有任何合法用途——同一依赖只能有一个被验证的版本。
	if err := validateUniqueRootDependencies(p.Dependencies); err != nil {
		return err
	}
	for i := range p.Patches {
		if err := p.Patches[i].Validate(); err != nil {
			return fmt.Errorf("patches[%d]: %w", i, err)
		}
	}
	if err := validateUniquePatches(p.Patches); err != nil {
		return err
	}
	if p.SupplyChain != nil {
		if err := p.SupplyChain.Validate(); err != nil {
			return fmt.Errorf("supplyChain: %w", err)
		}
	}
	if p.Vendor != nil {
		if err := p.Vendor.Validate(); err != nil {
			return fmt.Errorf("vendor: %w", err)
		}
	}
	return nil
}

// validateUniqueRootDependencies 拒绝同一个 (仓库, 子路径) 被声明两次。
//
// 判据与 lock.validateUnique 同源：仓库身份用 resolve.ParseSlug 归一化，
// 子路径用 normalizeSubPath（`a/b` 与 `a\b` 视为同一路径）。
func validateUniqueRootDependencies(deps []Dependency) error {
	seen := make(map[string]int, len(deps))
	for i := range deps {
		d := &deps[i]
		canon, err := resolve.DepIdentity(d.Name, resolve.RefType(d.RefType))
		if err != nil {
			continue // 非法 name 已由 Dependency.Validate 报过
		}
		key := canon.Slug() + "\x00" + normalizeSubPath(d.Path)
		if prev, ok := seen[key]; ok {
			label := d.Name
			if d.Path != "" {
				label += "#path=" + normalizeSubPath(d.Path)
			}
			return fieldErr(
				fmt.Sprintf("duplicate dependency declaration %q: dependencies[%d] (%s@%s) and dependencies[%d] (%s@%s)",
					label, prev, deps[prev].Name, deps[prev].Ref, i, d.Name, d.Ref),
				"remove one of the two declarations; one dependency may have exactly one declared version")
		}
		seen[key] = i
	}
	return nil
}

// Validate 校验一条显式补丁登记。
//
// 判据（V218）：name 必须仍解析为仓库来源（或 local: 命名空间且不逃逸），
// from / to 必须是合法锚点而非裸范围，why 必填。补丁**不改身份语义**——
// name 字段就是身份，to 只替换锚点。
func (p *Patch) Validate() error {
	if p == nil {
		return fieldErr("patch entry is null", "write each patch as an object with name/from/to/why")
	}
	name := strings.TrimSpace(p.Name)
	if name == "" {
		return fieldErr("patch `name` is required",
			"name the dependency whose anchor is being replaced, e.g. `gitee:org/repo`")
	}
	if strings.HasPrefix(name, "local:") {
		if len(name) <= len("local:") {
			return fieldErr(fmt.Sprintf("patch name %q has an empty local namespace", p.Name),
				"write `local:<name>` with a non-empty name")
		}
		// 本地来源不逃出项目根：复用 sourcePath 的唯一规则。
		if err := localfs.ValidateSourcePath(strings.TrimPrefix(name, "local:")); err != nil {
			return fieldErr("patch name "+strconv.Quote(p.Name)+" escapes the local namespace: "+err.Error(),
				"use `local:<name>` with a relative name that has no `..` component")
		}
	} else if _, err := resolve.ParseSlug(name); err != nil {
		return err // ParseSlug 自带建议（唯一事实源）
	}
	if err := validatePatchRef("from", p.From); err != nil {
		return err
	}
	if err := validatePatchRef("to", p.To); err != nil {
		return err
	}
	if strings.TrimSpace(p.Why) == "" {
		return fieldErr("patch `why` is required",
			"explain why the anchor is replaced; the reason is recorded in ngm.lock and shown by verify")
	}
	return nil
}

// validatePatchRef 校验补丁锚点：完整 commit / tag / branch / local-dir 摘要都可，
// **裸 semver 范围一律拒绝**（补丁换的是锚点，不是版本求解器的输入）。
func validatePatchRef(field, ref string) error {
	hint := "set `patches[]." + field + "` to a commit, tag, branch or `sha256:<64 hex>` anchor, not a range like `^1.2.3`"
	s := strings.TrimSpace(ref)
	if s == "" {
		return fieldErr("patch `"+field+"` is required", hint)
	}
	if s != ref || strings.IndexFunc(s, unicode.IsSpace) >= 0 {
		return fieldErr(fmt.Sprintf("patch %s %q contains whitespace", field, ref), hint)
	}
	if strings.ContainsAny(s, "\x00\r\n") {
		return fieldErr(fmt.Sprintf("patch %s %q contains a control character", field, ref), hint)
	}
	if strings.Contains(s, "://") {
		return fieldErr(fmt.Sprintf("patch %s %q is a URL, not a ref", field, ref), hint)
	}
	if strings.HasPrefix(s, "/") || strings.Contains(s, `\`) ||
		strings.Contains(s, "..") || strings.Contains(s, "//") {
		return fieldErr(fmt.Sprintf("patch %s %q is not a relative ref (path escape)", field, ref), hint)
	}
	// Git 引用名 itself 不能含这些字符；`^ ~ * ? [ \` 同时正是范围语法。
	if strings.ContainsAny(s, "^~*?[]") || strings.Contains(s, "||") ||
		strings.Contains(s, ">=") || strings.Contains(s, "<=") ||
		strings.Contains(s, "!=") || strings.Contains(s, "==") ||
		strings.ContainsAny(s, "<>") || strings.Contains(s, "@{") ||
		strings.HasSuffix(s, ".lock") || strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") {
		return fieldErr(fmt.Sprintf("patch %s %q is not a valid ref (bare ranges are not accepted)", field, ref), hint)
	}
	if strings.HasPrefix(s, "sha256:") {
		hexPart := strings.TrimPrefix(s, "sha256:")
		if len(hexPart) != 64 || !isHexString(hexPart) {
			return fieldErr(fmt.Sprintf("patch %s %q is not a sha256:<64 hex> digest", field, ref), hint)
		}
		return nil
	}
	// `1.x` / `1.2.X` / `x` 这类通配符范围没有上面的特殊字符，单独拦。
	if !resolve.IsFullCommit(s) {
		for _, part := range strings.Split(strings.TrimPrefix(s, "v"), ".") {
			if part == "x" || part == "X" || part == "*" {
				return fieldErr(fmt.Sprintf("patch %s %q is a version range, not a ref", field, ref), hint)
			}
		}
	}
	return nil
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			continue
		}
		return false
	}
	return s != ""
}

// validateUniquePatches 拒绝同一 name 的重复补丁（等价 slug 视为同一 name）。
func validateUniquePatches(patches []Patch) error {
	seen := map[string]int{}
	for i := range patches {
		name := strings.TrimSpace(patches[i].Name)
		key := name
		if !strings.HasPrefix(name, "local:") {
			if canon, err := resolve.ParseSlug(name); err == nil {
				key = canon.Slug()
			}
		}
		if prev, ok := seen[key]; ok {
			return fieldErr(
				fmt.Sprintf("duplicate patch for dependency %q: patches[%d] and patches[%d]", name, prev, i),
				"one dependency may have exactly one patch; merge the two entries into one")
		}
		seen[key] = i
	}
	return nil
}

// Validate 校验单个依赖。
//
// name 的格式校验委托给 resolve.ParseSlug（唯一事实源），避免两套 URL 规则漂移。
func (d *Dependency) Validate() error {
	if strings.TrimSpace(d.Name) == "" {
		return fieldErr("name is required",
			"give this dependency a `name` like `github:org/repo` (or `local:<name>` for a local source)")
	}
	if d.RefType.IsLocal() {
		// 本地来源：name 用 local: 命名空间，不走 ParseSlug 的 host:path 规则。
		if !strings.HasPrefix(d.Name, "local:") || len(d.Name) <= len("local:") {
			return fieldErr(
				fmt.Sprintf("local dependency name %q must be `local:<name>`", d.Name),
				"local sources use their own namespace to avoid colliding with git dependencies")
		}
		if err := localfs.ValidateSourcePath(d.SourcePath); err != nil {
			return fieldErr(err.Error(), "set `sourcePath` to a project-relative directory")
		}
		if d.RefType == RefTypeLocalGit {
			if err := localfs.ValidateSourcePath(d.LocalRepo); err != nil {
				return fieldErr(err.Error(), "set `localRepo` to the project-relative git repository root")
			}
		}
	} else if _, err := resolve.ParseSlug(d.Name); err != nil {
		return err // ParseSlug 自己带建议（唯一事实源）
	}
	if strings.TrimSpace(d.Ref) == "" {
		return fieldErr("ref is required",
			"add a `ref` (the tag / branch / commit this dependency is pinned to) "+
				"and a matching `refType`")
	}
	// 窄默认：只有完整 40 位 commit hash 可以省略 refType。
	// tag/branch 仍然必须显式——它们与短 hash 无法从字符串本身区分。
	if d.RefType == "" && resolve.IsFullCommit(d.Ref) {
		d.RefType = RefTypeCommit
	}
	if !validRefType(d.RefType) {
		return fieldErr(
			fmt.Sprintf("refType %q invalid; must be one of %v (refType is required unless `ref` is a full 40-char commit)",
				d.RefType, ValidRefType()),
			fmt.Sprintf("set `refType` to one of %v — ngm only defaults to commit for a full 40-char hash", ValidRefType()),
		)
	}
	if d.RefType == RefTypeLocalDir {
		// v0.139：local-dir 复制的是整个目录，`path` 没有意义。此前它会一路走到
		// git 的 ls-tree 分支，报 GitFetch（"fatal: not a git repository"）——
		// 与"配置写错了"这个事实相差很远，且退出码是 4（可重试）而非 3（改配置）。
		if d.Path != "" {
			return fieldErr(
				fmt.Sprintf("local-dir dependency %q cannot declare `path` (%q)", d.Name, d.Path),
				"local-dir copies the whole source directory: point `sourcePath` at the subdirectory instead")
		}
		// 手写声明允许 `auto`：install 时计算目录摘要并写入 lock，
		// ngm.json 保持可读（adopt 式的坡道，避免自举悖论）。
		if d.Ref != "auto" && !(strings.HasPrefix(d.Ref, "sha256:") && len(d.Ref) == len("sha256:")+64) {
			return fieldErr(
				fmt.Sprintf("local-dir ref %q must be `auto` or sha256:<64 hex>", d.Ref),
				"use `auto` to let `ngm install` compute the dirDigest, or pin an explicit digest")
		}
	}
	if d.Path != "" {
		if err := validateDepPath(d.Path); err != nil {
			return err
		}
	}
	return nil
}

// validateDepPath 校验 monorepo 子路径。
//
// v0.82：规则搬到 [resolve.ValidateSubPath]（唯一定义处）。此前这里与
// `resolve.validateDepSubPath` 是**两份不一致的实现**：这一份认两种分隔符，
// 那一份只认 `/`。合并之后 `ngm add #path=..\..\x` 也拦得住。
//
// 保留**给建议**这条性质（v0.48）：它是唯一知道"该往哪个方向改"的那一层。
// 原先它返回裸 `fmt.Errorf`，于是用户拿到的建议只能是调用方那句兜底——
// 实测：`ngm add --path=/etc` 的 cause 说的是"路径必须相对"，
// 而用户看到的建议整句在讲 `<host>:<org>/<repo>[@<ref>]`（那是**仓库标识**的形状）。
// 为 path 挨骂，却被告知去检查别的地方。
//
// 现在建议由唯一定义处给出（字段级），这里只是转调。
func validateDepPath(p string) error {
	return resolve.ValidateSubPath(p)
}

// Validate 校验 SupplyChainConfig 的**全部字段**（v0.2 起）。
//
// 为什么校验放在配置加载时：策略是安全门禁，非法取值必须在**任何网络访问之前**以 exit 3 失败。
// 这正是 ADR-009 要求的"策略与网络解耦"——不该为了发现一个写错的 host 先碰一次远端。
//
// 这里只校验**形状**（取值是否合法），不校验**语义**（该 host 是否可达、该 repo 是否存在）。
// 语义判定与门禁执行属 internal/supplychain（见 ADR-009）。
func (s *SupplyChainConfig) Validate() error {
	for i, h := range s.AllowedGitHosts {
		if err := validateAllowedHost(h); err != nil {
			return fmt.Errorf("allowedGitHosts[%d]: %w", i, err)
		}
	}
	for i, p := range s.AllowlistRepos {
		if err := validateRepoPattern(p); err != nil {
			return fmt.Errorf("allowlistRepos[%d]: %w", i, err)
		}
	}
	if s.MinimumReleaseAge != "" && s.MinimumReleaseAge != "PT0S" {
		if _, err := ParseISODuration(s.MinimumReleaseAge); err != nil {
			// 解析器自己只报"哪里看不懂"（八处裸错误），字段层补上"该怎么写"——
			// 一处建议代替八处，而且它知道这个值**该填在哪个字段里**（v0.49）。
			return fieldErr("minimumReleaseAge: "+err.Error(),
				"write `supplyChain.minimumReleaseAge` as an ISO 8601 duration, e.g. `P7D` or `PT12H`")
		}
	}
	for i, sev := range s.OSVIgnoreSeverities {
		if !isOSVSeverity(sev) {
			return fieldErr(
				fmt.Sprintf("osvIgnoreSeverities[%d]: %q invalid; must be one of {LOW, MEDIUM, HIGH, CRITICAL}", i, sev),
				"use the uppercase OSV severity names in `supplyChain.osvIgnoreSeverities`",
			)
		}
	}
	if s.PostInstallPolicy != "" {
		switch s.PostInstallPolicy {
		case "deny", "prompt", "allow":
		default:
			return fieldErr(
				fmt.Sprintf("postInstallPolicy %q invalid; must be one of {deny, prompt, allow}", s.PostInstallPolicy),
				"set `supplyChain.postInstallPolicy` to `deny`, `prompt` or `allow`",
			)
		}
	}
	if s.TrustPolicy != "" && s.TrustPolicy != "no-downgrade" {
		return fieldErr(
			fmt.Sprintf("trustPolicy %q invalid; must be `no-downgrade`", s.TrustPolicy),
			"set `supplyChain.trustPolicy` to `no-downgrade`, or omit it to disable the check")
	}
	return nil
}

// validateAllowedHost 校验 allowedGitHosts 的一个条目。
//
// **不允许通配符**：host 走精确匹配（ADR-009）。要按通配授权请用 allowlistRepos——
// 把 `*` 写进 host 是常见误解，报错里直接点明比让它静默匹配不上更有用。
func validateAllowedHost(h string) error {
	const hint = "write it in `supplyChain.allowedGitHosts` as a bare host, e.g. `github.com`"
	if h == "" {
		return fieldErr("host must not be empty", hint)
	}
	if strings.Contains(h, "*") {
		return fieldErr(
			fmt.Sprintf("%q contains a wildcard, but hosts are matched exactly; "+
				"use allowlistRepos for glob patterns (e.g. github.com/my-org/*)", h),
			"move the glob to `supplyChain.allowlistRepos`, or drop the `*` for exact matching",
		)
	}
	if strings.Contains(h, "://") {
		return fieldErr(
			fmt.Sprintf("%q looks like a URL; give the bare host instead (e.g. github.com)", h),
			hint)
	}
	if strings.ContainsAny(h, "/ \t") || strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") {
		return fieldErr(
			fmt.Sprintf("%q is not a bare host name (expected something like github.com)", h),
			hint)
	}
	return nil
}

// validateRepoPattern 校验 allowlistRepos 的一个条目。
//
// 形状为 `host/org/repo`，`*` 不跨 `/`（ADR-009）。要求至少一个 `/`：
// 只有 host 的条目应当写进 allowedGitHosts，两者的语义不同，不要混用。
func validateRepoPattern(p string) error {
	const hint = "write it in `supplyChain.allowlistRepos` as host/org/repo, " +
		"e.g. `github.com/my-org/*` (`*` does not cross `/`)"
	if p == "" {
		return fieldErr("pattern must not be empty", hint)
	}
	if strings.Contains(p, "://") {
		return fieldErr(
			fmt.Sprintf("%q looks like a URL; write it as host/org/repo (e.g. github.com/my-org/*)", p),
			hint)
	}
	if strings.ContainsAny(p, " \t") {
		return fieldErr(fmt.Sprintf("%q contains whitespace", p), hint)
	}
	if !strings.Contains(p, "/") {
		return fieldErr(
			fmt.Sprintf("%q has no '/': a repo pattern is host/org/repo (e.g. github.com/my-org/*); "+
				"to allow a whole host, use allowedGitHosts", p),
			"add the org: `github.com/my-org/*`, or put the bare host in `allowedGitHosts`",
		)
	}
	if strings.Trim(p, "/*") == "" {
		return fieldErr(
			fmt.Sprintf("%q allows everything, which is the same as having no allowlist; "+
				"remove allowlistRepos if that is what you want", p),
			"name the org (e.g. `github.com/my-org/*`) or remove this entry",
		)
	}
	return nil
}

// isOSVSeverity 判断是否为合法的 OSV 严重级别（ASCII 大小写不敏感）。
func isOSVSeverity(s string) bool {
	for _, want := range []string{"LOW", "MEDIUM", "HIGH", "CRITICAL"} {
		if eqFoldASCII(s, want) {
			return true
		}
	}
	return false
}

// eqFoldASCII 做 ASCII 大小写不敏感比较。
//
// 配置取值都是 ASCII，因此不引入 strings.EqualFold 之外的依赖——这里直接用最简单、
// 无分配的实现，避免为一个 6 行的判断拉进不必要的东西。
func eqFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'a' <= x && x <= 'z' {
			x -= 'a' - 'A'
		}
		if 'a' <= y && y <= 'z' {
			y -= 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// Validate 校验 VendorConfig 字段语义。
func (v *VendorConfig) Validate() error {
	if v.Mode != "" {
		switch v.Mode {
		case "global", "local":
		default:
			return fieldErr(
				fmt.Sprintf("vendor.mode %q invalid; must be one of {global, local}", v.Mode),
				"set `vendor.mode` to `local` (vendor into the project) or `global` (share one store)")
		}
	}
	if v.LinkMode != "" {
		switch v.LinkMode {
		case "auto", "hardlink", "copy", "symlink":
		default:
			return fieldErr(
				fmt.Sprintf("vendor.linkMode %q invalid; must be one of {auto, hardlink, copy, symlink}", v.LinkMode),
				"set `vendor.linkMode` to one of {auto, hardlink, copy, symlink} (`auto` picks per platform)")
		}
	}
	if v.Mode == "global" && strings.TrimSpace(v.GlobalPath) == "" {
		return fieldErr("vendor.globalPath is required when vendor.mode = \"global\"",
			"add `vendor.globalPath` (where the shared vendor tree lives), or use vendor.mode = \"local\"")
	}
	return nil
}

// Validate 校验 GlobalFile 顶层字段。
func (g *GlobalFile) Validate() error {
	if g == nil {
		return nil
	}
	if !SupportedSchemaVersion(g.SchemaVersion) {
		return fieldErr(
			fmt.Sprintf("global schemaVersion %d not supported; this build supports v%d",
				g.SchemaVersion, SchemaVersion),
			fmt.Sprintf("set `schemaVersion` to %d in ~/.ngm/config.json, or upgrade ngm", SchemaVersion),
		)
	}
	if g.Git != nil && g.Git.DefaultProtocol != "" {
		switch g.Git.DefaultProtocol {
		case "ssh", "https":
		default:
			return fieldErr(
				fmt.Sprintf("git.defaultProtocol %q invalid; must be one of {ssh, https}", g.Git.DefaultProtocol),
				"set `git.defaultProtocol` to `ssh` or `https` in ~/.ngm/config.json")
		}
	}
	return nil
}

func validRuntime(r Runtime) bool {
	for _, v := range ValidRuntime() {
		if r == v {
			return true
		}
	}
	return false
}

func validRefType(r RefType) bool {
	for _, v := range ValidRefType() {
		if r == v {
			return true
		}
	}
	return false
}
