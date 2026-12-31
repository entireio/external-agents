# Removes everything that test-devin.ps1 made: the folder, and Devin's sign-in and data
# if Devin wasn't on this PC before.
& {
  $root = Join-Path $env:USERPROFILE 'entire-devin-test'
  $marker = Join-Path $root 'made-by-the-entire-test.json'
  if (-not (Test-Path -LiteralPath $marker)) { Write-Host "Nothing to remove: $root isn't from this test."; return }
  $before = Get-Content -LiteralPath $marker -Raw | ConvertFrom-Json
  Set-Location $env:USERPROFILE
  $devin = Get-ChildItem -Path (Join-Path $root 'devin-*\bin\devin.exe') -ErrorAction SilentlyContinue | Select-Object -First 1
  if ($devin -and -not $before.appData) {
    & $devin.FullName daemon stop 2>&1 | Out-Null
    & $devin.FullName auth logout
  }
  # Only programs that run from the test's folder.
  Get-Process | Where-Object { $_.Path -and $_.Path.StartsWith("$root\", 'OrdinalIgnoreCase') } | Stop-Process -Force
  Start-Sleep -Seconds 1
  $folders = @($root)
  if (-not $before.appData) { $folders += Join-Path $env:APPDATA 'devin' }
  if (-not $before.localAppData) { $folders += Join-Path $env:LOCALAPPDATA 'devin' }
  foreach ($folder in $folders) {
    if (-not (Test-Path -LiteralPath $folder)) { continue }
    cmd.exe /d /c "rd /s /q `"$folder`""
    if (Test-Path -LiteralPath $folder) { Write-Host "Could not remove $folder. Restart the PC and run this again." -ForegroundColor Red }
    else { Write-Host "Removed $folder" }
  }
  if ($before.appData) { Write-Host 'Devin was on this PC before, so its sign-in and settings stay.' }
}
