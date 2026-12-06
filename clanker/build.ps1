$ErrorActionPreference = "Stop"

$repoRoot = Split-Path -Parent $PSScriptRoot
$distDir = Join-Path $repoRoot "dist"
New-Item -ItemType Directory -Force -Path $distDir | Out-Null

$targets = @(
    @{ GOOS = "windows"; GOARCH = "amd64"; Out = "muxsocks.exe" },
    @{ GOOS = "linux";   GOARCH = "amd64"; Out = "muxsocks-linux-amd64" },
    @{ GOOS = "linux";   GOARCH = "arm64"; Out = "muxsocks-linux-arm64" }
)

Push-Location $repoRoot
try {
    foreach ($t in $targets) {
        $env:CGO_ENABLED = "0"
        $env:GOOS = $t.GOOS
        $env:GOARCH = $t.GOARCH
        $outPath = Join-Path $distDir $t.Out
        Write-Host "Building $($t.GOOS)/$($t.GOARCH) -> $outPath"
        & go build -ldflags="-s -w" -o $outPath .
        if ($LASTEXITCODE -ne 0) {
            throw "go build failed for $($t.GOOS)/$($t.GOARCH)"
        }
    }
}
finally {
    Remove-Item Env:GOOS -ErrorAction SilentlyContinue
    Remove-Item Env:GOARCH -ErrorAction SilentlyContinue
    Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
    Pop-Location
}
