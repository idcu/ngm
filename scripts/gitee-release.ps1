# scripts/gitee-release.ps1 —— gitee-release.sh 的 Windows 入口。
#
# 唯一实现是 scripts/gitee-release.sh（API 调用、校验与幂等只有一种写法）；
# 本文件只转发参数并把退出码原样传回。
#
# 用法：powershell -NoProfile -File scripts/gitee-release.ps1 -Tag v0.99.0 -Assets dist [-DryRun]
#       powershell -NoProfile -File scripts/gitee-release.ps1 -Range v0.99.0..v0.101.0 -Assets builds

[CmdletBinding()]
param(
    [string[]]$Tag = @(),
    [string]$Range,
    [string]$Assets,
    [string]$Repo,
    [string]$ApiBase,
    [string]$TargetBranch,
    [switch]$Help,
    [switch]$DryRun,
    [switch]$Force
)

$ErrorActionPreference = 'Stop'

# bash 定位规则只有一处实现：scripts/lib/find-bash.ps1（含「拒绝 WSL bash」这条纪律）。
. (Join-Path $PSScriptRoot 'lib/find-bash.ps1')

$bash = Find-Bash
if (-not $bash) {
    Write-Host "bash not found: this uploader has exactly one implementation (scripts/gitee-release.sh)."
    Write-Host "Install Git for Windows (it ships bash). Refusing to report success without running it."
    exit 2
}

$sh = Join-Path $PSScriptRoot "gitee-release.sh"
if (-not (Test-Path -LiteralPath $sh)) {
    Write-Host "missing $sh — the uploader has no implementation to delegate to."
    exit 2
}

$shArgs = @()
foreach ($t in @($Tag)) { if ($t) { $shArgs += @('--tag', $t) } }
if ($Range) { $shArgs += @('--range', $Range) }
if ($Assets) { $shArgs += @('--assets', $Assets) }
if ($Repo) { $shArgs += @('--repo', $Repo) }
if ($ApiBase) { $shArgs += @('--api-base', $ApiBase) }
if ($TargetBranch) { $shArgs += @('--target-branch', $TargetBranch) }
if ($DryRun) { $shArgs += '--dry-run' }
if ($Force) { $shArgs += '--force' }
if ($Help) { $shArgs += '--help' }

& $bash $sh @shArgs
exit $LASTEXITCODE
