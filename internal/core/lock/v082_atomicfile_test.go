package lock

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// v0.82：ngm.lock 的落盘必须走 atomicfile.Write 这一条唯一实现。
//
// 本包是 0644 缺陷的**起点**：v0.66 在这里加了 Chmod，但规则同时存在于另外
// 两份逐行相同的副本里（且那两份没修），于是"修好一处"并没有修好这件事。
// 收敛到 atomicfile 之后，本文件守的是回归：lock 不得再长出第二份原子写。
//
// 牙齿：把 io.go 的 `writeFileAtomic` 改回本地实现（`os.CreateTemp` + rename）⇒
// 两条判据必红。
func TestV82LockFileUsesTheSharedAtomicWrite(t *testing.T) {
	t.Run("perm-is-shared", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX permission bits are not meaningful on Windows")
		}
		dir := t.TempDir()
		path := filepath.Join(dir, FileName)
		if err := writeFileAtomic(path, []byte("{\"version\":1}\n")); err != nil {
			t.Fatalf("writeFileAtomic: %v", err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o644 {
			t.Errorf("%s mode = %04o, want 0644 — lock 要提交进 Git、供团队共享", FileName, got)
		}
	})

	// 结构侧判据：平台无关，且在权限位无意义的 Windows 上仍然有效。
	t.Run("delegates-to-atomicfile", func(t *testing.T) {
		const src = "io.go"
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatalf("空跑保护：读不到实现文件 %s：%v", src, err)
		}
		text := string(data)
		if !strings.Contains(text, "atomicfile.Write(") {
			t.Errorf("%s 不再转调 atomicfile.Write：lock 的原子写又会有第二份实现", src)
		}
		if strings.Contains(text, "os.CreateTemp(") {
			t.Errorf("%s 出现了本地临时文件写入：本包不得再实现第二份原子写，"+
				"请改为调用 internal/core/atomicfile", src)
		}
	})

	t.Run("no-temp-residue", func(t *testing.T) {
		dir := t.TempDir()
		if err := writeFileAtomic(filepath.Join(dir, FileName), []byte("{}\n")); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".ngm-") {
				t.Errorf("原子写留下临时文件残骸：%s", e.Name())
			}
		}
	})
}
