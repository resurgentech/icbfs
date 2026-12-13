# Installs what the test runs need on a freshly created Windows VM: Go,
# WinFsp (with its bin directory on the machine Path) and winfsp-tests,
# and the .NET SDK and llvm-mingw for native apps built on icbfs.
# Run by setup-vm.sh, over SSH, as Administrator. Safe to run again.
param(
  [Parameter(Mandatory)][string]$GoVersion,     # e.g. 1.27.3
  [Parameter(Mandatory)][string]$WinFspVersion, # the release tag, e.g. 2.1
  [Parameter(Mandatory)][string]$WinFspBuild,   # e.g. 2.1.25156
  [Parameter(Mandatory)][string]$DotnetVersion, # the SDK, e.g. 10.0.402
  [Parameter(Mandatory)][string]$LlvmMingwVersion # the release tag, e.g. 20260922
)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue' # Invoke-WebRequest is very slow with it on
$tmp = 'C:\Windows\Temp'

# $props: extra msiexec properties, e.g. 'ADDLOCAL=...'. The verbose log
# ($tmp\<file>.log) is kept for a look at what the MSI did.
function Install-Msi($url, $file, $props = '') {
  Invoke-WebRequest $url -OutFile "$tmp\$file"
  $p = Start-Process msiexec -ArgumentList "/i `"$tmp\$file`" /qn /norestart /l*v `"$tmp\$file.log`" $props" -Wait -PassThru
  if ($p.ExitCode -ne 0 -and $p.ExitCode -ne 3010) { throw "${file}: msiexec exit $($p.ExitCode)" }
}

# Defender takes a generated file of modernc.org/sqlite for malware
# (sqlite_g_*.go) and blocks the build. Keep it out of the module cache,
# the build cache and the working tree the runners copy in, but on
# everywhere else.
#
# Straight after boot Defender may not answer yet: Add-MpPreference fails
# (HRESULT 0x800106ba) and works a minute later. So each call is tried
# every 10 s for up to 2 minutes before the script gives up.
function Invoke-DefenderRetry([scriptblock]$call) {
  $deadline = (Get-Date).AddMinutes(2)
  while ($true) {
    try { & $call; return }
    catch {
      if ((Get-Date) -ge $deadline) {
        throw "Defender did not answer within 2 minutes ($call): $_"
      }
      Start-Sleep -Seconds 10
    }
  }
}
foreach ($dir in "$env:USERPROFILE\go", "$env:LOCALAPPDATA\go-build", 'C:\icbfs-test') {
  Invoke-DefenderRetry { Add-MpPreference -ExclusionPath $dir }
}
# And allow that one signature (TrojanDropper:VBS/Mikey.A!MSR), in case
# it's hit before the exclusions apply. Go remembers a blocked read in
# its build cache, so after a block: go clean -cache.
Invoke-DefenderRetry { Add-MpPreference -ThreatIDDefaultAction_Ids 2147750906 -ThreatIDDefaultAction_Actions Allow }

Install-Msi "https://go.dev/dl/go$GoVersion.windows-amd64.msi" 'go.msi'

$release = "https://github.com/winfsp/winfsp/releases/download/v$WinFspVersion"
# The 2.1.25156 MSI's features (its Feature table): F.Main and F.User (the
# core, level 1, installed by default), F.Developer (level 1000, so not
# installed by default: it carries memfs-x64.exe and the launcher entry
# HKLM\Software\WinFsp\Services\memfs64, both in one component), and
# F.KernelDeveloper and F.Cygfuse (not wanted). ADDLOCAL names the three
# wanted. On a guest with WinFsp but without F.Developer this runs the MSI
# in maintenance mode and adds the feature (ADDLOCAL on an installed
# product needs no REINSTALL, which only repairs files of features already
# there); with all three present it changes nothing and exits 0.
Install-Msi "$release/winfsp-$WinFspBuild.msi" 'winfsp.msi' 'ADDLOCAL=F.Main,F.User,F.Developer'
Invoke-WebRequest "$release/winfsp-tests-$WinFspBuild.zip" -OutFile "$tmp\winfsp-tests.zip"
Expand-Archive "$tmp\winfsp-tests.zip" -DestinationPath "$tmp\winfsp-tests" -Force

# For building native Windows programs on icbfs: the .NET SDK, and a
# MinGW C compiler for cgo.
Invoke-WebRequest https://dot.net/v1/dotnet-install.ps1 -OutFile "$tmp\dotnet-install.ps1"
& "$tmp\dotnet-install.ps1" -Version $DotnetVersion -InstallDir 'C:\Program Files\dotnet' | Out-Null
$mingw = "llvm-mingw-$LlvmMingwVersion-ucrt-x86_64"
if (-not (Test-Path "C:\$mingw")) {
  Invoke-WebRequest "https://github.com/mstorsjo/llvm-mingw/releases/download/$LlvmMingwVersion/$mingw.zip" -OutFile "$tmp\llvm-mingw.zip"
  Expand-Archive "$tmp\llvm-mingw.zip" -DestinationPath 'C:\' -Force
}

# WinFsp's installer doesn't put its bin directory on the Path, nor do
# the other two theirs.
$path = [Environment]::GetEnvironmentVariable('Path', 'Machine')
foreach ($bin in 'C:\Program Files (x86)\WinFsp\bin', 'C:\Program Files\dotnet', "C:\$mingw\bin") {
  if ($path -notlike "*$bin*") { $path = "$path;$bin" }
}
[Environment]::SetEnvironmentVariable('Path', $path, 'Machine')

# The runs of run-winfsp-tests.ps1 start WinFsp's own memfs: memfs-x64.exe
# from the newest SxS\*\bin, and the launcher's memfs64 service. Say so
# here, naming what is missing, rather than in the middle of a test run.
# The MSI is 32-bit, so its registry entry is in the 32-bit view.
$sxs = Get-ChildItem 'C:\Program Files (x86)\WinFsp\SxS' -Directory -ErrorAction SilentlyContinue | Sort-Object Name | Select-Object -Last 1
$memfs = if ($sxs) { "$($sxs.FullName)\bin\memfs-x64.exe" } else { 'C:\Program Files (x86)\WinFsp\SxS\*\bin\memfs-x64.exe' }
$missing = @()
if (-not (Test-Path $memfs)) { $missing += $memfs }
$hklm = [Microsoft.Win32.RegistryKey]::OpenBaseKey('LocalMachine', 'Registry32')
$svc = $hklm.OpenSubKey('SOFTWARE\WinFsp\Services\memfs64')
if ($null -eq $svc) { $missing += 'the launcher service HKLM\Software\WinFsp\Services\memfs64' } else { $svc.Close() }
if ($missing.Count -gt 0) { throw "WinFsp's memfs is missing (the Developer feature, F.Developer): $($missing -join '; ')" }
'installed'
