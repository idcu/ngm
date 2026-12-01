# scripts/release-notes.ps1 —— release-notes.sh 的 Windows 入口。
#
# 唯一实现是 scripts/release-notes.sh（CHANGELOG 的取段规则只有一种写法）；
# 本文件只转发参数并把退出码原样传回，避免"Windows 上取不到发布说明"。
#
# 用法：powershell -NoProfile -File scripts/release-notes.ps1 <TAG> [-Out FILE]
#   退出码：0 = 找到且非空；3 = 没有这个版本的段落。

[CmdletBinding()]
param(
    [Parameter(Position = 0, Mandatory = $true)]
    [string]$Tag,
    [string]$Out
)

$ErrorActionPreference = 'Stop'

# bash 定位规则只有一处实现：scripts/lib/find-bash.ps1（含「拒绝 WSL bash」这条纪律）。
. (Join-Path $PSScriptRoot 'lib/find-bash.ps1')

$bash = Find-Bash
if (-not $bash) {
    Write-Host "bash not found: release notes have exactly one implementation (scripts/release-notes.sh)."
    Write-Host "Install Git for Windows (it ships bash). Refusing to print an empty note as success."
    exit 2
}

$sh = Join-Path $PSScriptRoot "release-notes.sh"
if (-not (Test-Path -LiteralPath $sh)) {
    Write-Host "missing $sh — release notes have no implementation to delegate to."
    exit 2
}

$shArgs = @($Tag)
if ($Out) { $shArgs += @('--out', $Out) }

& $bash $sh @shArgs
exit $LASTEXITCODE
