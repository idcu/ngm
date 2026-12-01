# scripts/check-vendored-standard.ps1 —— 扫 vendored 产物的 Windows 入口。
#
# **唯一实现是 scripts/check-vendored-standard.sh**；本文件只是转调它
# （与 check-library-standard.ps1 同一条纪律：要检查的规则只允许有一种写法——
# 两份实现会漂移，而漂移的代价是"你以为检查过了"）。
#
# 用法：powershell -NoProfile -File scripts/check-vendored-standard.ps1 -Dir C:\src\my-app [-Strict] [-Json]
#   需要 bash（Git for Windows 自带）+ node。找不到 bash 时**明确失败**（exit 2）——
#   没有"降级成不做事"这种路径。

[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [string]$Dir,
    [switch]$Strict,
    [switch]$Json,
    # 实现支持的选项都要转发（v0.90 起有判据守着"入口不许吞参数"）：`--help` 也不例外。
    [switch]$Help
)

$ErrorActionPreference = 'Stop'

# bash 定位规则只有一处实现：scripts/lib/find-bash.ps1（含「拒绝 WSL bash」这条纪律）。
. (Join-Path $PSScriptRoot 'lib/find-bash.ps1')

$bash = Find-Bash
if (-not $bash) {
    Write-Host "bash not found: this check has exactly one implementation (scripts/check-vendored-standard.sh)."
    Write-Host "Install Git for Windows (it ships bash) or run the .sh yourself. Refusing to"
    Write-Host "report success without running the real check."
    exit 2
}

$sh = Join-Path $PSScriptRoot "check-vendored-standard.sh"
if (-not (Test-Path -LiteralPath $sh)) {
    Write-Host "missing $sh — the check has no implementation to delegate to."
    exit 2
}

if (-not (Test-Path -LiteralPath $Dir)) {
    Write-Host "no $Dir to check (nothing was checked)"
    exit 2
}
# 传绝对路径（正斜杠）：bash 的 CWD 与 PowerShell 的不一致时相对路径会错位。
$abs = ((Resolve-Path -LiteralPath $Dir).Path -replace '\\', '/')

if ($Help) {
    # `--help` 不需要目录：直接转给实现。
    & $bash $sh '--help'
    exit $LASTEXITCODE
}

$shArgs = @($abs)
if ($Strict) { $shArgs += '--strict' }
if ($Json) { $shArgs += '--json' }

& $bash $sh @shArgs
exit $LASTEXITCODE
