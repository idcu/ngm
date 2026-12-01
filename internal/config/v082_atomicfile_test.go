package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// v0.82：ngm.json 的落盘必须走 atomicfile.Write 这一条唯一实现。
//
// 本包此前有一份自己的 `writeFileAtomic`（`os.CreateTemp` → rename，没有 Chmod），
// 于是 `ngm.json` 每次原子写之后权限是 **0600**——而它是要提交进 Git、
// 供团队共享的文件。三份逐行相同的副本让 v0.66 在 lock 那份上的修复
// 传不过来，这就是本文件要钉住的两件事：
//
//  1. 行为侧：写出的 ngm.json 是 0644（POSIX 才可观察）；
//  2. 结构侧：本包不得再出现自己的临时文件原子写（Windows 上唯一有牙的判据）。
//
// 牙齿：把 io.go 的 `writeFileAtomic` 改回本地实现（`os.CreateTemp` + rename）⇒
// 两条判据必红。
func TestV82ProjectFileUsesTheSharedAtomicWrite(t *testing.T) {
	t.Run("perm-is-shared", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX permission bits are not meaningful on Windows")
		}
		dir := t.TempDir()
		path := filepath.Join(dir, FileName)
		if err := writeFileAtomic(path, []byte("{\"name\":\"demo\"}\n")); err != nil {
			t.Fatalf("writeFileAtomic: %v", err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o644 {
			t.Errorf("%s mode = %04o, want 0644 — ngm.json 要提交进 Git，0600 会让同机其他用户与部分 CI 缓存读不到它", FileName, got)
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
			t.Errorf("%s 不再转调 atomicfile.Write：ngm.json 的原子写又会有第二份实现", src)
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
