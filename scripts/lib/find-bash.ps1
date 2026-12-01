# scripts/lib/find-bash.ps1 —— bash 定位规则的**唯一实现**（11 个 .ps1 入口共用）。
#
# 为什么单独成文件：这些入口此前各自抄了一份 Find-Bash，规则一改就得靠人记得改 11 处，
# 而这正是本仓库反复付过代价的"两份实现会漂移"。
#
# 规则（顺序即优先级）：
#   1. $env:NGM_BASH —— 显式指定，排第一（Git 装在非常规路径时的唯一出路）
#   2. 由 PATH 上的 git.exe **反推** Git for Windows 的 bash。PortableGit / Git for Windows
#      的布局是 <root>\cmd\git.exe 与 <root>\bin\bash.exe、<root>\usr\bin\bash.exe；
#      按这个反推比在固定盘符里猜目录可靠（本机就是 D:\os\run\git\PortableGit-*\bin\bash.exe，
#      而 Program Files 下什么都没有）。
#   3. Program Files / LOCALAPPDATA 下的常见安装点
#   4. PATH 上的 bash —— **但拒绝 WSL 的 bash**（C:\Windows\System32\bash.exe）。
#      它与 Windows 路径不互通：`D:/…` 喂进去就是 `/bin/bash: D:/…: No such file`，
#      退出码 127 看起来像"库不合规 / 版本不一致"，其实是跑错了解释器。
#      宁可明确返回 $null（调用方据此 exit 2 并说明），也不拿一个必然误判的解释器充数。
#
# 契约：返回 bash 的完整路径；找不到返回 $null。

function Test-IsWslBash {
    param([string]$Path)
    if (-not $Path) { return $false }
    $p = $Path -replace '\\', '/'
    return ($p -match '(?i)/windows/(system32|sysnative)/bash\.exe$')
}

function Find-Bash {
    if ($env:NGM_BASH) {
        if (Test-Path -LiteralPath $env:NGM_BASH) { return $env:NGM_BASH }
        Write-Host "NGM_BASH is set but does not exist: $env:NGM_BASH"
        return $null
    }

    $git = Get-Command git -ErrorAction SilentlyContinue
    if ($git -and $git.Source) {
        $gitRoot = Split-Path (Split-Path $git.Source -Parent) -Parent
        foreach ($c in @(
            (Join-Path $gitRoot 'bin\bash.exe'),
            (Join-Path $gitRoot 'usr\bin\bash.exe')
        )) {
            if ($c -and (Test-Path -LiteralPath $c)) { return $c }
        }
    }

    # 字符串拼接而非 Join-Path：Linux/macOS 上 $env:ProgramFiles 不存在，
    # Join-Path 会因 $null 抛错（$ErrorActionPreference='Stop'）。
    foreach ($c in @(
        "$env:ProgramFiles\Git\bin\bash.exe",
        "$env:ProgramFiles\Git\usr\bin\bash.exe",
        "${env:ProgramFiles(x86)}\Git\bin\bash.exe",
        "$env:LOCALAPPDATA\Programs\Git\bin\bash.exe"
    )) {
        if ($c -and (Test-Path -LiteralPath $c)) { return $c }
    }

    $cmd = Get-Command bash -ErrorAction SilentlyContinue
    if ($cmd -and -not (Test-IsWslBash $cmd.Source)) { return $cmd.Source }
    return $null
}
