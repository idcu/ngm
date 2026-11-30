package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// failingReader 在第 n 次读取后返回错误：用于在临时文件已创建、尚未 rename
// 的位置制造失败。
type failingReader struct{ n int }

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n > 0 {
		f.n--
		p[0] = 'x'
		return 1, nil
	}
	return 0, errors.New("read boom")
}

// TestWriteFromFailureLeavesNoTemp 钉住 v0.139 的清理契约：
// 失败路径必须把 `.ngm-*.tmp` 清掉，且不留下半成品目标文件。
//
// 这条用例同时是"删掉成功路径那次无用 Remove"的安全网：清理从无条件 defer
// 改成各错误分支显式调用之后，任何漏调都会在这里露出来。
func TestWriteFromFailureLeavesNoTemp(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "out.json")

	if err := WriteFrom(target, &failingReader{n: 3}, Perm); err == nil {
		t.Fatal("WriteFrom must fail when the reader fails")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".ngm-") && strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("failed write left a temp file behind: %s", e.Name())
		}
		if e.Name() == "out.json" {
			t.Fatal("failed write must not create the target file")
		}
	}
}

// TestWriteFromSuccessLeavesNoTemp 覆盖成功路径：内容正确，且没有临时文件残留。
func TestWriteFromSuccessLeavesNoTemp(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "lock.json")
	if err := Write(target, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "{}" {
		t.Fatalf("content = %q, err = %v", got, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("successful write must leave exactly one file, got %d", len(entries))
	}
}
