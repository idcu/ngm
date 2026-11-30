// Package proclock 提供"同一项目同一时刻只有一个 ngm 进程在改它"的跨进程互斥。
//
// 为什么需要（与 vendor/mirror.go 里"拒绝跨进程文件锁"的论证不矛盾）：mirror 与
// content store 是内容寻址的，两个进程同时写只会"一个赢、另一个复用"，最坏是有界
// 失败；而 `ngm.vendor/`、`ngm.mappings.json`、`ngm.lock` 是**单棵可变树**——两个
// install 交错执行时，A 的 cleanupStaleVendor 会按 A 读到的旧 lock 删掉 B 刚落地的
// 目录，B 随后又把 A 写的 lock 覆盖掉，结局是"两个命令都报成功，磁盘上是两份安装的
// 混合体"。这类损坏不能靠重跑修好（重跑会基于已被覆盖的 lock 继续错下去），所以
// 值得一把锁。
//
// 机制（刻意保持可移植：不碰 flock / LockFileEx，两端只有一处实现）：
//
//	获取  O_CREATE|O_EXCL 原子创建，写入 {pid, host, startedAt, token}
//	保活  持有者每 Heartbeat 刷新一次文件 mtime
//	陈旧  mtime 超过 StaleAfter 没被刷新 ⇒ 心跳停了 ⇒ 允许接管
//	等待  轮询（Poll 起、退避到 maxPoll），超过 Timeout 返回 *TimeoutError
//	释放  停心跳、核对 token、删除文件
//
// 陈旧判据刻意用"心跳停了多久"而不是"进程还在不在"：后者在 Windows 与 Unix 上
// 判定方式不同（os.FindProcess 的语义就不一致），而"活着的进程一定还在心跳"两端
// 都成立。慢但活着的进程（大仓库、慢网络）会持续刷新 mtime，不会被误接管；真正
// 冻结的进程（崩溃、被挂起）不再写盘，接管是安全的。
//
// 残余风险（如实记）：接管是 remove + create 两步，若两个等待者同时判定同一把锁
// 陈旧，最坏是其中一方删掉另一方**刚建立**的新锁——窗口在毫秒级，且只在"上一任
// 持有者已经异常退出"之后出现。本锁是协作性的，不承诺抵御恶意或被冻结后又被唤醒
// 的进程。
package proclock

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Holder 描述当前持有锁的进程。它只用于诊断："谁在挡我"必须能写进报错。
type Holder struct {
	PID       int       `json:"pid"`
	Host      string    `json:"host"`
	StartedAt time.Time `json:"startedAt"`
	// Token 是持有者身份：释放前核对它，避免删掉别人（接管者）的锁。
	Token string `json:"token"`
}

// Options 控制保活与等待的节奏。零值字段取 Default* 常量。
type Options struct {
	// Heartbeat 是持有者刷新 mtime 的间隔。
	Heartbeat time.Duration
	// StaleAfter 是"多久没心跳就允许接管"。必须显著大于 Heartbeat，
	// 否则一次 GC 停顿就会被当成崩溃。
	StaleAfter time.Duration
	// Timeout 是等待他人释放的上限；超过则返回 *TimeoutError。
	Timeout time.Duration
	// Poll 是首次轮询间隔（之后指数退避到 maxPoll）。
	Poll time.Duration
	// OnWait 在**第一次**被挡住时调用一次（调用方据此打印一行"在等谁"）。
	OnWait func(Holder)
	// OnSteal 在接管一把陈旧锁时调用（调用方据此打印警告）。
	OnSteal func(Holder, time.Duration)
}

const (
	// DefaultHeartbeat 2s：一次刷新只写 mtime，代价是一次 stat+utimes。
	DefaultHeartbeat = 2 * time.Second
	// DefaultStaleAfter 30s：15 次心跳都没来才算死。
	DefaultStaleAfter = 30 * time.Second
	// DefaultTimeout 5min：等别人让出锁的上限（串行化的等待，不是拒绝）。
	DefaultTimeout = 5 * time.Minute
	// DefaultPoll 50ms：首次轮询间隔。
	DefaultPoll = 50 * time.Millisecond
	// maxPoll 是退避上限：既不空转，也不让"对方刚放锁"多等太久。
	maxPoll = 500 * time.Millisecond
)

// TimeoutError 表示等锁超时：另一个进程一直持有它。
type TimeoutError struct {
	// Path 是锁文件路径（报错要能指名让用户手动清理）。
	Path string
	// Holder 是最后一次读到的持有者（可能为零值：锁文件不可解析）。
	Holder Holder
	// Waited 是实际等待时长。
	Waited time.Duration
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("%s: still held by pid %d on %s after %s",
		e.Path, e.Holder.PID, e.Holder.Host, e.Waited.Round(time.Second))
}

// Lock 是一把已经拿到的锁。Release 之前它一直被持有。
type Lock struct {
	path  string
	token string
	stop  chan struct{}
	done  chan struct{}
	once  sync.Once
}

// Acquire 取得 path 上的锁，必要时等待持有者释放或接管陈旧锁。
//
// path 的父目录会被创建（`~/.ngm/locks` 这类状态目录此前可能不存在）。
// 返回的错误分三类：等待超时（*TimeoutError）、接管/创建时的文件系统错误、
// 以及目录不可写。
func Acquire(path string, opt Options) (*Lock, error) {
	opt = withDefaults(opt)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}

	me := Holder{
		PID:       os.Getpid(),
		Host:      hostname(),
		StartedAt: time.Now(),
		Token:     newToken(),
	}
	start := time.Now()
	deadline := start.Add(opt.Timeout)
	poll := opt.Poll
	announced := false
	var lastHolder Holder

	for {
		created, err := create(path, me)
		if err != nil {
			return nil, err
		}
		if created {
			l := &Lock{path: path, token: me.Token, stop: make(chan struct{}), done: make(chan struct{})}
			go l.heartbeat(opt.Heartbeat)
			return l, nil
		}

		// 已被占用：先看它是不是已经不心跳了。
		prev, age, ierr := inspect(path)
		if ierr == nil {
			lastHolder = prev
			if age > opt.StaleAfter {
				if rmErr := os.Remove(path); rmErr == nil {
					if opt.OnSteal != nil {
						opt.OnSteal(prev, age)
					}
					continue // 立刻重试创建，不做等待
				}
			}
		}

		if !announced {
			announced = true
			if opt.OnWait != nil && ierr == nil {
				opt.OnWait(prev)
			}
		}

		if time.Now().After(deadline) {
			return nil, &TimeoutError{Path: path, Holder: lastHolder, Waited: time.Since(start)}
		}

		// 睡到下一次轮询，但不超过 deadline：超时的用户不该再多等一个 poll。
		sleep := poll
		if remain := time.Until(deadline); remain < sleep {
			sleep = remain
		}
		if sleep > 0 {
			time.Sleep(sleep)
		}
		poll *= 2
		if poll > maxPoll {
			poll = maxPoll
		}
	}
}

// Release 停止心跳并删除锁文件。
//
// 锁被别人接管时（我们被误判为陈旧），删除会**跳过**并返回错误：删掉接管者的锁
// 会让两个进程同时以为自己是唯一持有者，比"报告这次释放在异常中失败"坏得多。
func (l *Lock) Release() error {
	l.once.Do(func() {
		close(l.stop)
		<-l.done
	})
	h, _, err := inspect(l.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if h.Token != l.token {
		return fmt.Errorf("lock %s was taken over by pid %d; refusing to remove it", l.path, h.PID)
	}
	return os.Remove(l.path)
}

// heartbeat 周期性刷新锁文件的 mtime，向其他进程证明"我还活着"。
//
// 失败不中断安装：文件被删掉（接管）时我们无法安全地中止一次已经在写盘的 install，
// 能做的只是让 Release 如实报告。刷新失败本身不会伪造保活。
func (l *Lock) heartbeat(every time.Duration) {
	defer close(l.done)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-l.stop:
			return
		case now := <-t.C:
			_ = os.Chtimes(l.path, now, now)
		}
	}
}

// create 原子创建锁文件。第二个返回值 false 且 error 为 nil 表示"已被别人占用"。
func create(path string, h Holder) (bool, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, err
	}
	data, merr := json.Marshal(h)
	if merr == nil {
		_, merr = f.Write(append(data, '\n'))
	}
	cerr := f.Close()
	if merr != nil || cerr != nil {
		// 建了但写不进去：不能留一个空的锁文件把所有人挡在外面。
		_ = os.Remove(path)
		if merr != nil {
			return false, merr
		}
		return false, cerr
	}
	return true, nil
}

// inspect 返回锁文件的持有者与"多久没被刷新"。内容不可解析时 Holder 为零值，
// age 仍然可用（mtime 是文件系统给的，不依赖内容）。
func inspect(path string) (Holder, time.Duration, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return Holder{}, 0, err
	}
	age := time.Since(fi.ModTime())
	data, rerr := os.ReadFile(path)
	if rerr != nil {
		return Holder{}, age, nil
	}
	var h Holder
	if json.Unmarshal(data, &h) != nil {
		return Holder{}, age, nil
	}
	return h, age, nil
}

func withDefaults(o Options) Options {
	if o.Heartbeat <= 0 {
		o.Heartbeat = DefaultHeartbeat
	}
	if o.StaleAfter <= 0 {
		o.StaleAfter = DefaultStaleAfter
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	if o.Poll <= 0 {
		o.Poll = DefaultPoll
	}
	return o
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "unknown-host"
	}
	return h
}

func newToken() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 取不到随机数时退化为时间戳：token 只用于"这是不是我写的锁"，
		// 不需要密码学强度。
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
