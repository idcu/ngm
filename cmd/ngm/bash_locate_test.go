package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// findBash 找**能看见本机路径的 POSIX bash**；找不到就响亮地跳过。
//
// 查找顺序（与 scripts/lib/find-bash.ps1 同一条规则，两处必须一起改）：
//  1. $NGM_BASH —— 显式指定，排第一（Git 装在非常规路径时的唯一出路）
//  2. 由 PATH 上的 git.exe 反推 Git for Windows 的 bash：PortableGit / Git for Windows
//     的布局是 <root>/cmd/git.exe 与 <root>/bin/bash.exe、<root>/usr/bin/bash.exe。
//     按这个反推比在固定盘符里猜目录可靠——本机就是
//     D:\os\run\git\PortableGit-2.53.0.2-64-bit\bin\bash.exe，而 Program Files 下什么都没有。
//  3. Program Files / LOCALAPPDATA 下的常见安装点
//  4. PATH 上的 bash —— **但拒绝 WSL 的 C:\Windows\System32\bash.exe**
//
// 第 4 条那个"拒绝"是这份实现的存在理由：装了 WSL 的机器上 PATH 里的 `bash` 就是
// System32 下那个，它把 Windows 路径当普通字符串——`D:/…` 喂进去得到
// `/bin/bash: D:/…: No such file or directory`（exit 127）。25 条"跑脚本"的判据
// 因此在 Windows 上整片变红，而红的理由与代码无关；WSL 每次启动还要十几秒
// （实测同一条用例从 7 秒涨到 94 秒，整包跑不完 10 分钟默认超时）。
//
// **宁可跳过也不跑错解释器**：跳过是响亮的（t.Skip 会在输出里点名），
// 而"跑错了解释器"会被读成"库不合规 / 版本不一致"，那才是真正的损失。
func findBash(t *testing.T) string {
	t.Helper()
	if v := os.Getenv("NGM_BASH"); v != "" {
		if _, err := os.Stat(v); err != nil {
			t.Fatalf("NGM_BASH is set but does not exist: %s", v)
		}
		return v
	}
	if runtime.GOOS == "windows" {
		if git, err := exec.LookPath("git"); err == nil {
			gitRoot := filepath.Dir(filepath.Dir(git)) // <root>\cmd\git.exe → <root>
			for _, c := range []string{
				filepath.Join(gitRoot, "bin", "bash.exe"),
				filepath.Join(gitRoot, "usr", "bin", "bash.exe"),
			} {
				if _, err := os.Stat(c); err == nil {
					return c
				}
			}
		}
		for _, base := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LOCALAPPDATA")} {
			if base == "" {
				continue
			}
			for _, c := range []string{
				filepath.Join(base, "Git", "bin", "bash.exe"),
				filepath.Join(base, "Git", "usr", "bin", "bash.exe"),
				filepath.Join(base, "Programs", "Git", "bin", "bash.exe"),
			} {
				if _, err := os.Stat(c); err == nil {
					return c
				}
			}
		}
	}
	if p, err := exec.LookPath("bash"); err == nil && !isWSLBash(p) {
		return p
	}
	t.Skip("this net needs a POSIX bash that can see local paths (Git for Windows ships one); " +
		"PATH `bash` on Windows is usually WSL's System32\\bash.exe, which cannot read D:/... paths — " +
		"set NGM_BASH=<path to git bash> to point at one. Skipping is loud on purpose")
	return ""
}

// isWSLBash 判掉 WSL 的解释器：它不能用来跑本仓库的脚本（见 findBash 注释）。
func isWSLBash(path string) bool {
	p := strings.ToLower(filepath.ToSlash(path))
	return strings.HasSuffix(p, "/windows/system32/bash.exe") ||
		strings.HasSuffix(p, "/windows/sysnative/bash.exe")
}
