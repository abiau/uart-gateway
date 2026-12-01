param(
    [string]$Go = 'go',
    [string]$OutputDirectory
)

$ErrorActionPreference = 'Stop'
$root = Split-Path $PSScriptRoot -Parent
if (-not $OutputDirectory) {
    $OutputDirectory = Join-Path $root 'dist\uart-gateway-go-win11-x64'
}
$output = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($OutputDirectory)
if (Test-Path -LiteralPath $output) {
    throw 'Output already exists. Choose a new -OutputDirectory to preserve config and station keys.'
}
$goCommand = (Get-Command $Go -CommandType Application).Source
$parent = Split-Path $output -Parent
[void][IO.Directory]::CreateDirectory($parent)
$stage = Join-Path $parent ('.factory-go-build-' + [guid]::NewGuid().ToString('N'))
$bundle = Join-Path $stage 'bundle'
[void][IO.Directory]::CreateDirectory($bundle)
$oldOS, $oldArch, $oldCgo, $oldAMD = $env:GOOS, $env:GOARCH, $env:CGO_ENABLED, $env:GOAMD64
Push-Location (Join-Path $root 'factory-go')
try {
    $env:GOOS, $env:GOARCH, $env:CGO_ENABLED, $env:GOAMD64 = 'windows', 'amd64', '0', 'v1'
    & $goCommand build -trimpath -ldflags '-H=windowsgui -s -w' -o (Join-Path $bundle 'Start-Gateway.exe') ./cmd/start-gateway
    if ($LASTEXITCODE -ne 0) { throw 'Gateway build failed.' }
    & $goCommand build -trimpath -ldflags '-s -w' -o (Join-Path $bundle 'uart-server.exe') ./cmd/uart-server
    if ($LASTEXITCODE -ne 0) { throw 'Server build failed.' }

    Copy-Item -LiteralPath 'config.json','START-HERE.txt' -Destination $bundle
    $keys = Join-Path $bundle 'keys'
    [void][IO.Directory]::CreateDirectory($keys)
    Set-Content -LiteralPath (Join-Path $keys 'README.txt') -Value 'Place your station key and verified known_hosts here.' -Encoding ASCII

    $licenses = Join-Path $bundle 'licenses'
    [void][IO.Directory]::CreateDirectory($licenses)
    $sdk = & $goCommand env GOROOT
    if ($LASTEXITCODE -ne 0) { throw 'Cannot locate the Go runtime license.' }
    Copy-Item -LiteralPath (Join-Path $sdk 'LICENSE') -Destination (Join-Path $licenses 'go.txt')
    $modules = & $goCommand list -deps -f '{{with .Module}}{{.Path}}|{{.Dir}}{{end}}' ./cmd/start-gateway ./cmd/uart-server
    if ($LASTEXITCODE -ne 0) { throw 'Cannot list dependency license paths.' }
    foreach ($module in ($modules | Sort-Object -Unique)) {
        $name, $path = $module -split '\|', 2
        if ($path -and $name -ne 'uart-gateway/factory') {
            $license = Join-Path $path 'LICENSE'
            if (Test-Path -LiteralPath $license) {
                $label = ($name -replace '[^a-zA-Z0-9.-]', '_') + '.txt'
                Copy-Item -LiteralPath $license -Destination (Join-Path $licenses $label)
            }
        }
    }

    [IO.Directory]::Move($bundle, $output)
    Get-Item -LiteralPath $output
} finally {
    $env:GOOS, $env:GOARCH, $env:CGO_ENABLED, $env:GOAMD64 = $oldOS, $oldArch, $oldCgo, $oldAMD
    Pop-Location
    $resolved = (Resolve-Path -LiteralPath $stage).ProviderPath
    if ([IO.Path]::GetDirectoryName($resolved) -eq $parent -and
        [IO.Path]::GetFileName($resolved) -match '^\.factory-go-build-[0-9a-f]{32}$') {
        Remove-Item -LiteralPath $resolved -Recurse -Force
    }
}
