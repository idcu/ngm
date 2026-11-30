// atomicfile — **原子写文件**的唯一实现（v0.82）。
//
// 为什么需要一个包：此前 `writeFileAtomic` 有**三份**实现，分别在
// internal/lock/io.go、internal/config/io.go、internal/mappings/schema.go。
// 它们逐行相同，差别只在临时文件前缀与错误措辞——而正是这种"只差一点"的复制，
// 让其中一份修好的东西不会传到另外两份。
//
// 现成的证据：v0.66 修了 lock 的那份（`os.CreateTemp` 建的是 0600，
// rename 之后 ngm.lock 就变成 0600，而它是要提交进 Git、供团队共享的文件）。
// **另外两份至今没有那行 Chmod** ——也就是说 `ngm.json` 与
// `ngm.mappings.json` 每次原子写之后权限都是 0600。
// 这不是"少了一处优化"，是一条**只在另外两个文件上还活着的缺陷**。
//
// 合并之后：规则一处，三个文件一起修好；`ngm sbom --out` / `ngm attest --out`
// 也走同一条路径（它们此前是直接 `os.WriteFile`，中断会留下截断文件）；
// vendor 的 copy 落地走 WriteFrom（它要保留清单里的可执行位）。
package atomicfile

import (
	"bytes"
	"io"
	"os"
	"path/filepath"

	"github.com/idcu/ngm/internal/core/errs"
)

// Perm 是原子写产出的文件权限。
//
// 为什么必须是 0644 而不是沿用 `os.CreateTemp` 的 0600：
// ngm 写的文件（ngm.json / ngm.lock / ngm.mappings.json / 导出的产物）
// 都是**要提交进 Git、供团队共享**的。0600 会让同机的其他用户与部分
// CI 缓存读不到它，而且 Git 会记录一次 mode change。
const Perm = 0o644

// Write 把 data 原子地写到 path：同目录临时文件 → 落盘 → rename。
//
// 顺序是有讲究的：
//
//  1. Chmod 必须在 rename **之前**——rename 之后改权限，会让文件
//     短暂以错误权限存在（而它已经以目标名字可见了）；
//  2. Sync 在 Close 之前——把数据推到磁盘，避免"rename 成功但内容没落盘"；
//  3. rename 是同目录内的原子替换，要么旧文件在、要么新文件在。
//
// 失败路径一定会清掉临时文件，不会留下 `.ngm-*.tmp` 残骸。
func Write(path string, data []byte) error {
	return WriteFrom(path, bytes.NewReader(data), Perm)
}

// WriteFrom 是 Write 的流式版本，并允许调用方指定权限位。
//
// 为什么需要它：vendor 的 copy 落地（`vendor.copyFile`）要保留清单里的
// 可执行位（0644 / 0755），而 `Write` 固定 0644 会把 0755 抹掉。此前那条
// 路径用 `os.OpenFile(O_TRUNC)` 直写——覆盖既有文件时 **perm 只在创建时生效**，
// 于是上游把一个文件从非可执行改成可执行，重新 install 后目标仍是旧权限。
// 统一到这里之后：内容、权限、rename 的顺序只有一份实现。
func WriteFrom(path string, src io.Reader, perm os.FileMode) error {
	// 目标已是一个**目录**时，rename 会以平台相关的错误失败，而统一的
	// "close any editor holding the file" 建议完全指错方向。用 Lstat 而不是
	// Stat：指向目录的 symlink 是"链接"这一件可替换的东西，按产物语义替换
	// 链接本身是允许的；只有真实目录才拒绝。
	if info, err := os.Lstat(path); err == nil && info.IsDir() {
		return errs.New(errs.CodeConfigInvalid,
			"cannot write "+path+": it is a directory",
			"pass a file path instead of a directory")
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".ngm-*.tmp")
	if err != nil {
		return errs.Wrap(errs.CodeConfigInvalid, "create temp file in "+dir,
			"check directory permissions", err)
	}
	tmpName := tmp.Name()
	// 失败路径显式清掉临时文件；成功路径**不**调用 Remove（v0.139）。
	//
	// 此前是一个无条件的 `defer os.Remove(tmpName)`：rename 成功后临时名已经
	// 不存在，这次调用纯属无用——而它恰好是一次 delete 系统调用。Windows 上
	// 安全软件的 minifilter（本机 `fltmc filters` 有 sysdiag / ClawFlt / ahflt）
	// 会排队处理这种 delete，实测出现过单次阻塞 8 分钟、把整个测试进程拖到超时。
	// 少一次无用调用，就少一个可能被挂起的点；清理语义不变，只是把责任放在
	// 真正出错的那些分支上。
	cleanup := func() { _ = os.Remove(tmpName) }

	if _, err := io.Copy(tmp, src); err != nil {
		tmp.Close()
		cleanup()
		return errs.Wrap(errs.CodeConfigInvalid, "write temp file", "", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		cleanup()
		return errs.Wrap(errs.CodeConfigInvalid, "set temp file permissions",
			"check permissions on the target directory", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanup()
		return errs.Wrap(errs.CodeConfigInvalid, "sync temp file", "", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return errs.Wrap(errs.CodeConfigInvalid, "close temp file", "", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return errs.Wrap(errs.CodeConfigInvalid, "replace "+path,
			"close any editor holding the file", err)
	}
	// rename 之后还要**同步目录项**（v0.106）。
	//
	// `tmp.Sync()` 只把**文件内容**推盘，不保证"这个目录里多了一个名字"也落了盘：
	// 崩溃后可能看到"内容在、文件名不在"。content store 的 publishManifest 一直在
	// 做这一步，而这里（lock / ngm.json / ngm.mappings.json / sbom / attest 的 --out）
	// 没有——差别在于后者里有两样是**要被签名或提交的证据**。
	syncDir(dir)
	return nil
}

// syncDir 是一个**可替换的接缝**，只为判据而存在：
// "目录项有没有被同步"在没有故障注入的情况下无法从外部观察到，
// 而库里起一个钩子比让判据去读源码更结实（v0.106）。
var syncDir = FsyncDir

// FsyncDir 尽力同步目录项。
//
// 错误被忽略：Windows 上对目录句柄 Sync 会返回"不支持的函数"，而那是平台能力
// 差异，不是这次写入的失败。忽略它换来的是"数据内容仍然 sync 过 + rename 仍然
// 原子"，丢掉的只是掉电窗口的一点点确定性——把整次写入判失败会让 Windows 上
// 所有写操作都失败。
//
// v0.136：vendor/content_v2.go 曾有一份逐行相同的私有实现——正是本包文件头
// 批评的"只差一点的复制"。现在两处共用这一个导出函数。
func FsyncDir(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	_ = f.Sync()
}
