package mappings

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// v0.82：ngm.mappings.json 的落盘必须走 atomicfile.Write 这一条唯一实现。
//
// 本包此前那份 `writeFileAtomic` 与 config / lock 两份逐行相同、只差临时文件前缀，
// 且**没有 Chmod**——于是 `ngm.mappings.json` 写出来是 0600，而它是随仓库提交、
// 供团队与 CI 共享的键表。规则不写在第二个地方：本文件把"转调"与"0644"
// 都变成可执行判据。
//
// 牙齿：把 schema.go 的 `writeFileAtomic` 改回本地实现（`os.CreateTemp` + rename）⇒
// 两条判据必红。
func TestV82MappingsFileUsesTheSharedAtomicWrite(t *testing.T) {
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
			t.Errorf("%s mode = %04o, want 0644 — 键表要随仓库共享，0600 会让 CI 与其他用户读不到它", FileName, got)
		}
	})

	// 结构侧判据：平台无关，且在权限位无意义的 Windows 上仍然有效。
	t.Run("delegates-to-atomicfile", func(t *testing.T) {
		const src = "schema.go"
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatalf("空跑保护：读不到实现文件 %s：%v", src, err)
		}
		text := string(data)
		if !strings.Contains(text, "atomicfile.Write(") {
			t.Errorf("%s 不再转调 atomicfile.Write：mappings 的原子写又会有第二份实现", src)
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
