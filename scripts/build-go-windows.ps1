<#
.SYNOPSIS
    构建 StockAI Go + Wails v2 Windows 桌面版及 Inno Setup 6 安装包。
.DESCRIPTION
    零 Python、零 PySide6/Qt WebEngine、零 pandas/V8、零外部 age.exe 依赖。
    复用既有 scripts/desktop.iss（同一 AppId，支持覆盖升级且不触碰工作区数据）。
#>
[CmdletBinding()]
param(
    [string]$AppVersion = "",
    [string]$OutputDir = "",
    [string]$StageDir = "",
    [switch]$SkipFrontend,
    [switch]$SkipInstaller,
    [switch]$IncludeServerTools
)

$ErrorActionPreference = "Stop"

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
$GoRootDir = Join-Path $RepoRoot "go"
$FrontendDir = Join-Path $RepoRoot "frontend"
$FrontendDist = Join-Path $FrontendDir "dist-public"

if ([string]::IsNullOrWhiteSpace($AppVersion)) {
    $storeGo = Get-Content -LiteralPath (Join-Path $GoRootDir "internal\cloud\store.go") -Raw -Encoding UTF8
    if ($storeGo -match 'const\s+Version\s*=\s*"([^"]+)"') {
        $AppVersion = $Matches[1]
    } else {
        throw "无法从 go/internal/cloud/store.go 读取版本号"
    }
}

if ([string]::IsNullOrWhiteSpace($OutputDir)) {
    $OutputDir = Join-Path $RepoRoot ".tmp\go-release"
} elseif (-not [System.IO.Path]::IsPathRooted($OutputDir)) {
    $OutputDir = [System.IO.Path]::GetFullPath((Join-Path $RepoRoot $OutputDir))
}
if ([string]::IsNullOrWhiteSpace($StageDir)) {
    $StageDir = Join-Path $OutputDir "stage\StockAI"
} elseif (-not [System.IO.Path]::IsPathRooted($StageDir)) {
    $StageDir = [System.IO.Path]::GetFullPath((Join-Path $RepoRoot $StageDir))
}

function Resolve-GoExe {
    $cmd = Get-Command go -ErrorAction SilentlyContinue
    if ($cmd -and (Test-Path -LiteralPath $cmd.Source -PathType Leaf)) {
        return $cmd.Source
    }
    $candidates = @()
    if (-not [string]::IsNullOrWhiteSpace($env:GOROOT)) {
        $candidates += (Join-Path $env:GOROOT "bin\go.exe")
    }
    $candidates += "C:\Program Files\Go\bin\go.exe"
    foreach ($c in $candidates) {
        if ($c -and (Test-Path -LiteralPath $c -PathType Leaf)) {
            return $c
        }
    }
    throw "未找到 Go 工具链（go.exe），请安装 Go 1.24+ 或设置 GOROOT。"
}

function Resolve-ISCC {
    $candidates = @()
    if (-not [string]::IsNullOrWhiteSpace($env:INNO_SETUP_COMPILER)) {
        $candidates += $env:INNO_SETUP_COMPILER
    }
    if (-not [string]::IsNullOrWhiteSpace($env:LOCALAPPDATA)) {
        $candidates += (Join-Path $env:LOCALAPPDATA "Programs\Inno Setup 6\ISCC.exe")
    }
    $candidates += "C:\Program Files (x86)\Inno Setup 6\ISCC.exe"
    $candidates += "C:\Program Files\Inno Setup 6\ISCC.exe"
    foreach ($c in $candidates) {
        if ($c -and (Test-Path -LiteralPath $c -PathType Leaf)) {
            return $c
        }
    }
    throw "缺少 Inno Setup 6 编译器 ISCC.exe，可设置 INNO_SETUP_COMPILER 或加 -SkipInstaller 仅生成免安装目录。"
}

$GoExe = Resolve-GoExe
$GoBinDir = Split-Path -Parent $GoExe
$env:GOROOT = Split-Path -Parent $GoBinDir
$env:PATH = "$GoBinDir;$env:PATH"
$env:CGO_ENABLED = "0"
$env:GOOS = "windows"
$env:GOARCH = "amd64"

$GoVersionLine = (& $GoExe version).Trim()
Write-Host "[1/5] Go toolchain: $GoVersionLine (CGO_ENABLED=0)"

if (-not $SkipFrontend) {
    Write-Host "[2/5] Building frontend (npm run build:public)..."
    Push-Location $FrontendDir
    try {
        & npm.cmd run build:public
        if ($LASTEXITCODE -ne 0) {
            throw "前端构建失败（exit=$LASTEXITCODE）"
        }
    } finally {
        Pop-Location
    }
} else {
    Write-Host "[2/5] Skipping frontend build (-SkipFrontend)"
}

$FrontendIndex = Join-Path $FrontendDist "index.html"
if (-not (Test-Path -LiteralPath $FrontendIndex -PathType Leaf)) {
    throw "缺少已构建的前端入口：$FrontendIndex"
}

New-Item -ItemType Directory -Force -Path $OutputDir | Out-Null
if (Test-Path -LiteralPath $StageDir) {
    Remove-Item -LiteralPath $StageDir -Recurse -Force
}
New-Item -ItemType Directory -Force -Path $StageDir | Out-Null

$DesktopExe = Join-Path $StageDir "StockAI.exe"
$IconFile = Join-Path $GoRootDir "cmd\stockai-desktop\icons\StockAI.ico"
if (-not (Test-Path -LiteralPath $IconFile -PathType Leaf)) {
    $FallbackIcon = Join-Path $RepoRoot ".tmp\exe-build\StockAI.ico"
    if (Test-Path -LiteralPath $FallbackIcon -PathType Leaf) {
        $IconFile = $FallbackIcon
    } else {
        throw "缺少应用图标：$IconFile"
    }
}

$EmbeddedRoot = Join-Path $GoRootDir "cmd\stockai-desktop\embedded"
$SysoPath = Join-Path $GoRootDir "cmd\stockai-desktop\rsrc_windows_amd64.syso"
if (Test-Path -LiteralPath $EmbeddedRoot) { Remove-Item -LiteralPath $EmbeddedRoot -Recurse -Force }
if (Test-Path -LiteralPath $SysoPath) { Remove-Item -LiteralPath $SysoPath -Force }

Write-Host "[3/5] Embedding frontend/config, generating PE resources (icon + version), and compiling StockAI.exe..."
New-Item -ItemType Directory -Force -Path (Join-Path $EmbeddedRoot "dist-public"), (Join-Path $EmbeddedRoot "config") | Out-Null
Copy-Item -Path (Join-Path $FrontendDist "*") -Destination (Join-Path $EmbeddedRoot "dist-public") -Recurse -Force
Copy-Item -LiteralPath (Join-Path $RepoRoot "config\assistant-knowledge.json") -Destination (Join-Path $EmbeddedRoot "config\assistant-knowledge.json") -Force

Push-Location $GoRootDir
try {
    & $GoExe run ./tools/gen-winres -icon $IconFile -out $SysoPath -version $AppVersion
    if ($LASTEXITCODE -ne 0) {
        throw "生成 Windows PE 资源（图标/版本）失败（exit=$LASTEXITCODE）"
    }
    & $GoExe build -tags "desktop,production,embed_dist" -trimpath -ldflags "-s -w -H windowsgui" -o $DesktopExe ./cmd/stockai-desktop
    if ($LASTEXITCODE -ne 0) {
        throw "StockAI.exe 编译失败（exit=$LASTEXITCODE）"
    }
    if ($IncludeServerTools) {
        $ServerExe = Join-Path $OutputDir "stockai-server-windows-amd64.exe"
        $HubExe = Join-Path $OutputDir "stockai-hub-windows-amd64.exe"
        & $GoExe build -trimpath -ldflags "-s -w" -o $ServerExe ./cmd/stockai-server
        if ($LASTEXITCODE -ne 0) { throw "stockai-server.exe 编译失败（exit=$LASTEXITCODE）" }
        & $GoExe build -trimpath -ldflags "-s -w" -o $HubExe ./cmd/stockai-hub
        if ($LASTEXITCODE -ne 0) { throw "stockai-hub.exe 编译失败（exit=$LASTEXITCODE）" }
    }
} finally {
    Pop-Location
    if (Test-Path -LiteralPath $EmbeddedRoot) { Remove-Item -LiteralPath $EmbeddedRoot -Recurse -Force -ErrorAction SilentlyContinue }
    if (Test-Path -LiteralPath $SysoPath) { Remove-Item -LiteralPath $SysoPath -Force -ErrorAction SilentlyContinue }
}

Write-Host "[4/5] Staging self-contained desktop bundle (embedded frontend/config, zero loose assets)..."
$ReleaseRootSrc = Join-Path $RepoRoot "config\release-root.json"
if (Test-Path -LiteralPath $ReleaseRootSrc -PathType Leaf) {
    $StageConfig = Join-Path $StageDir "config"
    New-Item -ItemType Directory -Force -Path $StageConfig | Out-Null
    Copy-Item -LiteralPath $ReleaseRootSrc -Destination (Join-Path $StageConfig "release-root.json") -Force
}

$StagedFiles = Get-ChildItem -LiteralPath $StageDir -Recurse -File
$StagedCount = $StagedFiles.Count
$StagedBytes = ($StagedFiles | Measure-Object -Property Length -Sum).Sum
$DesktopExeBytes = (Get-Item -LiteralPath $DesktopExe).Length
Write-Host ("      Staged: {0} files, {1:N2} MiB ({2} bytes); StockAI.exe = {3:N2} MiB" -f $StagedCount, ($StagedBytes / 1MB), $StagedBytes, ($DesktopExeBytes / 1MB))

$CoreVersion = ($AppVersion -split "-")[0]
$VersionInfo = "$CoreVersion.0"
$SetupPath = Join-Path $OutputDir ("StockAI-" + $AppVersion + "-Setup.exe")

$InstallerBytes = 0
$InstallerSha256 = ""

if (-not $SkipInstaller) {
    $IsccExe = Resolve-ISCC
    Write-Host "[5/5] Building Inno Setup 6 installer via $IsccExe..."
    $IssFile = Join-Path $RepoRoot "scripts\desktop.iss"
    & $IsccExe "/DAppVersion=$AppVersion" "/DVersionInfo=$VersionInfo" "/DSourceDir=$StageDir" "/DOutputDir=$OutputDir" "/DIconFile=$IconFile" $IssFile
    if ($LASTEXITCODE -ne 0) {
        throw "Inno Setup 编译失败（exit=$LASTEXITCODE）"
    }
    if (-not (Test-Path -LiteralPath $SetupPath -PathType Leaf)) {
        throw "安装包未生成：$SetupPath"
    }
    $InstallerBytes = (Get-Item -LiteralPath $SetupPath).Length
    $InstallerSha256 = (Get-FileHash -LiteralPath $SetupPath -Algorithm SHA256).Hash.ToLowerInvariant()
    $ShaFile = $SetupPath + ".sha256"
    $ShaLine = "$InstallerSha256  $(Split-Path -Leaf $SetupPath)`n"
    [System.IO.File]::WriteAllText($ShaFile, $ShaLine, [System.Text.Encoding]::ASCII)

    $FrontendHash = (Get-FileHash -LiteralPath $FrontendIndex -Algorithm SHA256).Hash.ToLowerInvariant()
    $Manifest = [ordered]@{
        version                      = $AppVersion
        platform                     = "Windows x64"
        runtime                      = "Go + Wails v2 (WebView2)"
        single_file                  = $false
        installer                    = $true
        install_dir                  = "%LOCALAPPDATA%\Programs\StockAI"
        sha256                       = $InstallerSha256
        bytes                        = $InstallerBytes
        staged_files                 = $StagedCount
        staged_bytes                 = $StagedBytes
        desktop_exe_bytes            = $DesktopExeBytes
        go_version                   = $GoVersionLine
        entry                        = "go/cmd/stockai-desktop"
        frontend_sha256              = $FrontendHash
        personal_data_included       = $false
        requires_python_installation = $false
        requires_node_installation   = $false
        requires_webview2_runtime    = $true
    }
    $ManifestPath = $SetupPath + ".build.json"
    $ManifestJson = $Manifest | ConvertTo-Json -Depth 4
    [System.IO.File]::WriteAllText($ManifestPath, $ManifestJson + "`n", (New-Object System.Text.UTF8Encoding($false)))

    Write-Host ("DONE: {0} ({1:N2} MiB, sha256={2})" -f $SetupPath, ($InstallerBytes / 1MB), $InstallerSha256)
} else {
    Write-Host "[5/5] Skipping Inno Setup packaging (-SkipInstaller)"
}
