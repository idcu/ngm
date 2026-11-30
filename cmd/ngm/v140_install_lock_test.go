package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/idcu/ngm/internal/core/vendor"
	"github.com/idcu/ngm/internal/testutils"
)

// lockTestHome 把用户态目录隔离到临时 home：锁住在 `<home>/locks` 下，
// 不隔离就会在真实 ~/.ngm 里建目录、甚至和本机正在跑的 ngm 互相挡。
//
// **只改 NGM_HOME，不动 HOME**：一旦 HOME 被指到 t.TempDir()，测试里跑
// `go build`（BuildHelperBinary）会把模块缓存下载进那个临时目录，
// Linux/macOS 上 `go/pkg/mod` 是只读的（0555），`t.TempDir` 的清理会
// `unlinkat … permission denied` 而把测试判红（CI run 46459218430 实测）。
func lockTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("NGM_HOME", home)
	return home
}

// lockProject 造一个有两个 local-dir 依赖的工程（各带 256 KiB 内容）。
//
// 为什么要做大一点：并发 install 的窗口只有几十毫秒，工程太小的两次 install
// 根本不会重叠，那这条"负控"就只是在测顺序执行。
func lockProject(t *testing.T) string {
	t.Helper()
	dir := newProject(t)
	big := strings.Repeat("x", 256<<10)
	for _, n := range []string{"alpha", "beta"} {
		src := filepath.Join(dir, n)
		if err := os.MkdirAll(src, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "index.js"),
			[]byte("export const v = '"+n+"';\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "big.txt"), []byte(big), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeLocalDirManifest(t, dir, "app", "",
		`{"name":"local:alpha","ref":"auto","refType":"local-dir","sourcePath":"./alpha"},`+
			`{"name":"local:beta","ref":"auto","refType":"local-dir","sourcePath":"./beta"}`)
	return dir
}

// projectLockFile 返回该项目在当前 home 下的锁文件路径（与被测代码同一函数）。
func projectLockFile(t *testing.T, dir string) string {
	t.Helper()
	layout, err := vendor.DefaultLayout()
	if err != nil {
		t.Fatalf("layout: %v", err)
	}
	return projectLockPath(layout, dir)
}

// TestConcurrentInstallSameProjectStaysConsistent 是"两进程真并发 install 同一工程"
// 的负控：两次都必须成功退出，且磁盘上的结果必须是**一次完整安装**——lock 与
// ngm.json 仍然匹配、vendor 内容仍能过 verify、锁在结束后已释放。
func TestConcurrentInstallSameProjectStaysConsistent(t *testing.T) {
	home := lockTestHome(t)
	dir := lockProject(t)
	bin := testutils.BuildHelperBinary(t, "./cmd/ngm", "ngm")

	const rounds = 3
	for round := 0; round < rounds; round++ {
		if err := os.RemoveAll(filepath.Join(dir, "ngm.vendor")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, "ngm.lock")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}

		type result struct {
			code int
			out  string
		}
		results := make([]result, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				cmd := exec.Command(bin, "install", "--dir="+dir)
				cmd.Env = os.Environ() // t.Setenv 已经把 NGM_HOME 放进来了
				var buf bytes.Buffer
				cmd.Stdout = &buf
				cmd.Stderr = &buf
				<-start
				err := cmd.Run()
				code := 0
				if err != nil {
					var ee *exec.ExitError
					if errors.As(err, &ee) {
						code = ee.ExitCode()
					} else {
						code = -1
					}
				}
				results[i] = result{code: code, out: buf.String()}
			}(i)
		}
		close(start)
		wg.Wait()

		for i, r := range results {
			if r.code != 0 {
				t.Fatalf("round %d: process %d exited %d\n%s", round, i, r.code, r.out)
			}
		}
		// 如实记录这一轮是否真的撞上了：没撞上的轮次只证明"顺序执行也没坏"，
		// 而撞上的轮次才证明锁在起作用（-v 时可见）。
		contended := 0
		for _, r := range results {
			if strings.Contains(r.out, "waiting for another ngm install") {
				contended++
			}
		}
		t.Logf("round %d: %d/2 process(es) had to wait for the project lock", round, contended)

		// 一致性：lock 与声明仍匹配（frozen 只校验这一点，不写任何东西）
		if code, out := runCaptureCode(t, "install", "--frozen-lockfile", "--offline", "--dir="+dir); code != 0 {
			t.Fatalf("round %d: the lock written under contention does not match ngm.json (exit %d)\n%s",
				round, code, out)
		}
		// 完整性：落地内容 + lock 锚点仍能通过 verify
		if code, out := runCaptureCode(t, "verify", "--dir="+dir, "--content"); code != 0 {
			t.Fatalf("round %d: verify after concurrent install failed (exit %d)\n%s", round, code, out)
		}
		// 两个依赖都必须完整落地（不是"一个赢、另一个被删"）
		for _, n := range []string{"alpha", "beta"} {
			if _, err := os.Stat(filepath.Join(dir, "ngm.vendor", "local", n, "big.txt")); err != nil {
				t.Fatalf("round %d: %s must be fully materialized: %v", round, n, err)
			}
		}
	}
	// 锁必须已释放：留一把锁会让下一次 install 白等 StaleAfter
	entries, err := os.ReadDir(filepath.Join(home, "locks"))
	if err == nil && len(entries) != 0 {
		t.Fatalf("install must release the project lock, %d file(s) left in %s", len(entries), filepath.Join(home, "locks"))
	}
}

// TestInstallWaitsForAnExistingLock 覆盖"两个进程同时 install 时的可观察行为"：
// 后来者打印一行"在等谁"，然后继续，而不是直接失败或静默卡住。
func TestInstallWaitsForAnExistingLock(t *testing.T) {
	lockTestHome(t)
	dir := lockProject(t)
	path := projectLockFile(t, dir)

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	// 模拟另一个活着的进程持锁：内容是"我的 pid"，mtime 是现在（心跳新鲜）。
	body := `{"pid":` + strconv.Itoa(os.Getpid()) + `,"host":"test","startedAt":"` +
		time.Now().UTC().Format(time.RFC3339Nano) + `","token":"held-by-test"}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	// 300ms 后"对方"释放（删文件），install 应当在这之后接手并成功。
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = os.Remove(path)
	}()

	code, out := runCaptureCode(t, "install", "--dir="+dir)
	if code != 0 {
		t.Fatalf("install must succeed after the holder releases, exit=%d\n%s", code, out)
	}
	if !strings.Contains(out, "waiting for another ngm install") {
		t.Fatalf("the waiter must say who it is waiting for:\n%s", out)
	}
}

// TestInstallTakesOverAStaleLock 覆盖"进程崩溃留下的锁"：心跳停了超过 StaleAfter
// 之后，下一个进程接管并继续，而不是永远等一个不会回来的进程。
func TestInstallTakesOverAStaleLock(t *testing.T) {
	lockTestHome(t)
	dir := lockProject(t)
	path := projectLockFile(t, dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"pid":999999,"host":"crashed","startedAt":"2020-01-01T00:00:00Z","token":"dead"}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}

	code, out := runCaptureCode(t, "install", "--dir="+dir)
	if code != 0 {
		t.Fatalf("install must take over a stale lock, exit=%d\n%s", code, out)
	}
	if !strings.Contains(out, "taking over a stale install lock") {
		t.Fatalf("the takeover must be visible (a silent takeover hides a crashed peer):\n%s", out)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the takeover must end with the lock released, stat err=%v", err)
	}
}

// TestInstallTimesOutOnAHeldLock 覆盖等待上限：码是 4（资源类），不是 3——
// 用户没写错配置，把他引向 ngm.json 是错的指路。
func TestInstallTimesOutOnAHeldLock(t *testing.T) {
	lockTestHome(t)
	dir := lockProject(t)
	path := projectLockFile(t, dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"pid":4321,"host":"other","startedAt":"` +
		time.Now().UTC().Format(time.RFC3339Nano) + `","token":"held-forever"}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	prev := installLockTimeout
	installLockTimeout = 200 * time.Millisecond
	defer func() { installLockTimeout = prev }()

	start := time.Now()
	code, out := runCaptureCode(t, "install", "--dir="+dir)
	elapsed := time.Since(start)

	if code != 4 {
		t.Fatalf("a held lock must end as exit 4 (resource), got %d\n%s", code, out)
	}
	if !strings.Contains(out, "another ngm install has held this project's lock") {
		t.Fatalf("the error must name the blocker:\n%s", out)
	}
	if !strings.Contains(out, path) {
		t.Fatalf("the hint must point at the lock file to clean up (%s):\n%s", path, out)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("timeout must bound the wait, took %s with a 200ms timeout", elapsed)
	}
	// 失败不得改动任何状态：lock 与 vendor 都不该出现
	if _, err := os.Stat(filepath.Join(dir, "ngm.lock")); err == nil {
		t.Fatal("a timed-out install must not write ngm.lock")
	}
	if _, err := os.Stat(filepath.Join(dir, "ngm.vendor")); err == nil {
		t.Fatal("a timed-out install must not materialize ngm.vendor")
	}
}

// TestNestedInstallFailsFastWhileParentHoldsTheLock 覆盖重入：父进程持锁时拉起的
// 子进程（继承 lockHolderEnv 标记）再对同一工程 install，必须**立刻**失败并说清
// 原因，而不是对着一把永远不放的锁空等 5 分钟。
func TestNestedInstallFailsFastWhileParentHoldsTheLock(t *testing.T) {
	lockTestHome(t)
	dir := lockProject(t)

	parent, err := acquireProjectLockForTest(dir, t)
	if err != nil {
		t.Fatalf("parent lock: %v", err)
	}
	defer func() { _ = parent.Release() }()

	prev := installLockTimeout
	installLockTimeout = 5 * time.Minute // 若守卫失效，这条会以"等 5 分钟"的形式暴露
	defer func() { installLockTimeout = prev }()

	start := time.Now()
	code, out := runCaptureCode(t, "install", "--dir="+dir)
	elapsed := time.Since(start)

	if code != 4 {
		t.Fatalf("a nested install must fail with exit 4 (resource), got %d\n%s", code, out)
	}
	if !strings.Contains(out, "parent ngm process already holds") {
		t.Fatalf("the error must say the parent holds the lock:\n%s", out)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("a nested install must fail fast, took %s", elapsed)
	}
	if _, err := os.Stat(filepath.Join(dir, "ngm.lock")); err == nil {
		t.Fatal("a refused nested install must not write ngm.lock")
	}
}

// TestNestedMarkerReachesARealChildProcess 证明标记确实被**子进程**继承：
// 父进程持锁时 exec 一个真的 ngm，它必须快速失败（而不是等满超时）。
func TestNestedMarkerReachesARealChildProcess(t *testing.T) {
	lockTestHome(t)
	dir := lockProject(t)
	bin := testutils.BuildHelperBinary(t, "./cmd/ngm", "ngm")

	parent, err := acquireProjectLockForTest(dir, t)
	if err != nil {
		t.Fatalf("parent lock: %v", err)
	}
	defer func() { _ = parent.Release() }()

	cmd := exec.Command(bin, "install", "--dir="+dir)
	cmd.Env = os.Environ() // 标记在父进程环境里，子进程应当继承
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	start := time.Now()
	err = cmd.Run()
	elapsed := time.Since(start)

	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("the child must fail, got err=%v\n%s", err, buf.String())
	}
	if ee.ExitCode() != 4 {
		t.Fatalf("child exit = %d, want 4\n%s", ee.ExitCode(), buf.String())
	}
	if !strings.Contains(buf.String(), "parent ngm process already holds") {
		t.Fatalf("the child must explain the nesting:\n%s", buf.String())
	}
	if elapsed > 30*time.Second {
		t.Fatalf("the child must not wait for its parent's lock, took %s", elapsed)
	}
}

// TestMarkerForAnotherProjectDoesNotBlock 是"别误伤"的判据：
// 标记写的是**另一个工程**，本工程必须照常安装成功。
func TestMarkerForAnotherProjectDoesNotBlock(t *testing.T) {
	lockTestHome(t)
	dir := lockProject(t)
	other := t.TempDir()

	t.Setenv(lockHolderEnv, canonicalProjectPath(other))
	if code, out := runCaptureCode(t, "install", "--dir="+dir); code != 0 {
		t.Fatalf("a marker for another project must not block this one, exit=%d\n%s", code, out)
	}
}

// TestMissingMarkerKeepsTheWaitingBehaviour 是"不要用重入守卫替掉等待"的反向判据：
// 没有标记时，被占用的锁仍然走原来的等待逻辑（打印 waiting 并等到释放后成功）。
func TestMissingMarkerKeepsTheWaitingBehaviour(t *testing.T) {
	lockTestHome(t)
	dir := lockProject(t)
	path := projectLockFile(t, dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"pid":7777,"host":"other","startedAt":"` +
		time.Now().UTC().Format(time.RFC3339Nano) + `","token":"held"}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	os.Unsetenv(lockHolderEnv)
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = os.Remove(path)
	}()

	code, out := runCaptureCode(t, "install", "--dir="+dir)
	if code != 0 {
		t.Fatalf("without the marker the install must wait and then succeed, exit=%d\n%s", code, out)
	}
	if !strings.Contains(out, "waiting for another ngm install") {
		t.Fatalf("waiting must still be the behaviour when the marker is absent:\n%s", out)
	}
}

// TestInstallRestoresTheMarkerEnvironment 覆盖"标记不许泄漏"：一次普通 install
// 结束后，调用方环境里不能留下标记，否则后续安装都会被误判成嵌套。
func TestInstallRestoresTheMarkerEnvironment(t *testing.T) {
	lockTestHome(t)
	dir := lockProject(t)
	os.Unsetenv(lockHolderEnv)
	if code, out := runCaptureCode(t, "install", "--dir="+dir); code != 0 {
		t.Fatalf("install: exit=%d\n%s", code, out)
	}
	if v := os.Getenv(lockHolderEnv); v != "" {
		t.Fatalf("the lock marker must not leak into the caller's environment, got %q", v)
	}
}

// acquireProjectLockForTest 走产品同一条取锁路径（含写环境标记），
// 而不是自己拼一个锁文件——否则测的就不是"父进程"这个身份了。
func acquireProjectLockForTest(dir string, t *testing.T) (*projectLock, error) {
	t.Helper()
	env, err := newProjectEnv(dir)
	if err != nil {
		return nil, err
	}
	return acquireProjectLock(env, io.Discard)
}
