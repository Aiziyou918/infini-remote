#Requires -Version 5.1
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$PublicUrl,
    [Parameter(Mandatory)][string]$Project,
    [ValidateSet('read','write','project','full')][string]$Access = 'read',
    [string]$Directory = (Join-Path $env:LOCALAPPDATA 'InfiniRemote\Gemini'),
    [ValidateRange(1,65535)][int]$Port = 18731
)

$ErrorActionPreference = 'Stop'
$Directory = (Get-Item -LiteralPath $Directory).FullName
$Project = (Get-Item -LiteralPath $Project).FullName
if ($PublicUrl -notmatch '^https://[a-zA-Z0-9.-]+$') { throw 'Expected an HTTPS origin without a path.' }
if (!(Test-Path -LiteralPath $Project -PathType Container)) { throw 'Project directory missing.' }
$state = Join-Path $Directory 'state'
$rw = Join-Path $Directory 'rw.exe'
$launcher = Join-Path $Directory 'gemini-task.exe'
$rwd = Join-Path $Directory 'rwd.exe'
$cf = Join-Path $Directory 'cloudflared.exe'
$config = Join-Path $Directory 'tunnel.yml'
foreach ($path in @($rw,$rwd,$cf,$config,$launcher)) {
    if (!(Test-Path -LiteralPath $path -PathType Leaf)) { throw "Missing $path" }
}
& $cf tunnel --config $config ingress validate
if ($LASTEXITCODE -ne 0) { throw 'Invalid tunnel configuration' }

$user = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
$minute = New-TimeSpan -Minutes 1
$triggers = @(
    New-ScheduledTaskTrigger -AtLogOn -User $user
    New-ScheduledTaskTrigger -Once -At (Get-Date).AddMinutes(1) -RepetitionInterval $minute
)
# A repeated trigger also covers a clean exit. IgnoreNew prevents duplicate connectors.
$settings = New-ScheduledTaskSettingsSet -MultipleInstances IgnoreNew -ExecutionTimeLimit ([TimeSpan]::Zero) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable
$gateway = 'managed-gateway --listen 127.0.0.1:{0} --public-url "{1}" --local-root "{2}" --auth-dir "{3}" --access {4}' -f $Port,$PublicUrl,$Project,$state,$Access
$tunnel = 'tunnel --no-autoupdate --config "{0}" run' -f $config
$actions = [ordered]@{
    'Infini Remote Gemini Runtime' = New-ScheduledTaskAction -Execute $launcher -Argument 'managed-serve' -WorkingDirectory $Directory
    'Infini Remote Gemini Gateway' = New-ScheduledTaskAction -Execute $launcher -Argument $gateway -WorkingDirectory $Directory
    'Infini Remote Gemini Tunnel' = New-ScheduledTaskAction -Execute $launcher -Argument $tunnel -WorkingDirectory $Directory
}
foreach ($name in $actions.Keys) {
    $old = Get-ScheduledTask -TaskPath '\' -TaskName $name -ErrorAction SilentlyContinue
    $previous = switch ($name) {
        'Infini Remote Gemini Gateway' { $rw }
        'Infini Remote Gemini Runtime' { $rwd }
        'Infini Remote Gemini Tunnel' { $cf }
    }
    $allowed = @($launcher, $previous)
    if ($name -ne 'Infini Remote Gemini Tunnel') { $allowed += Join-Path $Directory 'gemini-runtime.exe' }
    if ($old -and ($old.Actions.Count -ne 1 -or $old.Actions.Execute -notin $allowed -or $old.State -eq 'Running')) {
        throw "Check the existing task before replacing it: $name"
    }
}
# Older task launchers can exit while their server keeps listening. Never
# report a successful install against a stale gateway or shared runtime.
if (Get-NetTCPConnection -LocalPort $Port -State Listen -ErrorAction SilentlyContinue | Where-Object { $_.LocalAddress -in @('127.0.0.1','0.0.0.0','::') }) {
    throw "A listener already owns port $Port. Stop the old gateway before installing."
}
$runtimePath = Join-Path $state 'rwd'
$oldRuntime = Get-CimInstance Win32_Process -Filter "Name='rwd.exe'" | Where-Object {
    $_.ExecutablePath -eq $rwd -and $_.CommandLine -match '\sserve\s' -and
        $_.CommandLine -match ([regex]::Escape($runtimePath) + '("|\s|$)')
}
if ($oldRuntime) { throw 'Wait for running jobs and shut down the existing rwd serve before installing.' }
if ($Access -eq 'full') {
    & $rwd gui-worker --install --state-dir $runtimePath
    if ($LASTEXITCODE -ne 0) { throw 'Could not register the GUI worker' }
}
foreach ($name in $actions.Keys) {
    Register-ScheduledTask -TaskName $name -Action $actions[$name] -Principal $principal -Trigger $triggers -Settings $settings -Description "Infini Remote for $PublicUrl, interactive user, retry every minute" -Force | Out-Null
    Start-ScheduledTask -TaskName $name
    if ($name -eq 'Infini Remote Gemini Gateway') {
        $ready = $false
        for ($i = 0; $i -lt 30; $i++) {
            Start-Sleep -Milliseconds 500
            $listener = Get-NetTCPConnection -LocalAddress '127.0.0.1' -LocalPort $Port -State Listen -ErrorAction SilentlyContinue
            if ($listener -and (Get-Process -Id $listener.OwningProcess).Path -eq $rw) {
                $ready = $true
                break
            }
        }
        if (!$ready) { throw 'Gateway failed to start. Check the task before starting the tunnel.' }
    }
}
Get-ScheduledTask -TaskName @($actions.Keys) | Select-Object TaskName,State
