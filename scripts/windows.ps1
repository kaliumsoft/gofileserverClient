$ErrorActionPreference = 'Stop'
$base = 'kaliumdrive-windows-amd64'
Expand-Archive "dist/$base.zip" dist
$env:DRIVE_VERSION = $env:GITHUB_REF_NAME
if ($env:GITHUB_REF_TYPE -ne 'tag') { $env:DRIVE_VERSION = '0.0.0-dev' }
function Sign-DriveFile($path) {
    $result = Set-AuthenticodeSignature -FilePath $path -Certificate $cert -HashAlgorithm SHA256 -TimestampServer 'http://timestamp.digicert.com'
    if ($result.Status -ne 'Valid') { throw $result.StatusMessage }
}
if ($env:WINDOWS_PFX) {
    $cert = [Security.Cryptography.X509Certificates.X509Certificate2]::new(
        [Convert]::FromBase64String($env:WINDOWS_PFX), $env:WINDOWS_PASSWORD)
    Sign-DriveFile "dist/$base/kaliumdrive.exe"
    Sign-DriveFile "dist/$base/kaliumdrive-cli.exe"
    Compress-Archive "dist/$base" "dist/$base.zip" -Force
}
& "${env:ProgramFiles(x86)}\Inno Setup 6\ISCC.exe" packaging/windows.iss
if ($LASTEXITCODE) { throw 'Inno Setup failed' }
if ($env:WINDOWS_PFX) { Sign-DriveFile "dist/$base-setup.exe" }
$target = Join-Path $env:RUNNER_TEMP 'Drive test'
function Invoke-Setup($program, $options) {
    $process = Start-Process $program -ArgumentList "/VERYSILENT /SUPPRESSMSGBOXES /NORESTART $options" -Wait -PassThru
    if ($process.ExitCode) { throw "Setup failed with exit code $($process.ExitCode)" }
}
foreach ($pass in 1,2) {
    Invoke-Setup "dist/$base-setup.exe" "/CURRENTUSER /DIR=`"$target`""
    & "$target/kaliumdrive-cli.exe" help
    if ($LASTEXITCODE -or !(Test-Path "$target/kaliumdrive.exe")) { throw 'Installed app check failed' }
}
Invoke-Setup "$target/unins000.exe" ''
if (Test-Path "$target/kaliumdrive.exe") { throw 'Uninstall failed' }
