[CmdletBinding()]
param(
    [string]$OutDir = "build/dist/windows-x64",
    [string]$Version = "1.0.0",
    [string]$PortableNodeDir = "",
    [string]$MinGitDir = "",
    [switch]$SkipTests
)

$ErrorActionPreference = "Stop"
Set-StrictMode -Version Latest

$RepoRoot = Resolve-Path (Join-Path $PSScriptRoot "..\..")
Push-Location $RepoRoot
try {
    Write-Host "==> Yuanjian Windows x64 candidate packaging ($Version)"
    if (Test-Path $OutDir) {
        Remove-Item -Recurse -Force $OutDir
    }
    New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
    $Stage = Join-Path $OutDir "stage"
    New-Item -ItemType Directory -Force -Path "$Stage\pi-runner" | Out-Null

    Write-Host "==> 1/5 Build pi-runner"
    npm.cmd --prefix pi-runner ci
    if ($LASTEXITCODE -ne 0) { throw "pi-runner npm ci failed" }
    npm.cmd --prefix pi-runner run build
    if ($LASTEXITCODE -ne 0) { throw "pi-runner build failed" }

    Write-Host "==> 2/5 Build frontend"
    npm.cmd --prefix frontend ci
    if ($LASTEXITCODE -ne 0) { throw "frontend npm ci failed" }
    npm.cmd --prefix frontend run build
    if ($LASTEXITCODE -ne 0) { throw "frontend build failed" }

    if (-not $SkipTests) {
        Write-Host "==> 2.5/5 Run core tests"
        $env:CGO_ENABLED = "1"
        go vet -tags "sqlite_fts5 sqlite_json" ./...
        if ($LASTEXITCODE -ne 0) { throw "go vet failed" }
        npm.cmd --prefix pi-runner test
        if ($LASTEXITCODE -ne 0) { throw "pi-runner test failed" }
        npm.cmd --prefix frontend test
        if ($LASTEXITCODE -ne 0) { throw "frontend test failed" }
    }

    Write-Host "==> 3/5 Build statically linked yuanjian.exe"
    $env:CGO_ENABLED = "1"
    $env:CGO_LDFLAGS = "-O2 -static-libgcc -static-libstdc++ -Wl,-Bstatic -lwinpthread -Wl,-Bdynamic"
    go build -tags "production sqlite_fts5 sqlite_json" -trimpath -buildvcs=false -ldflags="-w -s -H windowsgui -X main.appVersion=$Version" -o "$Stage\yuanjian.exe" ./cmd/yuanjian
    if ($LASTEXITCODE -ne 0) { throw "go build yuanjian.exe failed" }

    Write-Host "==> 4/5 Stage pi-runner, licenses, and optional bundled Node/MinGit"
    Copy-Item "pi-runner\dist" "$Stage\pi-runner\dist" -Recurse
    Copy-Item "pi-runner\package.json" "$Stage\pi-runner\package.json"
    Copy-Item "pi-runner\package-lock.json" "$Stage\pi-runner\package-lock.json"
    Push-Location "$Stage\pi-runner"
    try {
        npm.cmd ci --omit=dev
        if ($LASTEXITCODE -ne 0) { throw "staged pi-runner npm ci --omit=dev failed" }
    } finally {
        Pop-Location
    }

    if ($PortableNodeDir -ne "") {
        if (-not (Test-Path (Join-Path $PortableNodeDir "node.exe"))) {
            throw "PortableNodeDir missing node.exe: $PortableNodeDir"
        }
        Copy-Item $PortableNodeDir "$Stage\node" -Recurse
    }
    if ($MinGitDir -ne "") {
        $hasGit = (Test-Path (Join-Path $MinGitDir "cmd\git.exe")) -or (Test-Path (Join-Path $MinGitDir "mingw64\bin\git.exe"))
        if (-not $hasGit) {
            throw "MinGitDir missing git.exe: $MinGitDir"
        }
        Copy-Item $MinGitDir "$Stage\mingit" -Recurse
    }

    Copy-Item "build\windows\THIRD_PARTY_LICENSES.txt" "$Stage\THIRD_PARTY_LICENSES.txt"

    $bundledNode = if ($PortableNodeDir -ne "") { "bundled" } else { "external (requires Node.js >= 22.19.0 on PATH or YUANJIAN_NODE)" }
    $bundledGit = if ($MinGitDir -ne "") { "bundled" } else { "external (requires Git on PATH or YUANJIAN_GIT_BIN)" }
    $manifest = [ordered]@{
        name        = "Yuanjian"
        version     = $Version
        platform    = "windows-amd64"
        built_at    = (Get-Date).ToUniversalTime().ToString("o")
        node_mode   = $bundledNode
        mingit_mode = $bundledGit
        pi_sdk      = "1.10.0"
    }
    $manifest | ConvertTo-Json -Depth 4 | Set-Content -Path "$Stage\BUNDLE_MANIFEST.json" -Encoding utf8

    # 运行自动化检包，拦截 MinGW DLL 泄漏、openCode/heldout/secrets.bin 残留
    & (Join-Path $PSScriptRoot "verify-bundle.ps1") -BundleDir $Stage

    Write-Host "==> 5/5 Archive bundle and generate SHA256SUMS.txt"
    $zipName = "yuanjian-$Version-windows-amd64.zip"
    $zipPath = Join-Path $OutDir $zipName
    & "$env:SystemRoot\System32\tar.exe" -a -cf $zipPath -C $Stage .
    if ($LASTEXITCODE -ne 0) { throw "tar archive failed" }

    $files = @(
        (Join-Path $OutDir $zipName),
        (Join-Path $Stage "yuanjian.exe")
    )
    $lines = foreach ($f in $files) {
        $rel = if ($f -eq (Join-Path $OutDir $zipName)) { $zipName } else { "stage/yuanjian.exe" }
        $hash = (Get-FileHash -Path $f -Algorithm SHA256).Hash.ToLowerInvariant()
        "$hash  $rel"
    }
    Set-Content -Path (Join-Path $OutDir "SHA256SUMS.txt") -Value ($lines -join "`n") -Encoding ascii
    Write-Host "Packaged successfully: $zipPath"
    Get-Content (Join-Path $OutDir "SHA256SUMS.txt")
} finally {
    Pop-Location
}
