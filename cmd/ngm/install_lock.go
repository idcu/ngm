package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/idcu/ngm/internal/core/errs"
	"github.com/idcu/ngm/internal/core/proclock"
	"github.com/idcu/ngm/internal/core/vendor"
)

// installLockTimeout 是等待另一个 install/update 让出项目锁的上限。
//
// 是变量而不是常量：同包测试要把它压到毫秒级，否则"等锁超时"这条路径无法在没有
// 5 分钟等待的情况下被验证——一条永远不会被执行的失败分支等于没有。
var installLockTimeout = proclock.DefaultTimeout

// canonicalProjectPath 把项目目录规范化成"同一棵树的同一个名字"。
//
// 三个动作各有理由：
//   - Abs：`--dir=.` 与绝对路径必须落到同一把锁；
//   - EvalSymlinks：同一个项目经符号链接访问时不该拿到两把锁（解析失败就保留原样，
//     目录不存在时后面的读清单会给出更准确的错）；
//   - Windows 折叠大小写：同一卷上 `C:\p` 与 `c:\p` 是同一棵树；Unix 上则不是，
//     所以只在 Windows 折——在这里按 GOOS 判断是安全的，因为问的是**路径语义**，
//     不是文件系统能力。
func canonicalProjectPath(dir string) string {
	p, err := filepath.Abs(dir)
	if err != nil {
		p = dir
	}
	if real, rerr := filepath.EvalSymlinks(p); rerr == nil {
		p = real
	}
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

// projectLockPath 返回该项目在 `<home>/locks` 下的锁文件名。
//
// 用**绝对路径的摘要**而不是 manifest 的 name：名字可以改、可以在两个项目里重复，
// 而"同一棵目录树"才是互斥的真正单位。
func projectLockPath(layout vendor.Layout, projectDir string) string {
	sum := sha256.Sum256([]byte(canonicalProjectPath(projectDir)))
	return filepath.Join(layout.LockRoot(), "install-"+hex.EncodeToString(sum[:8])+".lock")
}

// lockHolderEnv 是"本项目已被某个 ngm 进程持锁"的标记。
//
// 持锁期间它被写进**本进程环境**，于是 ngm 拉起的任何子进程都会继承（git、引擎、
// 沙箱里的钩子）；子进程再对**同一个工程**跑 install/update 时据此立刻失败，而不是
// 对着自己父进程的锁空等满 5 分钟——那是一段没有信息的等待，用户只会以为工具挂了。
//
// 值是规范化后的项目绝对路径，因此"不同工程"不受影响。
const lockHolderEnv = "NGM_INSTALL_LOCK_PROJECT"

// projectLock 是 proclock.Lock 的薄包装：多一件事——释放时把上面那个标记还原。
//
// 不还原的后果很隐蔽：ngm 进程结束后标记留在用户 shell 里（若在同一进程内多次
// 调用，或测试里 dispatch 直接被调用），之后所有针对该工程的 install 都会立刻
// 失败并声称"父进程持锁"。
type projectLock struct {
	*proclock.Lock
	prev string
	had  bool
}

func (p *projectLock) Release() error {
	if p.had {
		_ = os.Setenv(lockHolderEnv, p.prev)
	} else {
		_ = os.Unsetenv(lockHolderEnv)
	}
	return p.Lock.Release()
}

// acquireProjectLock 取得"这个项目当前只能有一个 ngm 在改它"的锁。
//
// 覆盖 install 与 update：两者都会写 ngm.lock / ngm.mappings.json / ngm.vendor。
// 只读命令（verify / tree / doctor）**不取锁**——把自己挡在别人的写操作外面会让 CI
// 里的只读检查无故阻塞，而它们不写任何东西。
//
// 拿不到锁时的码是 4（资源类），不是 3：用户没有写错任何配置，3 会把他引向 ngm.json。
// 也不是 5/6：这不是引擎缺失，更不是 ngm 自己没走完。
func acquireProjectLock(env *projectEnv, stderr io.Writer) (*projectLock, error) {
	me := canonicalProjectPath(env.ProjectDir)
	if parent := strings.TrimSpace(os.Getenv(lockHolderEnv)); parent != "" &&
		canonicalProjectPath(parent) == me {
		// 立刻失败：等下去是等自己。文案要说清"这是嵌套调用"，否则用户会以为
		// 另一个无关的 ngm 卡住了。
		return nil, errs.New(errs.CodeGitFetch,
			"the parent ngm process already holds this project's install lock: "+me,
			"run `ngm install` at the top level instead of from a hook or script it runs; "+
				"an install started from inside another install on the same project can only wait on itself")
	}

	path := projectLockPath(env.Layout, env.ProjectDir)
	lk, err := proclock.Acquire(path, proclock.Options{
		Timeout: installLockTimeout,
		OnWait: func(h proclock.Holder) {
			fmt.Fprintf(stderr,
				"waiting for another ngm install to release this project (pid %d on %s, holding %s)\n",
				h.PID, h.Host, time.Since(h.StartedAt).Round(time.Second))
		},
		OnSteal: func(h proclock.Holder, age time.Duration) {
			fmt.Fprintf(stderr,
				"warning: taking over a stale install lock (pid %d on %s stopped heartbeating %s ago)\n",
				h.PID, h.Host, age.Round(time.Second))
		},
	})
	if err == nil {
		// 子进程要能看见"父进程正持锁"，所以标记写进环境而不是锁文件。
		prev, had := os.LookupEnv(lockHolderEnv)
		if serr := os.Setenv(lockHolderEnv, me); serr != nil {
			// 设不上不算致命：退化为原来的"等待"语义，只是慢一点。
			fmt.Fprintf(stderr, "warning: could not mark the install lock for child processes: %v\n", serr)
		}
		return &projectLock{Lock: lk, prev: prev, had: had}, nil
	}

	var te *proclock.TimeoutError
	if errors.As(err, &te) {
		return nil, errs.New(errs.CodeGitFetch,
			fmt.Sprintf("another ngm install has held this project's lock for %s (pid %d on %s)",
				te.Waited.Round(time.Second), te.Holder.PID, te.Holder.Host),
			"wait for it to finish; if no ngm is running there, delete "+te.Path)
	}
	return nil, errs.Wrap(errs.CodeGitFetch, "acquire the project install lock at "+path,
		"check permissions on the ngm state directory (NGM_HOME)", err)
}
