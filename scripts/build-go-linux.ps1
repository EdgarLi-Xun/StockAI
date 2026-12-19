<#
.SYNOPSIS
    交叉编译 StockAI Linux amd64 静态二进制（stockai-server 与 stockai-hub）。
.DESCRIPTION
    纯 Go 静态编译（CGO_ENABLED=0），内嵌 modernc.org/sqlite 3.54.1 与 filippo.io/age，
    无需目标机安装 Python、gcc、libsqlite3 或外部 age 工具。
#>
[CmdletBinding()]
param(
    [string]$AppVersion = "",
    [string]$OutputDir = "",
    [string]$TargetArch = "amd64"
)

$ErrorActionPreference = "Stop"

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
$GoRootDir = Join-Path $RepoRoot "go"
if ([string]::IsNullOrWhiteSpace($AppVersion)) {
    $storeGo = Get-Content -LiteralPath (Join-Path $GoRootDir "internal\cloud\store.go") -Raw -Encoding UTF8
    if ($storeGo -match 'const\s+Version\s*=\s*"([^"]+)"') {
        $AppVersion = $Matches[1]
    } else {
        throw "无法从 go/internal/cloud/store.go 读取版本号"
    }
}
if ([string]::IsNullOrWhiteSpace($OutputDir)) {
    $OutputDir = Join-Path $RepoRoot ".tmp\go-linux"
} elseif (-not [System.IO.Path]::IsPathRooted($OutputDir)) {
    $OutputDir = [System.IO.Path]::GetFullPath((Join-Path $RepoRoot $OutputDir))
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
    throw "未找到 Go 工具链（go.exe）。"
}

$GoExe = Resolve-GoExe
$GoBinDir = Split-Path -Parent $GoExe
$env:GOROOT = Split-Path -Parent $GoBinDir
$env:PATH = "$GoBinDir;$env:PATH"
$env:CGO_ENABLED = "0"
$env:GOOS = "linux"
$env:GOARCH = $TargetArch

$GoVersionLine = (& $GoExe version).Trim()
New-Item -ItemType Directory -Force -Path $OutputDir | Out-Null

$ServerOut = Join-Path $OutputDir ("stockai-server-linux-" + $TargetArch)
$HubOut = Join-Path $OutputDir ("stockai-hub-linux-" + $TargetArch)

Write-Host "[1/2] Cross-compiling linux/$TargetArch static binaries ($GoVersionLine)..."
Push-Location $GoRootDir
try {
    & $GoExe build -trimpath -ldflags "-s -w" -o $ServerOut ./cmd/stockai-server
    if ($LASTEXITCODE -ne 0) { throw "stockai-server 交叉编译失败（exit=$LASTEXITCODE）" }

    & $GoExe build -trimpath -ldflags "-s -w" -o $HubOut ./cmd/stockai-hub
    if ($LASTEXITCODE -ne 0) { throw "stockai-hub 交叉编译失败（exit=$LASTEXITCODE）" }
} finally {
    Pop-Location
}

Write-Host "[2/2] Generating SHA-256 checksums and build manifest..."
$Artifacts = @()
foreach ($bin in @($ServerOut, $HubOut)) {
    $fi = Get-Item -LiteralPath $bin
    $hash = (Get-FileHash -LiteralPath $bin -Algorithm SHA256).Hash.ToLowerInvariant()
    $shaFile = $bin + ".sha256"
    [System.IO.File]::WriteAllText($shaFile, "$hash  $($fi.Name)`n", [System.Text.Encoding]::ASCII)
    $Artifacts += [ordered]@{
        name   = $fi.Name
        bytes  = $fi.Length
        mib    = [Math]::Round($fi.Length / 1MB, 2)
        sha256 = $hash
    }
    Write-Host ("      {0}: {1:N2} MiB ({2} bytes) sha256={3}" -f $fi.Name, ($fi.Length / 1MB), $fi.Length, $hash)
}

$Manifest = [ordered]@{
    version     = $AppVersion
    platform    = "linux/$TargetArch"
    cgo_enabled = $false
    go_version  = $GoVersionLine
    artifacts   = $Artifacts
}
$ManifestPath = Join-Path $OutputDir ("linux-" + $TargetArch + ".build.json")
[System.IO.File]::WriteAllText($ManifestPath, ($Manifest | ConvertTo-Json -Depth 4) + "`n", (New-Object System.Text.UTF8Encoding($false)))
Write-Host "DONE: $ManifestPath"
