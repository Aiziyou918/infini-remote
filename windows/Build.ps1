[CmdletBinding()]
param()
$ErrorActionPreference = 'Stop'
$root = Split-Path -Path $PSScriptRoot -Parent
$dir = Join-Path $root 'dist\windows-background-amd64'
$csc = Join-Path $env:WINDIR 'Microsoft.NET\Framework64\v4.0.30319\csc.exe'
Push-Location -LiteralPath $root
try {
    if ((go env GOOS) -ne 'windows' -or (go env GOARCH) -ne 'amd64') { throw 'Use Windows amd64 Go.' }
    $extension = Join-Path $dir 'chrome'
    New-Item -ItemType Directory -Path $extension -Force | Out-Null
    & $csc /nologo /target:winexe /platform:x64 /optimize+ /codepage:65001 /reference:Microsoft.CSharp.dll "/out:$dir\InfiniSession.exe" windows\InfiniSession.cs
    if ($LASTEXITCODE -ne 0) { throw 'InfiniSession compilation failed' }
    go build -trimpath -mod=readonly -o "$dir/" ./cmd/rw ./cmd/rwd
    if ($LASTEXITCODE -ne 0) { throw 'rw/rwd compilation failed' }
    go build -trimpath -mod=readonly -ldflags='-H windowsgui' -o "$dir/" ./cmd/infini-chrome ./cmd/gemini-task
    if ($LASTEXITCODE -ne 0) { throw 'Windows hosts compilation failed' }
    Copy-Item -LiteralPath windows\Register-Chrome.ps1 -Destination $dir
    Copy-Item -LiteralPath windows\Register-InfiniSession.ps1 -Destination $dir
    Copy-Item -LiteralPath docs\windows-background.md -Destination (Join-Path $dir 'README.md')
    $files = @('rw.exe', 'rwd.exe', 'gemini-task.exe', 'InfiniSession.exe', 'infini-chrome.exe', 'Register-Chrome.ps1', 'Register-InfiniSession.ps1', 'README.md')
    foreach ($asset in 'manifest.json','worker.js','popup.js','popup.html') {
        Copy-Item -LiteralPath (Join-Path 'windows\chrome' $asset) -Destination $extension
        $files += "chrome/$asset"
    }
    # Allowlist the package. Local registrations, browser data, and custom
    # state directories must never be included on a subsequent build.
    $archive = Join-Path $root 'dist\infini-remote-windows-background-amd64.zip'
    $hashes = foreach ($file in $files) {
        (Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $dir $file)).Hash.ToLowerInvariant() + '  ' + $file
    }
    Set-Content -LiteralPath (Join-Path $dir 'SHA256SUMS') -Value $hashes -Encoding ascii
    tar.exe -a -cf $archive -C $dir SHA256SUMS @files
    if ($LASTEXITCODE -ne 0) { throw 'Packaging failed' }
    Get-FileHash -LiteralPath $archive
} finally {
    Pop-Location
}
