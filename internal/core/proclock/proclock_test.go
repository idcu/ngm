package proclock

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func lockPathIn(t *testing.T) string {
	t.Helper()
	// 刻意放在不存在的子目录下：Acquire 必须自己建父目录（`~/.ngm/locks` 可能没建过）。
	return filepath.Join(t.TempDir(), "locks", "install-deadbeef.lock")
}

func fastOpts() Options {
	return Options{
		Heartbeat:  20 * time.Millisecond,
		StaleAfter: 5 * time.Second,
		Timeout:    5 * time.Second,
		Poll:       10 * time.Millisecond,
	}
}

// TestAcquireRecordsHolderAndReleaseRemovesIt 是锁最基本的契约：
// 持有期间文件在、内容是"我是谁"；释放后文件消失。
func TestAcquireRecordsHolderAndReleaseRemovesIt(t *testing.T) {
	p := lockPathIn(t)
	l, err := Acquire(p, fastOpts())
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	h, age, ierr := inspect(p)
	if ierr != nil {
		t.Fatalf("inspect while held: %v", ierr)
	}
	if h.PID != os.Getpid() {
		t.Fatalf("holder pid must be ours, got %d", h.PID)
	}
	if h.Token == "" || h.StartedAt.IsZero() || h.Host == "" {
		t.Fatalf("holder must be complete for diagnostics, got %+v", h)
	}
	if age > 2*time.Second {
		t.Fatalf("a freshly created lock must look fresh, age=%s", age)
	}
	if err := l.Release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("release must remove the lock file, stat err=%v", err)
	}
}

// TestSecondAcquireWaitsForTheHolder 是"两个进程同时 install"的核心判据：
// 第二个不是失败，而是**等**——等到第一个释放后接手。
func TestSecondAcquireWaitsForTheHolder(t *testing.T) {
	p := lockPathIn(t)
	first, err := Acquire(p, fastOpts())
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	announced := make(chan Holder, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = first.Release()
	}()

	start := time.Now()
	second, err := Acquire(p, Options{
		Heartbeat:  20 * time.Millisecond,
		StaleAfter: 5 * time.Second,
		Timeout:    5 * time.Second,
		Poll:       10 * time.Millisecond,
		OnWait:     func(h Holder) { announced <- h },
	})
	waited := time.Since(start)
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	defer func() { _ = second.Release() }()
	if waited < 200*time.Millisecond {
		t.Fatalf("the second acquirer must wait for the holder, waited only %s", waited)
	}
	select {
	case h := <-announced:
		if h.PID != os.Getpid() {
			t.Fatalf("OnWait must name the blocking holder, got pid %d", h.PID)
		}
	case <-time.After(time.Second):
		t.Fatal("OnWait must fire once when blocked; the user needs to know who is holding the lock")
	}
}

// TestStaleLockIsTakenOver 覆盖"进程崩溃留下的陈旧锁"：心跳停了超过 StaleAfter，
// 下一个进程接管并继续，而不是永远卡住。
func TestStaleLockIsTakenOver(t *testing.T) {
	p := lockPathIn(t)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	ghost := Holder{PID: 999999, Host: "ghost", StartedAt: time.Now().Add(-10 * time.Minute), Token: "dead"}
	data, _ := json.Marshal(ghost)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Minute)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}

	var stolen *Holder
	l, err := Acquire(p, Options{
		Heartbeat:  20 * time.Millisecond,
		StaleAfter: 100 * time.Millisecond,
		Timeout:    3 * time.Second,
		Poll:       10 * time.Millisecond,
		OnSteal:    func(h Holder, age time.Duration) { stolen = &h },
	})
	if err != nil {
		t.Fatalf("a stale lock must be taken over, got %v", err)
	}
	defer func() { _ = l.Release() }()
	if stolen == nil {
		t.Fatal("OnSteal must fire when taking over a stale lock")
	}
	if stolen.PID != ghost.PID {
		t.Fatalf("OnSteal must report the previous holder, got pid %d", stolen.PID)
	}
	h, _, ierr := inspect(p)
	if ierr != nil || h.PID != os.Getpid() {
		t.Fatalf("after takeover the lock must belong to us, holder=%+v err=%v", h, ierr)
	}
}

// TestHeartbeatKeepsALiveHolderFromBeingStolen 是"慢 ≠ 死"的判据：
// 持有者远超 StaleAfter 仍持有，但它一直在心跳，因此**不许**被接管。
func TestHeartbeatKeepsALiveHolderFromBeingStolen(t *testing.T) {
	p := lockPathIn(t)
	first, err := Acquire(p, Options{
		Heartbeat:  30 * time.Millisecond,
		StaleAfter: 300 * time.Millisecond,
		Timeout:    time.Second,
	})
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	defer func() { _ = first.Release() }()

	time.Sleep(900 * time.Millisecond) // 3× StaleAfter：没有心跳早就该被当成陈旧的

	_, err = Acquire(p, Options{
		Heartbeat:  30 * time.Millisecond,
		StaleAfter: 300 * time.Millisecond,
		Timeout:    300 * time.Millisecond,
		Poll:       10 * time.Millisecond,
	})
	var te *TimeoutError
	if !errors.As(err, &te) {
		t.Fatalf("a heartbeating holder must not be stolen; want *TimeoutError, got %v", err)
	}
}

// TestTimeoutNamesTheHolderAndBoundsTheWait 覆盖等待上限：不给超时的话，
// 一把被冻结的锁会让 CI 永远挂着，而没人能从报错里看出该删哪个文件。
func TestTimeoutNamesTheHolderAndBoundsTheWait(t *testing.T) {
	p := lockPathIn(t)
	first, err := Acquire(p, Options{Heartbeat: 50 * time.Millisecond, StaleAfter: 10 * time.Second})
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	defer func() { _ = first.Release() }()

	start := time.Now()
	_, err = Acquire(p, Options{
		Heartbeat:  50 * time.Millisecond,
		StaleAfter: 10 * time.Second,
		Timeout:    150 * time.Millisecond,
		Poll:       10 * time.Millisecond,
	})
	elapsed := time.Since(start)

	var te *TimeoutError
	if !errors.As(err, &te) {
		t.Fatalf("want *TimeoutError, got %v", err)
	}
	if te.Holder.PID != os.Getpid() {
		t.Fatalf("the timeout must name the holder, got pid %d", te.Holder.PID)
	}
	if te.Path != p {
		t.Fatalf("the timeout must name the lock file, got %q", te.Path)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout must bound the wait, took %s for a 150ms timeout", elapsed)
	}
}

// TestReleaseRefusesWhenTheLockWasTakenOver 覆盖"被误判为陈旧"的那一侧：
// 释放时发现锁已经不是自己的，绝不能删掉接管者的锁。
func TestReleaseRefusesWhenTheLockWasTakenOver(t *testing.T) {
	p := lockPathIn(t)
	l, err := Acquire(p, fastOpts())
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	intruder := Holder{PID: 4242, Host: "other", StartedAt: time.Now(), Token: "intruder"}
	data, _ := json.Marshal(intruder)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Release(); err == nil {
		t.Fatal("releasing a lock that belongs to someone else must fail loudly")
	}
	if _, serr := os.Stat(p); serr != nil {
		t.Fatalf("the intruder's lock must survive our Release, stat err=%v", serr)
	}
}
