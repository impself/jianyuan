[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [string]$BundleDir
)

$ErrorActionPreference = "Stop"
Set-StrictMode -Version Latest

if (-not (Test-Path $BundleDir)) {
    throw "BundleDir not found: $BundleDir"
}
$Root = (Resolve-Path $BundleDir).Path
$ExePath = Join-Path $Root "yuanjian.exe"
$RunnerEntry = Join-Path $Root "pi-runner\dist\index.js"
$LicensePath = Join-Path $Root "THIRD_PARTY_LICENSES.txt"

foreach ($required in @($ExePath, $RunnerEntry, $LicensePath)) {
    if (-not (Test-Path $required)) {
        throw "Required bundle file missing: $required"
    }
}

# 1. 严禁泄露参考源码、独立验收集、密钥文件
$forbidden = Get-ChildItem -Path $Root -Recurse -Force -ErrorAction SilentlyContinue | Where-Object {
    $_.Name -eq "openCode" -or $_.Name -eq "secrets.bin" -or $_.FullName -match "[\\/](?:openCode|eval_data[\\/]heldout)(?:[\\/]|$)"
}
if ($forbidden) {
    $paths = ($forbidden | Select-Object -First 10 -ExpandProperty FullName) -join "; "
    throw "Forbidden files detected in bundle: $paths"
}

# 2. 检查 pi-runner 精确锁定版本
$pkgLock = Get-Content (Join-Path $Root "pi-runner\package.json") -Raw | ConvertFrom-Json
$sdkVer = $pkgLock.dependencies."@earendil-works/pi-coding-agent"
if ($sdkVer -ne "1.10.0") {
    throw "Unexpected Pi SDK version in bundle: $sdkVer (want 1.10.0)"
}

# 3. 检查零外部 MinGW/GCC 运行时 DLL 依赖
$objdump = Get-Command objdump -ErrorAction SilentlyContinue
if (-not $objdump) {
    throw "objdump not found on PATH; cannot verify static DLL imports"
}
$dllLines = & $objdump.Source -p $ExePath | Select-String "DLL Name:"
$badDlls = $dllLines | Where-Object { $_.Line -match "libgcc|libstdc\+\+|libwinpthread|msys-" }
if ($badDlls) {
    throw "Unexpected MinGW runtime DLL dependencies: $($badDlls -join ', ')"
}

$exeHash = (Get-FileHash -Path $ExePath -Algorithm SHA256).Hash.ToLowerInvariant()
Write-Host "Bundle verification PASSED"
Write-Host "  Root:        $Root"
Write-Host "  Exe SHA-256: $exeHash"
Write-Host "  Pi SDK:      $sdkVer"
Write-Host "  DLL imports: $($dllLines.Count) (0 MinGW runtime DLLs)"
Write-Host "  openCode / heldout / secrets.bin: 0 hits"
