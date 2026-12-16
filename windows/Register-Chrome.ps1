[CmdletBinding()]
param(
    [string]$StateDir,
    [switch]$Unregister
)
$ErrorActionPreference = 'Stop'
$name = 'com.infini_remote.browser'
$key = "HKCU:\Software\Google\Chrome\NativeMessagingHosts\$name"
$manifest = Join-Path $PSScriptRoot "$name.json"
$path = Join-Path $PSScriptRoot 'infini-chrome.exe'
if ($Unregister) {
    if (Test-Path -LiteralPath $key) {
        $current = (Get-Item -LiteralPath $key).GetValue('')
        if ($current -ne $manifest) { throw 'A different copy of Infini Remote is registered.' }
        Remove-Item -LiteralPath $key
    }
    if (Test-Path -LiteralPath $manifest) { Remove-Item -LiteralPath $manifest }
    return
}
if (-not (Test-Path -LiteralPath $path -PathType Leaf)) { throw 'Run from the compiled Windows package.' }
if ($StateDir) {
    $folder = (Get-Item -LiteralPath $StateDir -ErrorAction Stop)
    if (-not $folder.PSIsContainer -or $folder.PSProvider.Name -ne 'FileSystem') { throw 'Expected an existing rwd state directory.' }
    [IO.File]::WriteAllText((Join-Path $PSScriptRoot 'state-dir.txt'), $folder.FullName)
}
$config = [ordered]@{
    name = $name
    description = 'Infini Remote background pages'
    path = $path
    type = 'stdio'
    allowed_origins = @('chrome-extension://mpnfmncdhlhhdaajobbfhhebckpmlhne/')
}
[IO.File]::WriteAllText($manifest, ($config | ConvertTo-Json))
New-Item -Path $key -Force | Out-Null
Set-Item -LiteralPath $key -Value $manifest
Write-Output ('Load this unpacked Chrome extension manually: ' + (Join-Path $PSScriptRoot 'chrome'))
