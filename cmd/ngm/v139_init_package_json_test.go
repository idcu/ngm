package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestInitPackageJSONIsOptIn 钉住 `--with-package-json` 的边界：
//
//   - 默认产物**不变**（不写 package.json）——ngm 本身不需要它；
//   - 开关打开时写一份最小清单：name 取项目名末段、private、node 下 type=module、
//     build/verify 委托给 ngm；不写 main 与依赖（真相在 ngm.json / ngm.lock）；
//   - 已存在时**绝不覆盖**（与 src/index.ts 同一条纪律）。
func TestInitPackageJSONIsOptIn(t *testing.T) {
	t.Run("默认不写 package.json", func(t *testing.T) {
		dir := t.TempDir()
		code, out := runCaptureCode(t, "init", "github.com:my-org/app", "--dir="+dir)
		if code != 0 {
			t.Fatalf("init: exit=%d\n%s", code, out)
		}
		if _, err := os.Stat(filepath.Join(dir, "package.json")); !os.IsNotExist(err) {
			t.Fatalf("init must not write package.json by default, stat err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "src", "index.ts")); err != nil {
			t.Fatalf("the entry file must still be written: %v", err)
		}
	})

	t.Run("开关打开写最小清单", func(t *testing.T) {
		dir := t.TempDir()
		code, out := runCaptureCode(t, "init", "github.com:my-org/my-app",
			"--runtime=node", "--with-package-json", "--dir="+dir)
		if code != 0 {
			t.Fatalf("init: exit=%d\n%s", code, out)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if err != nil {
			t.Fatalf("package.json must be written with the flag: %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("package.json must be valid JSON: %v\n%s", err, raw)
		}
		if got["name"] != "my-app" {
			t.Errorf("name must be the last segment of the project name, got %v", got["name"])
		}
		if got["private"] != true {
			t.Errorf("the scaffolded package.json must be private, got %v", got["private"])
		}
		if got["type"] != "module" {
			t.Errorf("node runtime must declare type=module, got %v", got["type"])
		}
		scripts, _ := got["scripts"].(map[string]any)
		if scripts["build"] != "ngm build" || scripts["verify"] != "ngm verify" {
			t.Errorf("scripts must delegate to ngm, got %v", scripts)
		}
		if _, ok := got["main"]; ok {
			t.Error("main must not be duplicated into package.json; ngm.json owns the entry point")
		}
		if _, ok := got["dependencies"]; ok {
			t.Error("dependencies must not be duplicated into package.json; ngm.lock owns them")
		}
	})

	t.Run("已存在时不覆盖", func(t *testing.T) {
		dir := t.TempDir()
		pkg := filepath.Join(dir, "package.json")
		const mine = `{"name":"mine","version":"9.9.9","scripts":{"test":"vitest"}}`
		if err := os.WriteFile(pkg, []byte(mine), 0o644); err != nil {
			t.Fatal(err)
		}
		code, out := runCaptureCode(t, "init", "github.com:my-org/app",
			"--with-package-json", "--dir="+dir)
		if code != 0 {
			t.Fatalf("init: exit=%d\n%s", code, out)
		}
		if !strings.Contains(out, "kept") {
			t.Errorf("the output must say the file was kept:\n%s", out)
		}
		raw, err := os.ReadFile(pkg)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != mine {
			t.Fatalf("an existing package.json must never be rewritten, got %s", raw)
		}
	})
}
