param([string]$Exe)
$ErrorActionPreference = 'Stop'
if (-not $Exe) { $Exe = (Get-Command yo.exe -CommandType Application).Source }
$Exe = (Resolve-Path -LiteralPath $Exe).ProviderPath
$ExeName = [System.IO.Path]::GetFileName($Exe)
$ExeBase = [regex]::Escape([System.IO.Path]::GetFileNameWithoutExtension($Exe))
$ExecPath = '"' + $Exe + '"'
$id  = [System.Security.Principal.WindowsIdentity]::GetCurrent()
$act = New-ScheduledTaskAction -Execute 'conhost.exe' -Argument "--headless $ExecPath daemon"
$trg = New-ScheduledTaskTrigger -AtLogOn -User $id.Name
$prn = New-ScheduledTaskPrincipal -UserId $id.User.Value -LogonType Interactive
$set = New-ScheduledTaskSettingsSet -MultipleInstances IgnoreNew -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -Hidden -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1)
Stop-ScheduledTask -TaskName 'yod' -ErrorAction SilentlyContinue
$isOwnDaemon = {
	$_.CommandLine -match ('^\s*"?(?:[^"]*[\\/])?' + $ExeBase + '(?:\.exe)?"?\s+daemon(?:\s|$)') -and
	(Invoke-CimMethod -InputObject $_ -MethodName GetOwnerSid -ErrorAction SilentlyContinue).Sid -eq $id.User.Value
}
$pids = @(Get-CimInstance Win32_Process -Filter ("Name='" + $ExeName.Replace('\', '\\').Replace("'", "\'") + "'") -ErrorAction SilentlyContinue |
	Where-Object $isOwnDaemon |
	Select-Object -ExpandProperty ProcessId)
if ($pids.Count -gt 0) {
	Stop-Process -Id $pids -Force -ErrorAction SilentlyContinue
	Wait-Process -Id $pids -Timeout 5 -ErrorAction SilentlyContinue
	if (Get-Process -Id $pids -ErrorAction SilentlyContinue) {
		throw "previous yod process did not exit"
	}
}
for ($i = 0; $i -lt 10; $i++) {
	$t = Get-ScheduledTask -TaskName 'yod' -ErrorAction SilentlyContinue
	if (-not $t -or $t.State -ne 'Running') { break }
	Start-Sleep -Milliseconds 500
}
$t = Get-ScheduledTask -TaskName 'yod' -ErrorAction SilentlyContinue
if ($t -and $t.State -eq 'Running') {
	throw "previous yod task did not stop"
}
Register-ScheduledTask -TaskName 'yod' -Action $act -Trigger $trg -Principal $prn -Settings $set -Force | Out-Null
Start-ScheduledTask -TaskName 'yod'
$state = (Get-ScheduledTask -TaskName 'yod').State
if ($state -notin @('Running', 'Queued')) {
	throw "yod task did not start (state: $state)"
}
