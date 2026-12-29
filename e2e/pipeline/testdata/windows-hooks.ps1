# Installs the hooks on Windows without sh on PATH and runs each through cmd.exe and
# PowerShell, since Devin's docs don't say which shell it uses there.
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
$bin = Join-Path $env:RUNNER_TEMP 'bin'
go build -C agents/entire-agent-devin -o (Join-Path $bin 'entire-agent-devin.exe') ./cmd/entire-agent-devin
$git = Split-Path (Get-Command git.exe).Source
$kept = $env:PATH -split ';' | Where-Object { $_ -and -not (Test-Path (Join-Path $_ 'sh.exe')) }
$gitCmd = 'C:\Program Files\Git\cmd'
$env:PATH = (@($bin, $gitCmd) + $kept) -join ';'
if (Get-Command sh -ErrorAction SilentlyContinue) { throw 'sh is still on PATH, so this proves nothing' }

$failed = 0
foreach ($shell in 'cmd', 'powershell') {
  $repo = Join-Path $env:RUNNER_TEMP "my repo $shell"
  git init -q $repo
  Set-Location $repo
  git config user.name Test; git config user.email test@example.com
  git commit -q --allow-empty -m start
  entire enable --agent devin --telemetry=false 2>&1 | Out-Host
  if ($LASTEXITCODE -ne 0) { throw 'enable failed' }
  Set-Content .entire/settings.local.json '{"external_agents": true}'
  $hooks = Get-Content .devin/hooks.v1.json -Raw | ConvertFrom-Json
  if (-not $hooks.SessionStart[0].hooks[0].command.StartsWith('cmd.exe')) { throw 'not the Windows form' }
  $base = @{ session_id = 'amber-kite'; cwd = $repo }
  $steps = @(
    @('SessionStart', @{ source = 'startup' }),
    @('UserPromptSubmit', @{ prompt = 'WINDOWS-PROMPT'; prompt_id = 'p1' }),
    @('PostToolUse', @{ prompt_id = 'p1'; tool_name = 'write'; tool_use_id = 't1'; tool_input = @{ file_path = (Join-Path $repo 'a.txt'); content = 'a' }; tool_response = @{ success = $true; output = 'ok' } }),
    @('Stop', @{ prompt_id = 'p1'; last_assistant_message = 'WINDOWS-REPLY' })
  )
  foreach ($step in $steps) {
    if ($step[0] -eq 'PostToolUse') { Set-Content a.txt 'a' }
    $payload = ($base + $step[1] + @{ hook_event_name = $step[0] }) | ConvertTo-Json -Compress -Depth 5
    $command = $hooks.($step[0])[0].hooks[0].command
    # Started without PowerShell's own quoting, which cmd.exe doesn't understand.
    $info = [System.Diagnostics.ProcessStartInfo]::new("$shell.exe")
    if ($shell -eq 'cmd') { $info.Arguments = "/d /s /c `"$command`"" } else { '-NoProfile', '-Command', $command | ForEach-Object { $info.ArgumentList.Add($_) } }
    $info.RedirectStandardInput = $info.RedirectStandardOutput = $info.RedirectStandardError = $true
    $info.WorkingDirectory = $repo
    $process = [System.Diagnostics.Process]::Start($info)
    $process.StandardInput.Write($payload); $process.StandardInput.Close()
    $out = $process.StandardOutput.ReadToEnd() + $process.StandardError.ReadToEnd()
    $process.WaitForExit()
    Write-Host "$shell $($step[0]): exit $($process.ExitCode), output [$out]"
    if ($process.ExitCode -ne 0 -or $out) { $failed++ }
  }
  git add -A; git commit -q -m work
  $id = git log -1 --format='%(trailers:key=Entire-Checkpoint,valueonly)' | Select-Object -First 1
  Write-Host "$shell checkpoint: [$id]"
  $text = ''
  if ($id) { $text = (git cat-file -p "refs/entire/checkpoints/$($id.Substring($id.Length - 2))/${id}:0/transcript.jsonl") -join "`n" }
  foreach ($want in 'WINDOWS-PROMPT', 'WINDOWS-REPLY') { if (-not $text.Contains($want)) { Write-Host "$shell MISSING $want"; $failed++ } }
}
if ($failed) { Get-Content .devin/hooks.v1.json }
exit $failed
