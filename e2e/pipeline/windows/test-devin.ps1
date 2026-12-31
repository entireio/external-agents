# Tests Entire's capture of Devin sessions with a real Devin CLI on Windows.
#
# It keeps programs, made-up code and results in %USERPROFILE%\entire-devin-test and
# installs nothing. Devin itself also writes to %APPDATA%\devin and %LOCALAPPDATA%\devin.
# remove.ps1 takes all of it away.
#
# It works with Windows PowerShell 5.1. It is all in one block, so that running it with
# "irm ... | iex" doesn't start before the whole script is there.
& {
  $agents = 'd1ba5b0ba635ff4d73af25ca72d73a08ef10378e'
  $tools = '725bb04d56f710becc08ab56e093eeeee9967677' # this repository, with recorder and standin
  $cli = '36ff047a654e96f726d2e091b67f750392709cb2'
  $skills = '6ad951570179219e8102ef77dd56cded7ff6c0d6'
  $go = '1.27.5'
  $goSums = @{
    amd64 = 'd32fac0b088b92c35df5c230fd5e8a71f3b68c5196c5c53dd349cbcb989e1847'
    arm64 = 'b7e41817ec8dac63a69df507c489b0ea4d958e7fd14fd16e2cf3656b14abf2ef'
  }
  $model = 'swe-2-flash-medium' # covered by Devin's free allowance

  $ErrorActionPreference = 'Stop'
  $ProgressPreference = 'SilentlyContinue'
  Set-StrictMode -Version 2
  $simulated = [bool]$env:ENTIRE_TEST_SIMULATE
  $root = Join-Path $env:USERPROFILE 'entire-devin-test'
  $marker = Join-Path $root 'made-by-the-entire-test.json'
  $lines = New-Object System.Collections.Generic.List[string]
  $script:failed = 0

  function Say($text) { Write-Host ''; Write-Host "== $text" -ForegroundColor Cyan }
  function Note($text) { $lines.Add([string]$text) }
  function Check($ok, $text) {
    if ($ok) { $word = 'PASS'; $color = 'Green' } else { $word = 'FAIL'; $color = 'Red'; $script:failed++ }
    Write-Host "$word  $text" -ForegroundColor $color
    Note "$word  $text"
  }
  # Run returns a program's output as text, and its exit code in $script:code. In Windows
  # PowerShell, a line on standard error would otherwise stop the script.
  function Run($exe, [string[]]$with) {
    $ErrorActionPreference = 'Continue'
    $out = ($null | & $exe @with 2>&1 | ForEach-Object { "$_" }) -join "`n"
    $script:code = $LASTEXITCODE
    $out
  }
  function MustRun($exe, [string[]]$with) {
    $out = Run $exe $with
    if ($script:code -ne 0) { throw "$exe $($with -join ' ') failed ($($script:code)):`n$out" }
    $out
  }
  # SignedIn minds the case: Devin also says "Not logged in".
  function SignedIn { (Run $devin @('auth', 'status')) -cmatch '(?m)^Logged in' }
  function Download($url, $file, $sum) {
    if (-not (Test-Path -LiteralPath $file)) {
      Invoke-WebRequest -Uri $url -OutFile "$file.part" -UseBasicParsing
      Move-Item -LiteralPath "$file.part" -Destination $file
    }
    if ($sum -and (Get-FileHash -Algorithm SHA256 -LiteralPath $file).Hash -ne $sum) {
      Remove-Item -LiteralPath $file
      throw "$url does not have the expected checksum. Run the same line again."
    }
  }
  # Unpack uses .NET because Expand-Archive takes minutes for Go's many files.
  function Unpack($file, $folder) {
    if (Test-Path -LiteralPath $folder) { return }
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    [IO.Compression.ZipFile]::ExtractToDirectory($file, "$folder.part")
    Move-Item -LiteralPath "$folder.part" -Destination $folder
  }
  function Source($repository, $commit) {
    $name = "$repository-$commit"
    Download "https://codeload.github.com/entireio/$repository/zip/$commit" (Join-Path $root "$name.zip") $null
    Unpack (Join-Path $root "$name.zip") (Join-Path $root "src-$($repository.Substring(0, 3))-$($commit.Substring(0, 7))")
    Join-Path $root "src-$($repository.Substring(0, 3))-$($commit.Substring(0, 7))\$name"
  }
  function NewRepository($name) {
    $repo = Join-Path $root $name
    if (Test-Path -LiteralPath $repo) { Remove-Item -LiteralPath $repo -Recurse -Force }
    MustRun git @('init', '-q', '-b', 'main', $repo) | Out-Null
    Set-Location -LiteralPath $repo
    foreach ($pair in @('user.name', 'Sam Example'), @('user.email', 'sam@example.com'), @('core.autocrlf', 'false'), @('commit.gpgsign', 'false')) {
      MustRun git (@('config') + $pair) | Out-Null
    }
    [IO.File]::WriteAllText((Join-Path $repo 'cart.py'), "def total(items):`n    return sum(items)`n")
    MustRun git @('add', '-A') | Out-Null
    MustRun git @('commit', '-q', '-m', 'start') | Out-Null
    Note "entire enable: $(MustRun entire @('enable', '--agent', 'devin', '--telemetry=false'))"
    $repo
  }
  function CommitAll($message) {
    MustRun git @('add', '-A') | Out-Null
    MustRun git @('commit', '-q', '-m', $message) | Out-Null
  }
  # Session runs one prompt without a window of Devin's own.
  function Session($prompt) {
    $before = @(Records).Count
    $out = Run $devin @('--model', $model, '--permission-mode', 'accept-edits', '--respect-workspace-trust', 'false', '-p', $prompt)
    Note "devin -p `"$prompt`"`nexit $($script:code)`n$out"
    if ($script:code -ne 0) { Write-Host $out }
    Check ($script:code -eq 0) 'Devin finished the prompt'
    Note "hooks recorded: $(@(Records).Count - $before)"
  }
  function Records { Get-ChildItem -LiteralPath (Join-Path $root 'records') -Filter *.json -ErrorAction SilentlyContinue | Sort-Object Name }
  # CheckCommit looks into the checkpoint of the last commit.
  function CheckCommit($what, $prompt) {
    $id = "$(MustRun git @('log', '-1', '--format=%(trailers:key=Entire-Checkpoint,valueonly)'))".Trim()
    Check ([bool]$id) "${what}: the commit is linked to a checkpoint"
    Note (MustRun git @('log', '-1', '--stat'))
    if (-not $id) { return }
    $ref = "refs/entire/checkpoints/$($id.Substring($id.Length - 2))/$id"
    $files = MustRun git @('ls-tree', '-r', '--name-only', $ref)
    $prompts = Run git @('show', "${ref}:0/prompt.txt")
    $meta = Run git @('show', "${ref}:0/metadata.json")
    $talk = Run git @('show', "${ref}:0/transcript.jsonl")
    Note "checkpoint $id`n$files`n--- prompt.txt`n$prompts`n--- metadata.json`n$meta`n--- transcript.jsonl`n$talk"
    Check (([regex]::Matches($prompts, [regex]::Escape($prompt))).Count -eq 1) "${what}: the prompt is saved once"
    Check ($meta -match '"agent":\s*"Devin"') "${what}: the agent is Devin"
    Check ($meta -match '"model":\s*"[^"]+"') "${what}: the model is saved"
    Check ($talk -match '"type":\s*"assistant"') "${what}: Devin's answer is saved"
    Check ($talk -notmatch 'This turn is incomplete') "${what}: the session was read from Devin's own store"
  }

  $home0 = Get-Location
  $path0 = $env:PATH
  $appData0 = $env:APPDATA
  $encoding0 = [Console]::OutputEncoding
  try {
    [Console]::OutputEncoding = New-Object System.Text.UTF8Encoding $false
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    Say 'Checking this PC'
    if (-not (Get-Command git -ErrorAction SilentlyContinue)) {
      throw "Git is missing. Run this, open a new PowerShell window, and start again:`n  winget install --id Git.Git -e"
    }
    switch ($env:PROCESSOR_ARCHITECTURE) {
      'AMD64' { $arch = 'amd64'; $target = 'x86_64-pc-windows' }
      'ARM64' { $arch = 'arm64'; $target = 'aarch64-pc-windows' }
      default { throw "This needs 64-bit PowerShell on Windows. This one is $env:PROCESSOR_ARCHITECTURE." }
    }
    if ((Test-Path -LiteralPath $root) -and -not (Test-Path -LiteralPath $marker)) { throw "$root already exists, and this test didn't make it. Nothing was changed." }
    if (-not (Test-Path -LiteralPath $marker)) {
      New-Item -ItemType Directory -Path $root | Out-Null
      # What was here before Devin, so that remove.ps1 leaves it alone.
      @{ appData = (Test-Path (Join-Path $env:APPDATA 'devin')); localAppData = (Test-Path (Join-Path $env:LOCALAPPDATA 'devin')) } |
        ConvertTo-Json | Set-Content -LiteralPath $marker -Encoding ASCII
    }
    if ((Get-Item -LiteralPath $root).PSDrive.Free -lt 6GB) { throw 'This needs 6 GB of free disk space for a short time.' }
    foreach ($folder in 'bin', 'real', 'records') { New-Item -ItemType Directory -Force -Path (Join-Path $root $folder) | Out-Null }
    Records | Remove-Item

    Say 'Downloading and building. This takes 5 to 15 minutes'
    Download "https://go.dev/dl/go$go.windows-$arch.zip" (Join-Path $root 'go.zip') $goSums[$arch]
    Unpack (Join-Path $root 'go.zip') (Join-Path $root 'go')
    $goExe = Join-Path $root 'go\go\bin\go.exe'
    $env:GOROOT = Join-Path $root 'go\go'
    $env:GOPATH = Join-Path $root 'gopath'
    $env:GOCACHE = Join-Path $root 'gocache'
    $env:GOTOOLCHAIN = 'local'
    $env:GOFLAGS = '-modcacherw -buildvcs=false'
    $env:GOENV = 'off'
    $env:CGO_ENABLED = '0'
    $env:APPDATA = Join-Path $root 'appdata-go' # Go writes its own counters there
    $cliSource = Source 'cli' $cli
    $agentSource = Source 'external-agents' $agents
    $toolSource = Source 'external-agents' $tools
    $skillSource = Source 'skills' $skills
    $builds = @(
      @($cliSource, './cmd/entire', 'real\entire.exe'),
      @((Join-Path $agentSource 'agents\entire-agent-devin'), './cmd/entire-agent-devin', 'bin\entire-agent-devin.exe'),
      @((Join-Path $toolSource 'e2e'), './pipeline/windows/recorder', 'bin\entire.exe')
    )
    if ($simulated) { $builds += , @((Join-Path $toolSource 'e2e'), './pipeline/windows/standin', 'devin.exe') }
    foreach ($b in $builds) {
      Write-Host "  $($b[2])"
      Set-Location -LiteralPath $b[0]
      MustRun $goExe @('build', '-o', (Join-Path $root $b[2]), $b[1]) | Out-Null
    }
    $env:APPDATA = $appData0

    $manifest = (Invoke-WebRequest -Uri 'https://static.devin.ai/cli/current/manifest.json' -UseBasicParsing).Content | ConvertFrom-Json
    $bundle = $manifest.platforms.$target
    Download $bundle.url (Join-Path $root "devin-$($manifest.version).zip") $bundle.sha256
    Unpack (Join-Path $root "devin-$($manifest.version).zip") (Join-Path $root "devin-$($manifest.version)")
    $devin = Join-Path $root "devin-$($manifest.version)\bin\devin.exe"
    if ($simulated) {
      # The real one starts here, but has no login. The sessions use the stand-in.
      Note "real Devin: $(MustRun $devin @('version'))"
      if (SignedIn) { throw 'The real Devin counts as signed in, without a login.' }
      $devin = Join-Path $root 'devin.exe'
      $env:APPDATA = Join-Path $root 'appdata-standin'
    }

    # Entire's own settings stay in the folder too. PATH changes only in this window.
    $env:PATH = "$(Join-Path $root 'bin');$path0"
    $env:ENTIRE_CONFIG_DIR = Join-Path $root 'entire-config'
    $env:ENTIRE_DATA_DIR = Join-Path $root 'entire-data'
    $env:XDG_CACHE_HOME = Join-Path $root 'entire-cache'
    $env:ENTIRE_TOKEN_STORE = 'file'
    $env:ENTIRE_TOKEN_STORE_PATH = Join-Path $root 'entire-config\tokens'
    $env:ENTIRE_TELEMETRY_OPTOUT = '1'
    $env:ENTIRE_NO_AUTO_UPDATE = '1'

    Note "Windows $([Environment]::OSVersion.Version) $arch, PowerShell $($PSVersionTable.PSVersion), simulated: $simulated"
    Note (MustRun git @('--version'))
    Note "sh on PATH: $([bool](Get-Command sh -ErrorAction SilentlyContinue)), bash on PATH: $([bool](Get-Command bash -ErrorAction SilentlyContinue))"
    Note (MustRun $devin @('version'))
    Note (MustRun entire @('version'))
    Note "cli $cli, agent $agents, skills $skills"

    Say 'Signing in to Devin'
    if (-not (SignedIn)) {
      Write-Host 'Your browser opens. Choose your free Devin account.'
      & $devin auth login
      if (-not (SignedIn)) { throw 'Devin is not signed in. Run the same line again.' }
    }
    if ((Run $devin @('models')) -notmatch [regex]::Escape($model)) { throw "Devin doesn't offer the free model $model here, so nothing was started. Tell Claude." }

    Say 'Session 1 of 4: a change that you commit'
    $repo = NewRepository 'shop'
    CommitAll 'Enable Entire'
    Note "hooks file:`n$([IO.File]::ReadAllText((Join-Path $repo '.devin\hooks.v1.json')))"
    $prompt = 'Add a one-line docstring to total in cart.py. Then run git status. Do not commit.'
    Session $prompt
    CommitAll 'Add a docstring'
    CheckCommit 'Session 1' $prompt

    Say 'Session 2 of 4: in Devin''s own window. This one needs you'
    Write-Host 'Devin opens here and starts on a prompt by itself.'
    Write-Host '  1. If it asks about trust, press Enter.'
    Write-Host '  2. Each time it asks to run something, press Enter.'
    Write-Host '  3. When it says it is done, type /exit and press Enter.'
    if (-not $simulated) { Read-Host 'Press Enter to start' | Out-Null }
    $prompt = 'Add a function average to cart.py that returns 0 for an empty list. Then commit the change.'
    $before = MustRun git @('rev-parse', 'HEAD')
    & $devin --model $model -- $prompt
    Note "interactive session: exit $LASTEXITCODE"
    Check ((MustRun git @('rev-parse', 'HEAD')) -ne $before) 'Session 2: Devin made the commit'
    CheckCommit 'Session 2' $prompt

    Say 'Session 3 of 4: uninstalling with unsaved work'
    $prompt = 'Add a one-line comment above total in cart.py. Do not commit.'
    Session $prompt
    $out = Run entire @('agent', 'remove', 'devin')
    Note "agent remove: exit $($script:code)`n$out"
    Check ($script:code -ne 0 -and $out -match 'session\(s\) \(') 'Uninstalling stops and names the unsaved session'
    CommitAll 'Add a comment'
    CheckCommit 'Session 3' $prompt
    $out = Run entire @('agent', 'remove', 'devin')
    Note "agent remove after the commit: exit $($script:code)`n$out"
    Check ($script:code -eq 0) 'After the commit, uninstalling works'

    Say 'Session 4 of 4: only the hooks of the plugin'
    $repo = NewRepository 'plugin-shop'
    Remove-Item -LiteralPath (Join-Path $repo '.devin\hooks.v1.json')
    CommitAll 'Enable Entire without hooks in the repository'
    Note (MustRun $devin @('plugins', 'install', '--local', '--yes', $skillSource))
    try {
      $prompt = 'Add a one-line docstring to total in cart.py. Do not commit.'
      Session $prompt
      CommitAll 'Add a docstring'
      CheckCommit 'Session 4' $prompt
    } finally {
      Note (Run $devin @('plugins', 'uninstall', 'entire'))
    }
  } catch {
    Check $false "Stopped: $($_.Exception.Message)"
    Note $_.ScriptStackTrace
  } finally {
    $env:APPDATA = $appData0
    $env:PATH = $path0
    Remove-Item Env:GOROOT, Env:GOPATH, Env:GOCACHE, Env:GOTOOLCHAIN, Env:GOFLAGS, Env:GOENV, Env:CGO_ENABLED -ErrorAction SilentlyContinue
    Set-Location $home0
    if (Test-Path -LiteralPath $marker) {
      foreach ($r in Records) { Note "--- $($r.Name)"; Note ([IO.File]::ReadAllText($r.FullName)) }
      foreach ($name in 'shop', 'plugin-shop') {
        $log = Join-Path $root "$name\.entire\logs\entire.log"
        if (Test-Path -LiteralPath $log) { Note "--- $name entire.log"; Note ([IO.File]::ReadAllText($log)) }
      }
      # The name of the user and the PC, and addresses, are taken out.
      $text = "$($script:failed) failed`n" + ($lines -join "`n")
      foreach ($word in $env:USERNAME, $env:COMPUTERNAME, (Split-Path $env:USERPROFILE -Leaf)) {
        if ($word -and $word.Length -gt 2) { $text = $text -replace "(?i)(?<![a-z0-9])$([regex]::Escape($word))(?![a-z0-9])", '<name>' }
      }
      $text = $text -replace '[A-Za-z0-9._%+-]+@(?!example\.com|users\.noreply)[A-Za-z0-9-]+\.[A-Za-z0-9.-]+', '<email>'
      $result = Join-Path $root 'result.txt'
      [IO.File]::WriteAllText($result, $text)
      Say "Done: $($script:failed) failed. Send this file to Claude: $result"
      if (-not $simulated) { Start-Process explorer.exe "/select,`"$result`"" }
    }
    [Console]::OutputEncoding = $encoding0
  }
}
