#Requires -Version 5.1
[CmdletBinding()]
param(
    [switch]$Unregister,
    [ValidateSet('auto','always','manual','off')][string]$Mode = 'auto'
)
$ErrorActionPreference = 'Stop'
$exe = Join-Path $PSScriptRoot 'InfiniSession.exe'
$worker = 'Infini Remote Gemini Child Worker'
$desktop = 'Infini Remote Gemini Desktop'
$modes = [ordered]@{ $worker = '--child-worker'; $desktop = '--tray' }
foreach ($name in $modes.Keys) {
    $old = Get-ScheduledTask -TaskPath '\' -TaskName $name -ErrorAction SilentlyContinue
    if (!$old) { continue }
    if ($old.Actions.Count -ne 1 -or $old.Actions.Execute -ne $exe -or $old.Actions.Arguments -cne $modes[$name]) {
        throw "Another installation owns $name"
    }
    if ($old.State -eq 'Running') { throw 'Safely sign out the child, then exit the desktop tray first.' }
}
if ($Unregister) {
    foreach ($name in $modes.Keys) {
        Get-ScheduledTask -TaskPath '\' -TaskName $name -ErrorAction SilentlyContinue |
            Unregister-ScheduledTask -Confirm:$false
    }
    return
}
foreach ($path in @($exe, (Join-Path $PSScriptRoot 'rwd.exe'))) {
    if (!(Test-Path -LiteralPath $path -PathType Leaf)) { throw "Missing $path" }
}
$modeFile = Join-Path $PSScriptRoot 'session-mode.txt'
if ($PSBoundParameters.ContainsKey('Mode') -or !(Test-Path -LiteralPath $modeFile)) {
    Set-Content -LiteralPath $modeFile -Value $Mode.ToLowerInvariant() -Encoding ascii
}
$user = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
# Only the parent host has a logon trigger. The host starts the worker
# explicitly inside its verified child session. A tray stop stays stopped.
foreach ($name in $modes.Keys) {
    $action = New-ScheduledTaskAction -Execute $exe -Argument $modes[$name] -WorkingDirectory $PSScriptRoot
    $options = @{}
    $retry = @{}
    if ($name -eq $desktop) {
        $options.Trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
        $retry = @{ RestartCount = 3; RestartInterval = New-TimeSpan -Minutes 1 }
    }
    $settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries @retry
    Register-ScheduledTask -TaskName $name -TaskPath '\' -Action $action -Principal $principal -Settings $settings @options -Force | Out-Null
}
Start-ScheduledTask -TaskPath '\' -TaskName $desktop
