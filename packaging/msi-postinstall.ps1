# Adds the pbstui folder to the machine PATH (runs elevated from the MSI).
# ponytail: assumes the default install folder; an `msiexec INSTALLFOLDER=...`
# redirect is not added, since nFPM scripts don't receive the folder.
$dir = Join-Path $env:ProgramFiles 'pbstui'
$key = [Microsoft.Win32.Registry]::LocalMachine.OpenSubKey('SYSTEM\CurrentControlSet\Control\Session Manager\Environment', $true)
# Raw value: keeps %SystemRoot%-style entries unexpanded.
$path = [string]$key.GetValue('Path', '', 'DoNotExpandEnvironmentNames')
if (($path -split ';') -notcontains $dir) {
    $key.SetValue('Path', ($path.TrimEnd(';') + ';' + $dir), 'ExpandString')
    # Tell running programs (Explorer) that the environment changed.
    [Environment]::SetEnvironmentVariable('PBSTUI_INSTALL', $null, 'Machine')
}
$key.Close()
