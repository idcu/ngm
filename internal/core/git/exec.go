// Package git 封装 ngm 需要的 Git 操作：ls-remote、clone/fetch（mirror）、archive、认证透传。
//
// 认证纪律（architecture/security-model.md §"token 与凭证管理"）：
//   - ngm 不主动读取凭证；凭证由 git 自身的 ssh-agent / credential helper 处理
//   - 环境变量（GITHUB_TOKEN 等）原样透传给 git 子进程
//   - token 不得进入命令行参数、输出、日志、lock 与 ngm.json
//
// 本文件是命令执行与输出脱敏的基础设施；lsremote.go / mirror.go 建立其上。
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/idcu/ngm/internal/boundbuf"
	"github.com/idcu/ngm/internal/core/errs"
)

// NotInstalledHint 在 git 不在 PATH 时给出的统一建议。
const NotInstalledHint = "install Git (>= 2.30) and ensure it is on PATH, then re-run"

// Options 控制一次 git 子进程调用。
type Options struct {
	// Dir 是子进程工作目录；空表示继承当前进程的 cwd。
	Dir string
	// ExtraEnv 追加到 os.Environ() 之后（后者优先，与 exec.Cmd 语义一致）。
	ExtraEnv []string
	// IndexFile 让本次调用改用指定的索引文件，而不是仓库的 .git/index。
	//
	// 为什么是一个字段而不是 ExtraEnv 里的一条 GIT_INDEX_FILE：后者在
	// repoLocatingEnvVars 里，ExtraEnv 与 os.Environ() 走同一套过滤，
	// 于是"换一份索引"的意图会被静默丢弃——`ngm modules index` 曾因此在
	// 用户的真实索引上执行 `read-tree --empty`，把暂存内容清零（v0.102）。
	// 显式字段保留了"注入通道一律不放行"的纪律，同时给内部调用方一条
	// 可测试的、不会被过滤的能力。
	IndexFile string
	// AllowPrompt 为 true 时保留 git 的交互式提示（默认 false）。
	// CI 与自动化场景必须为 false，否则会在无 tty 时挂起或失败。
	AllowPrompt bool
	// Secrets 是需要在错误输出中被替换为 "***" 的字面量集合。
	// 由调用方传入（通常来自 tokenEnvVars 的实际值）；本包不主动读取环境变量。
	Secrets []string
	// SSHFromDefault 表示本次使用的 ssh 协议来自**内置默认**（用户没有在
	// `git.defaultProtocol` 里显式选择）。只影响 host key 失败的 hint：
	// 那种失败下必须让用户知道"ssh 不是你配的"，否则他会去翻自己的配置。
	SSHFromDefault bool
	// OutputLimit 是 stdout 的保留上限；0 表示 boundbuf.DefaultLimit。
	//
	// 诊断输出用默认 1 MiB；`ls-tree` / `cat-file` 这类**数据输出**必须显式
	// 调高，否则大树被截断成 malformed record、大 blob 被混入截断标记（2026-11-23 P2）。
	OutputLimit int
	// Policy 是权限判定器（可为 nil，表示不施加权限）。
	//
	// 它在这里做两件事，覆盖**全部** git 子进程：
	//   - `run:git`：被拒绝时根本不启动 git
	//   - `env:<NAME>`：把被拒绝的环境变量从子进程环境里剔除
	//     （不是读取它的值——ngm 依旧不解析 token）
	Policy Permissions
}

// Permissions 是 git 需要的权限判定能力。
//
// 用接口而不是直接依赖 internal/security：本包只需要这两个方法，
// 测试也能给出一个最小实现，不必构造完整的策略对象。
type Permissions interface {
	CheckRun(exe string) error
	CheckNet(host string) error
	DeniedEnvVars() []string
}

// Result 是一次 git 调用的结果。
type Result struct {
	Stdout []byte
	Stderr []byte
	// ExitCode 为进程退出码；启动失败时为 -1。
	ExitCode int
}

// DataOutputLimit 是数据型 git 输出的保留上限（与 cat-file 的单对象上限同口径）。
// 大于它的输出仍然被有界截断并显式标记，不会退回无界 Buffer。
const DataOutputLimit = 256 << 20

// Run 执行 `git <args...>` 并返回结果。
//
// 返回值约定：
//   - 启动失败（git 不存在）→ *errs.NgmError(CodeEngineNotFound)? 不——git 属于网络/操作依赖，
//     按 observability.md 归类为 Git/网络失败（exit 4），Hint 提示安装 Git。
//   - 非零退出 → *errs.NgmError(CodeGitFetch)，Message 含脱敏后的 stderr 片段
//
// 调用方若需要把特定的非零退出解释为"ref 不存在"等语义，应自行检查 Result.ExitCode——
// 本函数在非零退出时总是返回 error，以便调用链不会忽略失败。
func Run(ctx context.Context, opts Options, args ...string) (*Result, error) {
	return runGit(ctx, opts, nil, args...)
}

// RunWithStdin 与 Run 相同，但把 stdin 喂给子进程。
//
// 存在理由：批量 tree 写入需要 `update-index --index-info` / `hash-object
// --stdin-paths` 这类靠 stdin 传清单的 plumbing；不能为了它绕开 newGitCommand
// 的 `run:git` 门禁、计数与脱敏。
func RunWithStdin(ctx context.Context, opts Options, stdin []byte, args ...string) (*Result, error) {
	return runGit(ctx, opts, stdin, args...)
}

func runGit(ctx context.Context, opts Options, stdin []byte, args ...string) (*Result, error) {
	// 权限门禁在**启动之前**：拒绝 `run:git` 时不该留下任何副作用，
	// 也不该让用户从"git 失败了"去猜"其实是我的配置不允许执行它"。
	// 门禁与计数都在 newGitCommand 里（唯一的构造点）。
	cmd, cerr := newGitCommand(ctx, opts, opts.Dir, args...)
	if cerr != nil {
		return &Result{ExitCode: -1}, cerr
	}

	// 审计 C-05：通用 Run 此前用无界 bytes.Buffer 捕获输出。
	// 默认保留前 1 MiB 并在末尾标明截断；数据输出用 OutputLimit 显式调高。
	outLimit := opts.OutputLimit
	if outLimit <= 0 {
		outLimit = boundbuf.DefaultLimit
	}
	stdout, stderr := boundbuf.New(outLimit), boundbuf.New(boundbuf.DefaultLimit)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}

	err := cmd.Run()
	res := &Result{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		ExitCode: 0,
	}

	if err == nil {
		return res, nil
	}

	// 启动类错误（git 不存在或不可执行）
	var execErr *exec.Error
	if errors.As(err, &execErr) {
		return res, errs.Wrap(errs.CodeGitFetch,
			"failed to run git", NotInstalledHint, err)
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return res, errs.Wrap(errs.CodeGitFetch,
			"failed to run git", NotInstalledHint, err)
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		return res, errs.New(errs.CodeGitFetch,
			fmt.Sprintf("git %s failed (exit %d): %s",
				redact(strings.Join(args, " "), opts.Secrets),
				res.ExitCode,
				redact(trimStderr(res.Stderr), opts.Secrets)),
			hintForGitFailure(res.Stderr, args, opts.SSHFromDefault))
	}

	return res, errs.Wrap(errs.CodeGitFetch, "git invocation failed", "", err)
}

// repoLocatingEnvVars 是会把 git 从 `Options.Dir` 重定向到别处的环境变量。
//
// 为什么必须剔除：ngm 始终**显式**决定在哪个仓库里操作（mirror 的裸仓库、
// 或者根本不进仓库的 `ls-remote`）。如果用户的 shell 里残留了 GIT_DIR
// （钩子脚本、`git worktree` 会话、复杂 CI 常见），`git fetch` 会去改**另一个**
// 仓库——表现为 mirror 静默失效或数据错乱。ngm 不接受这种隐式重定向。
var repoLocatingEnvVars = map[string]bool{
	"GIT_DIR":                          true,
	"GIT_WORK_TREE":                    true,
	"GIT_INDEX_FILE":                   true,
	"GIT_OBJECT_DIRECTORY":             true,
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	"GIT_COMMON_DIR":                   true,
	"GIT_NAMESPACE":                    true,
	"GIT_PREFIX":                       true,
}

// hijackEnvVars 是"能把 git 的行为改成执行另一段程序或读写另一份配置"的变量。
//
// 它们比 GIT_DIR 一类更危险：GIT_SSH_COMMAND / GIT_ASKPASS / GIT_PAGER 可以直接
// 执行命令，GIT_CONFIG_* 能覆盖 git 读取的配置文件、把 ngm 的显式参数改成任意值。
// 继承它们等于把"ngm 决定做什么"交给调用环境。保留的通道是凭证本身
// （token / ssh-agent / credential helper）与用户自己的 ~/.gitconfig——
// 那些不在本表里，显式 deny 仍由 deny 列表处理。
var hijackEnvVars = map[string]bool{
	"GIT_SSH_COMMAND":       true,
	"GIT_SSH":               true,
	"GIT_ASKPASS":           true,
	"SSH_ASKPASS":           true,
	"GIT_EXTERNAL_DIFF":     true,
	"GIT_PROXY_COMMAND":     true,
	"GIT_PAGER":             true,
	"GIT_CONFIG":            true, // 旧版：指向配置文件
	"GIT_CONFIG_GLOBAL":     true,
	"GIT_CONFIG_SYSTEM":     true,
	"GIT_CONFIG_PARAMETERS": true,
	// 2026-11-18：以下三个同样能把"git 执行哪段程序"从 ngm 手里拿走。
	// GIT_EXEC_PATH 让 git 从指定目录加载 git-remote-https / git-upload-pack
	// 等 helper，等价于已拦截的 GIT_SSH_COMMAND；
	// LD_PRELOAD / DYLD_INSERT_LIBRARIES 更底层，可在进程启动时替换任意函数。
	"GIT_EXEC_PATH":         true,
	"LD_PRELOAD":            true,
	"DYLD_INSERT_LIBRARIES": true,
}

// hijackEnvPrefixes 是按前缀匹配的同一类变量。
//
// GIT_CONFIG_COUNT / KEY_n / VALUE_n 能把任意键值塞进 git 的配置而不需要用户
// 写文件；GIT_CONFIG_NOSYSTEM 不在表里——它只会**收紧**系统配置的读取。
var hijackEnvPrefixes = []string{"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_", "GIT_CONFIG_VALUE_"}

// buildEnv 构造子进程环境。
//
// 关键点：
//   - 继承 os.Environ()（凭证由 git 自己通过 ssh-agent / credential helper /
//     GITHUB_TOKEN 等处理，ngm 不解析、不落盘）
//   - 剔除 repoLocatingEnvVars，保证 ngm 对"在哪个仓库操作"有完全控制权
//   - 默认注入 GIT_TERMINAL_PROMPT=0，避免无 tty 时挂起
//   - 强制 LC_ALL=C / LANG=C，让 git 错误信息稳定为英文，便于测试与 Hint 匹配
func buildEnv(opts Options) []string {
	// 被 `deny: ["env:X"]` 拒绝的变量从这里**剔除**。
	//
	// 剔除而不是"读取后置空"：ngm 至今不解析 token 的内容，这条性质不能因为
	// 权限功能而破掉。用户 deny 掉 GITHUB_TOKEN 之后，git 就是收不到它——
	// 于是一次需要认证的 fetch 会失败，而失败原因由 git 自己给出。
	var deniedEnv map[string]bool
	if opts.Policy != nil {
		for _, name := range opts.Policy.DeniedEnvVars() {
			if deniedEnv == nil {
				deniedEnv = map[string]bool{}
			}
			deniedEnv[strings.ToUpper(name)] = true
		}
	}

	base := os.Environ()
	env := make([]string, 0, len(base)+len(opts.ExtraEnv)+3)
	for _, e := range base {
		name := e
		if i := strings.IndexByte(e, '='); i >= 0 {
			name = e[:i]
		}
		upper := strings.ToUpper(name)
		// Windows 环境变量名不区分大小写
		if repoLocatingEnvVars[upper] || hijackEnvVars[upper] || deniedEnv[upper] {
			continue
		}
		if hasHijackPrefix(upper) {
			continue
		}
		env = append(env, e)
	}
	if !opts.AllowPrompt {
		env = append(env, "GIT_TERMINAL_PROMPT=0")
	}
	env = append(env, "LC_ALL=C", "LANG=C")
	// ExtraEnv 与 os.Environ() 走**同一套**过滤：它是调用方（verify 的
	// GIT_NO_LAZY_FETCH 一类）追加的，但"追加"不能成为绕过 deny / hijack
	// 表的通道（2026-11-18）。需要"换一份索引"的调用方用 Options.IndexFile，
	// **不要**把 GIT_INDEX_FILE 写进 ExtraEnv——它会被这里丢掉（v0.102 的
	// `ngm modules index` 正是这么踩的）。
	for _, e := range opts.ExtraEnv {
		name := e
		if i := strings.IndexByte(e, '='); i >= 0 {
			name = e[:i]
		}
		upper := strings.ToUpper(name)
		if repoLocatingEnvVars[upper] || hijackEnvVars[upper] || deniedEnv[upper] || hasHijackPrefix(upper) {
			continue
		}
		env = append(env, e)
	}
	// IndexFile 由调用方在代码里显式给出，最后追加以覆盖继承值；它不受
	// 上面两张表约束——那两张表拦的是"外部注入"，而这是内部能力。
	if opts.IndexFile != "" {
		env = append(env, "GIT_INDEX_FILE="+opts.IndexFile)
	}
	return env
}

// hasHijackPrefix 报告大写变量名是否落在 hijackEnvPrefixes 之一。
func hasHijackPrefix(upper string) bool {
	for _, p := range hijackEnvPrefixes {
		if strings.HasPrefix(upper, p) {
			return true
		}
	}
	return false
}

// hintForGitFailure 依据 stderr 内容给出可操作建议。
//
// 覆盖 architecture/security-model.md 要求的"错误 Hint 必须指向具体凭证配置方式"。
func hintForGitFailure(stderr []byte, args []string, sshFromDefault bool) string {
	s := strings.ToLower(string(stderr))
	switch {
	// 放在**最前面**：它是最具体的一类（git 只在 ref 级锁冲突时这么写），
	// 而下面那些网络/凭证分支会把它的文案吞掉——那些形态里也常出现
	// "unable to create"/"file exists" 这类词（权限目录、ssh 临时文件）。
	//
	// 为什么不是"自动重试一次"（v0.101 的取舍，见 ADR-031）：冲突什么时候消失
	// 取决于**对手**的进度，不是我们能决定的；而一次静默重试会把"确实有两个进程
	// 在抢同一个 mirror"这件事藏起来——那正是用户需要知道的信息。
	// 实测文案（本机 git，2026-10-15）：
	//
	//	error: cannot lock ref 'refs/heads/main': Unable to create '...main.lock': File exists.
	//	Another git process seems to be running in this repository, or the lock file may be stale
	case strings.Contains(s, "cannot lock ref"),
		strings.Contains(s, "another git process seems to be running"),
		strings.Contains(s, "lock") && strings.Contains(s, "file exists"):
		return "another process is using this repository right now (git could not take the " +
			"ref lock): wait for it to finish, then re-run"
	case strings.Contains(s, "could not read username"),
		strings.Contains(s, "authentication failed"),
		strings.Contains(s, "permission denied"),
		strings.Contains(s, "access denied"),
		strings.Contains(s, "invalid username or password"):
		return "configure git credentials: use ssh-agent, `git credential` helper, " +
			"or export the host token env var (e.g. GITHUB_TOKEN). " +
			"ngm never reads or stores tokens itself"
	case strings.Contains(s, "could not resolve host"),
		strings.Contains(s, "unable to access"),
		strings.Contains(s, "connection refused"),
		strings.Contains(s, "timed out"),
		strings.Contains(s, "network is unreachable"):
		return "check network connectivity and the git host; use `--offline` only with a warm local mirror"
	case strings.Contains(s, "repository not found"),
		strings.Contains(s, "does not exist"),
		strings.Contains(s, "not a git repository"):
		return "verify the repository URL and that your account has access"
	case strings.Contains(s, "host key verification failed"):
		// 带上具体主机与可复制命令（v0.139：此前是"add the host ... (or `ssh-keyscan`)"
		// 这种要用户自己补主机的句子）。另外，若这次 ssh 是**内置默认**而不是用户配置，
		// 明确说出来——否则用户会以为"我明明没配 ssh，为什么它在用 ssh"。
		host := gitArgHost(args)
		if host == "" {
			host = "<host>"
		}
		hint := "add " + host + " to ~/.ssh/known_hosts (`ssh-keyscan -t ed25519 " + host +
			" >> ~/.ssh/known_hosts`), then re-run; or fetch over HTTPS instead by putting " +
			`{"git":{"defaultProtocol":"https"}} in ~/.ngm/config.json`
		if sshFromDefault {
			hint += "; this run used ssh because `git.defaultProtocol` is not set (it is ngm's built-in default), " +
				"not because your configuration asked for it"
		}
		return hint
	default:
		return "run the failing git command manually to inspect the cause"
	}
}

// gitArgHost 从 git 参数里取出远端主机名，供 host key 失败的 hint 拼可复制命令。
//
// 只认两种确定形态：`scheme://[user@]host[:port]/...` 与 scp 形态
// `[user@]host:path`（后者要求冒号前像主机名——含点且不含斜杠——避免把
// `src:dst` 这类 refspec 误当主机）。
func gitArgHost(args []string) string {
	for _, a := range args {
		if i := strings.Index(a, "://"); i >= 0 {
			rest := a[i+3:]
			if j := strings.Index(rest, "/"); j >= 0 {
				rest = rest[:j]
			}
			if k := strings.LastIndex(rest, "@"); k >= 0 {
				rest = rest[k+1:]
			}
			if h, _, ok := strings.Cut(rest, ":"); ok {
				rest = h
			}
			if rest != "" {
				return rest
			}
			continue
		}
		if at := strings.LastIndex(a, "@"); at >= 0 {
			hostPart := a[at+1:]
			if h, _, ok := strings.Cut(hostPart, ":"); ok && h != "" {
				return h
			}
			continue
		}
		if h, _, ok := strings.Cut(a, ":"); ok &&
			strings.Contains(h, ".") && !strings.Contains(h, "/") && !strings.Contains(h, "\\") {
			return h
		}
	}
	return ""
}

// redact 把 secrets 中的字面量替换为 "***"，并脱敏 URL userinfo。
//
// 用于避免 token 通过错误信息 / 日志泄露（security-model §"token 与凭证管理"）。
func redact(s string, secrets []string) string {
	out := redactUserInfo(s)
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		out = strings.ReplaceAll(out, sec, "***")
	}
	return out
}

// userInfoRe 匹配 `<scheme>://user[:pass]@host` 中的 userinfo 部分。
var userInfoRe = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://)[^/@\s]+@`)

// redactUserInfo 把 URL 中的 userinfo 替换为 `***@`。
//
// 例：`https://x-access-token:ghp_secret@github.com/o/r` → `https://***@github.com/o/r`
func redactUserInfo(s string) string {
	return userInfoRe.ReplaceAllString(s, "${1}***@")
}

// Redact 是 redact 的导出包装，供其他包（如 mirror）复用同一纪律。
func Redact(s string, secrets []string) string { return redact(s, secrets) }

// trimStderr 把 stderr 压缩为单行、截断到合理长度，便于放进错误消息。
func trimStderr(b []byte) string {
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "(no stderr)"
	}
	// 多行合并为 " | "，保留前若干行
	lines := strings.Split(s, "\n")
	const maxLines = 5
	if len(lines) > maxLines {
		lines = append(lines[:maxLines], "...(truncated)")
	}
	joined := strings.Join(lines, " | ")
	const maxLen = 1024
	if len(joined) > maxLen {
		joined = joined[:maxLen] + "...(truncated)"
	}
	return joined
}

// LookPath 报告 git 是否可用（供子命令在早期给出清晰错误）。
func LookPath() (string, error) {
	return exec.LookPath("git")
}
