# Removes the pbstui folder from the machine PATH (runs elevated from the MSI).
$dir = Join-Path $env:ProgramFiles 'pbstui'
$key = [Microsoft.Win32.Registry]::LocalMachine.OpenSubKey('SYSTEM\CurrentControlSet\Control\Session Manager\Environment', $true)
$path = [string]$key.GetValue('Path', '', 'DoNotExpandEnvironmentNames')
$parts = @($path -split ';' | Where-Object { $_ -ne $dir })
if ($parts.Count -lt @($path -split ';').Count) {
    $key.SetValue('Path', ($parts -join ';'), 'ExpandString')
    [Environment]::SetEnvironmentVariable('PBSTUI_INSTALL', $null, 'Machine')
}
$key.Close()
