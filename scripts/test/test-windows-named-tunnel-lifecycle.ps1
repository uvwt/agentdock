[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [string] $InstallerPath,
    [Parameter(Mandatory = $true)]
    [string] $UninstallerPath,
    [Parameter(Mandatory = $true)]
    [string] $TargetAgentDockArchive,
    [Parameter(Mandatory = $true)]
    [string] $TargetAgentDockChecksumFile,
    [Parameter(Mandatory = $true)]
    [string] $SourceCoreBinary,
    [Parameter(Mandatory = $true)]
    [string] $TrialCoreBinary,
    [Parameter(Mandatory = $true)]
    [string] $FakeCloudflaredBinary
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

function Get-FreeTcpPort {
    $listener = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 0)
    $listener.Start()
    try {
        return ([Net.IPEndPoint] $listener.LocalEndpoint).Port
    } finally {
        $listener.Stop()
    }
}

function Install-FakeCloudflaredComponent {
    param([string] $RuntimeDir, [string] $SourceBinary)

    $versionLine = (& $SourceBinary --version | Select-Object -First 1).Trim()
    $fields = @($versionLine -split '\s+')
    if ($fields.Count -lt 3 -or $fields[0] -ne 'cloudflared' -or $fields[1] -ne 'version') {
        throw "Unexpected fake cloudflared version output: $versionLine"
    }
    $version = $fields[2]
    $componentRoot = Join-Path $RuntimeDir 'components\cloudflared'
    $versionDir = Join-Path $componentRoot "versions\$version"
    $binary = Join-Path $versionDir 'cloudflared.exe'
    New-Item -ItemType Directory -Path $versionDir -Force | Out-Null
    Copy-Item -LiteralPath $SourceBinary -Destination $binary -Force
    $digest = (Get-FileHash -LiteralPath $binary -Algorithm SHA256).Hash.ToLowerInvariant()
    $active = @{
        schema_version = 1
        component = 'cloudflared'
        version = $version
        sha256 = $digest
    } | ConvertTo-Json
    [IO.File]::WriteAllText(
        (Join-Path $componentRoot 'active.json'),
        $active + "`n",
        [Text.UTF8Encoding]::new($false)
    )
    return $binary
}

function Get-AgentDockVersion {
    param([string] $BinaryPath)

    $metadata = (& $BinaryPath version --json | ConvertFrom-Json)
    if ($LASTEXITCODE -ne 0 -or [string]::IsNullOrWhiteSpace([string] $metadata.version)) {
        throw "Could not read AgentDock version from: $BinaryPath"
    }
    return 'v' + ([string] $metadata.version).Trim().TrimStart('v')
}

function New-AgentDockArchiveVariant {
    param(
        [string] $BaseArchive,
        [string] $CoreBinary,
        [string] $OutputRoot,
        [string] $Name
    )

    $payloadRoot = Join-Path $OutputRoot "$Name-payload"
    $archivePath = Join-Path $OutputRoot "$Name.zip"
    $checksumPath = "$archivePath.sha256"
    Expand-Archive -LiteralPath $BaseArchive -DestinationPath $payloadRoot -Force
    $payloadCore = Join-Path $payloadRoot 'agentdock.exe'
    if (-not (Test-Path -LiteralPath $payloadCore -PathType Leaf)) {
        throw "Base AgentDock archive does not contain agentdock.exe: $BaseArchive"
    }
    Copy-Item -LiteralPath $CoreBinary -Destination $payloadCore -Force
    Compress-Archive -Path (Join-Path $payloadRoot '*') -DestinationPath $archivePath -Force
    $hash = (Get-FileHash -LiteralPath $archivePath -Algorithm SHA256).Hash.ToLowerInvariant()
    [IO.File]::WriteAllText(
        $checksumPath,
        "$hash  $([IO.Path]::GetFileName($archivePath))`n",
        [Text.UTF8Encoding]::new($false)
    )
    return [pscustomobject]@{
        Archive = $archivePath
        Checksum = $checksumPath
    }
}

function Get-ProcessIdsByPath {
    param([string] $ProcessName, [string] $BinaryPath)

    if (-not (Test-Path -LiteralPath $BinaryPath -PathType Leaf)) {
        return @()
    }
    $normalizedPath = [IO.Path]::GetFullPath($BinaryPath)
    $ids = @(Get-CimInstance Win32_Process -Filter "Name = '$ProcessName.exe'" -ErrorAction SilentlyContinue |
        Where-Object {
            $_.ExecutablePath -and
            [string]::Equals(
                [IO.Path]::GetFullPath($_.ExecutablePath),
                $normalizedPath,
                [StringComparison]::OrdinalIgnoreCase
            )
        } |
        Select-Object -ExpandProperty ProcessId)
    if ($ids.Count -eq 0) {
        $ids = @(Get-Process -Name $ProcessName -ErrorAction SilentlyContinue |
            Where-Object {
                $_.Path -and
                [string]::Equals(
                    [IO.Path]::GetFullPath($_.Path),
                    $normalizedPath,
                    [StringComparison]::OrdinalIgnoreCase
                )
            } |
            Select-Object -ExpandProperty Id)
    }
    return @($ids | Sort-Object -Unique)
}

function Stop-IsolatedRuntimeProcesses {
    param([string] $RuntimeRoot)

    $prefix = [IO.Path]::GetFullPath($RuntimeRoot).TrimEnd('\') + '\'
    Get-CimInstance Win32_Process -ErrorAction SilentlyContinue | Where-Object {
        if (-not $_.ExecutablePath) { return $false }
        $name = [string] $_.Name
        if (@('agentdock.exe', 'agentdock-core.exe', 'agentdock-tray.exe', 'cloudflared.exe') -notcontains $name.ToLowerInvariant()) {
            return $false
        }
        try {
            return [IO.Path]::GetFullPath($_.ExecutablePath).StartsWith($prefix, [StringComparison]::OrdinalIgnoreCase)
        } catch {
            return $false
        }
    } | ForEach-Object {
        Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue
    }
}

function Wait-Healthy {
    param([string] $Url, [int] $TimeoutSeconds = 30)

    $deadline = [DateTime]::UtcNow.AddSeconds($TimeoutSeconds)
    do {
        Start-Sleep -Milliseconds 500
        try {
            $response = Invoke-WebRequest -UseBasicParsing -Uri $Url -TimeoutSec 2
            if ($response.StatusCode -eq 200) {
                return
            }
        } catch {
        }
    } while ([DateTime]::UtcNow -lt $deadline)
    throw "AgentDock did not become healthy: $Url"
}

function Assert-TextFile {
    param([string] $Path, [string] $Expected)

    if (-not (Test-Path -LiteralPath $Path -PathType Leaf)) {
        throw "Expected runtime file is missing: $Path"
    }
    $actual = [IO.File]::ReadAllText($Path).Trim()
    if (-not [string]::Equals($actual, $Expected, [StringComparison]::Ordinal)) {
        throw "Unexpected runtime value in $Path; expected '$Expected', got '$actual'."
    }
}

function Wait-FileExists {
    param([string] $Path, [int] $TimeoutSeconds = 45)

    $deadline = [DateTime]::UtcNow.AddSeconds($TimeoutSeconds)
    do {
        Start-Sleep -Milliseconds 250
        if (Test-Path -LiteralPath $Path -PathType Leaf) {
            return
        }
    } while ([DateTime]::UtcNow -lt $deadline)
    throw "Timed out waiting for runtime file: $Path"
}

function Wait-TextFileContains {
    param([string] $Path, [string] $Expected, [int] $TimeoutSeconds = 45)

    $deadline = [DateTime]::UtcNow.AddSeconds($TimeoutSeconds)
    $lastReadError = ''
    do {
        Start-Sleep -Milliseconds 250
        if (Test-Path -LiteralPath $Path -PathType Leaf) {
            try {
                # Windows 上 Go 日志 writer 会持续持有活动文件；Get-Content 可以共享读取实时日志，
                # 而 File.ReadAllText 会因 sharing violation 失败，导致测试错误地等待到超时。
                $text = Get-Content -LiteralPath $Path -Raw -ErrorAction Stop
                if ($text.IndexOf($Expected, [StringComparison]::Ordinal) -ge 0) {
                    return
                }
            } catch {
                $lastReadError = $_.Exception.Message
            }
        }
    } while ([DateTime]::UtcNow -lt $deadline)
    $detail = if ([string]::IsNullOrWhiteSpace($lastReadError)) { '' } else { " Last read error: $lastReadError" }
    throw "Timed out waiting for '$Expected' in $Path.$detail"
}

function Wait-ProcessCountByPath {
    param(
        [string] $ProcessName,
        [string] $BinaryPath,
        [int] $ExpectedCount,
        [int] $TimeoutSeconds = 45
    )

    $deadline = [DateTime]::UtcNow.AddSeconds($TimeoutSeconds)
    do {
        Start-Sleep -Milliseconds 250
        $count = @(Get-ProcessIdsByPath -ProcessName $ProcessName -BinaryPath $BinaryPath).Count
        if ($count -eq $ExpectedCount) {
            return
        }
    } while ([DateTime]::UtcNow -lt $deadline)
    throw "Timed out waiting for $ProcessName process count $ExpectedCount for $BinaryPath"
}

function Assert-NoTunnelTokenInProcessArguments {
    param([string[]] $Tokens)

    foreach ($process in @(Get-CimInstance Win32_Process -ErrorAction SilentlyContinue)) {
        $commandLine = [string] $process.CommandLine
        if ([string]::IsNullOrWhiteSpace($commandLine)) {
            continue
        }
        foreach ($token in $Tokens) {
            if (-not [string]::IsNullOrWhiteSpace($token) -and $commandLine.Contains($token)) {
                throw "Tunnel Token leaked into process arguments for PID $($process.ProcessId)."
            }
        }
    }
}

function Assert-NamedRuntime {
    param(
        [string] $ExpectedVersion,
        [string] $ExpectedTokenHash,
        [string] $ExpectedAuthHash,
        [string] $ExpectedOAuthPasswordHash,
        [string] $ExpectedOAuthSecretHash
    )

    Wait-Healthy -Url $healthUrl
    Assert-TextFile -Path $serverUrlPath -Expected $fixedUrl
    Assert-TextFile -Path $namedServerUrlPath -Expected $fixedUrl
    Assert-TextFile -Path $tunnelModePath -Expected 'named'

    if (Test-Path -LiteralPath $quickUrlPath -PathType Leaf) {
        throw 'Named Tunnel runtime unexpectedly contains a Quick Tunnel ready URL.'
    }
    Wait-FileExists -Path $namedTokenEnvMarker

    $manifest = Get-Content -LiteralPath $manifestPath -Raw | ConvertFrom-Json
    if ($manifest.tunnel_mode -ne 'named' -or $manifest.public_url -ne $fixedUrl) {
        throw "Named Tunnel manifest was not preserved: $($manifest | ConvertTo-Json -Compress)"
    }
    $active = Get-Content -LiteralPath $activeVersionPath -Raw | ConvertFrom-Json
    if ($active.state -ne 'committed' -or $active.active_version -ne $ExpectedVersion) {
        throw "Unexpected active generation: $($active | ConvertTo-Json -Compress)"
    }
    $activeCore = Join-Path $runtimeDir "versions\$ExpectedVersion\agentdock-core.exe"
    if (-not (Test-Path -LiteralPath $activeCore -PathType Leaf)) {
        throw "Active Named Tunnel generation is missing: $activeCore"
    }
    if ((Get-AgentDockVersion -BinaryPath $activeCore) -ne $ExpectedVersion) {
        throw "Active generation binary does not report $ExpectedVersion."
    }

    if ((Get-FileHash -LiteralPath $tunnelTokenPath -Algorithm SHA256).Hash -ne $ExpectedTokenHash) {
        throw 'Named Tunnel DPAPI Token changed unexpectedly.'
    }
    if ((Get-FileHash -LiteralPath $authPath -Algorithm SHA256).Hash -ne $ExpectedAuthHash -or
        (Get-FileHash -LiteralPath $oauthPasswordPath -Algorithm SHA256).Hash -ne $ExpectedOAuthPasswordHash -or
        (Get-FileHash -LiteralPath $oauthSecretPath -Algorithm SHA256).Hash -ne $ExpectedOAuthSecretHash) {
        throw 'Named Tunnel install/update rotated existing AgentDock credentials.'
    }

    Wait-ProcessCountByPath -ProcessName 'cloudflared' -BinaryPath $cloudflaredBinary -ExpectedCount 1
    $readyDeadline = [DateTime]::UtcNow.AddSeconds(15)
    do {
        $tunnelStatus = (& $agentDockBinary tunnel status --runtime-root $runtimeDir | ConvertFrom-Json)
        if ($tunnelStatus.running -and $tunnelStatus.ready) { break }
        if ([DateTime]::UtcNow -ge $readyDeadline) {
            throw 'Installer did not restore the running Named Tunnel supervisor.'
        }
        Start-Sleep -Milliseconds 250
    } while ($true)
    if (-not $tunnelStatus.startup_enabled) {
        throw 'Core did not report automatic recovery for the running Named Tunnel.'
    }
    $startupKey = Get-Item -LiteralPath $runKey -ErrorAction SilentlyContinue
    $tunnelStartupCommand = if ($null -ne $startupKey) {
        $startupKey.GetValue($cloudflaredStartupName)
    }
    if ($null -ne $tunnelStartupCommand -and $tunnelStartupCommand.Contains($runtimeDir)) {
        throw 'A Core-managed Named Tunnel must not register a separate login command.'
    }
    Assert-NoTunnelTokenInProcessArguments -Tokens @($stableTunnelToken, $invalidTunnelToken)
}

function Invoke-Installer {
    param(
        [string] $Archive,
        [string] $Checksum,
        [string] $ResultFile = ''
    )

    $arguments = @{
        OfflineArchive = $Archive
        OfflineChecksumFile = $Checksum
        InstallDir = $installDir
        RegisterStartup = $true
        CorePrivilegeMode = 'standard'
        Port = $port
        StartupValueName = $startupName
        TrayStartupValueName = $trayStartupName
    }
    if (-not [string]::IsNullOrWhiteSpace($ResultFile)) {
        $arguments.ResultFile = $ResultFile
    }
    & $InstallerPath @arguments
    if ($LASTEXITCODE -ne 0) {
        throw "Base installer failed with exit code $LASTEXITCODE."
    }

    # Repair and upgrade must restore a Tunnel that was running before installation.
    # Do not restart it here: that would hide a lost supervisor after Core replacement.
}

$testId = [Guid]::NewGuid().ToString('N')
$root = Join-Path $env:RUNNER_TEMP "agentdock-named-lifecycle-$testId"
$variantRoot = Join-Path $root 'payloads'
$installDir = Join-Path $root 'AgentDock\bin'
$runtimeDir = Split-Path -Parent $installDir
$agentDockBinary = Join-Path $installDir 'agentdock.exe'
$trayBinary = Join-Path $installDir 'agentdock-tray.exe'
$cloudflaredBinary = ''
$manifestPath = Join-Path $runtimeDir 'runtime.json'
$activeVersionPath = Join-Path $runtimeDir 'active-version.json'
$serverUrlPath = Join-Path $runtimeDir 'server-url.txt'
$namedServerUrlPath = Join-Path $runtimeDir 'named-server-url.txt'
$tunnelModePath = Join-Path $runtimeDir 'cloudflared-mode.txt'
$quickUrlPath = Join-Path $runtimeDir 'quick-tunnel-url.txt'
$tunnelTokenPath = Join-Path $runtimeDir 'cloudflared-token.dpapi'
$authPath = Join-Path $runtimeDir 'auth-token.dpapi'
$oauthPasswordPath = Join-Path $runtimeDir 'oauth-password.dpapi'
$oauthSecretPath = Join-Path $runtimeDir 'oauth-token-secret.dpapi'
$namedTokenEnvMarker = ''
$runKey = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run'
$startupName = "AgentDockNamedLifecycle-$testId"
$cloudflaredStartupName = 'AgentDockCloudflared'
$trayStartupName = "AgentDockTrayNamedLifecycle-$testId"
$port = Get-FreeTcpPort
$healthUrl = "http://127.0.0.1:$port/healthz"
$fixedUrl = 'https://named-agentdock-e2e.example.com'
$stableTunnelToken = 'agentdock-test-stable-named-token'
$invalidTunnelToken = 'agentdock-test-invalid-named-token'
$stableTokenFile = Join-Path $root 'stable-tunnel-token.txt'
$invalidTokenFile = Join-Path $root 'invalid-tunnel-token.txt'
$oldUserPath = [Environment]::GetEnvironmentVariable('Path', 'User')
$oldHome = $env:AGENTDOCK_HOME
$oldDefaultDir = $env:AGENTDOCK_DEFAULT_DIR
$runKeyItem = Get-Item -LiteralPath $runKey -ErrorAction SilentlyContinue
$hadExistingTunnelRunValue = $null -ne $runKeyItem -and @($runKeyItem.GetValueNames()) -contains $cloudflaredStartupName
$existingTunnelRunValue = if ($hadExistingTunnelRunValue) {
    $runKeyItem.GetValue($cloudflaredStartupName, $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
} else {
    $null
}

try {
    New-Item -ItemType Directory -Path $variantRoot -Force | Out-Null
    New-Item -ItemType Directory -Path $installDir -Force | Out-Null
    [IO.File]::WriteAllText($stableTokenFile, $stableTunnelToken, [Text.UTF8Encoding]::new($false))
    [IO.File]::WriteAllText($invalidTokenFile, $invalidTunnelToken, [Text.UTF8Encoding]::new($false))
    $env:AGENTDOCK_HOME = Join-Path $root '.agentdock'
    $env:AGENTDOCK_DEFAULT_DIR = Join-Path $root 'workspace'

    $targetProbeRoot = Join-Path $variantRoot 'target-probe'
    Expand-Archive -LiteralPath $TargetAgentDockArchive -DestinationPath $targetProbeRoot -Force
    $targetCore = Join-Path $targetProbeRoot 'agentdock.exe'
    $sourceVersion = Get-AgentDockVersion -BinaryPath $SourceCoreBinary
    $targetVersion = Get-AgentDockVersion -BinaryPath $targetCore
    $trialVersion = Get-AgentDockVersion -BinaryPath $TrialCoreBinary
    if ($sourceVersion -eq $targetVersion -or $targetVersion -eq $trialVersion -or $sourceVersion -eq $trialVersion) {
        throw "Named lifecycle requires three distinct generations: $sourceVersion / $targetVersion / $trialVersion"
    }

    $sourcePayload = New-AgentDockArchiveVariant `
        -BaseArchive $TargetAgentDockArchive `
        -CoreBinary $SourceCoreBinary `
        -OutputRoot $variantRoot `
        -Name 'source'
    $trialPayload = New-AgentDockArchiveVariant `
        -BaseArchive $TargetAgentDockArchive `
        -CoreBinary $TrialCoreBinary `
        -OutputRoot $variantRoot `
        -Name 'trial'

    # Fresh base install does not know about Cloudflare Tunnel.
    & $InstallerPath `
        -OfflineArchive $sourcePayload.Archive `
        -OfflineChecksumFile $sourcePayload.Checksum `
        -InstallDir $installDir `
        -RegisterStartup `
        -CorePrivilegeMode standard `
        -Port $port `
        -AuthToken 'stable-named-bearer-token' `
        -OAuthPassword 'stable-named-oauth-password' `
        -OAuthTokenSecret 'stable-named-oauth-secret-0123456789abcdef' `
        -StartupValueName $startupName `
        -TrayStartupValueName $trayStartupName

    $componentBefore = (& $agentDockBinary component status cloudflared --runtime-root $runtimeDir --json | ConvertFrom-Json)
    if ($componentBefore.state -ne 'not_installed' -or $componentBefore.ready) {
        throw "Base install unexpectedly provisioned cloudflared: $($componentBefore | ConvertTo-Json -Compress)"
    }
    if (Test-Path -LiteralPath (Join-Path $installDir 'cloudflared.exe')) {
        throw 'Base install must not place cloudflared in the runtime bin directory.'
    }

    $cloudflaredBinary = Install-FakeCloudflaredComponent -RuntimeDir $runtimeDir -SourceBinary $FakeCloudflaredBinary
    $componentDir = Split-Path -Parent $cloudflaredBinary
    $namedTokenEnvMarker = Join-Path $componentDir 'named-token-env-ok.txt'

    # Named configuration is an explicit runtime operation. The token stays in a file and
    # never appears in process arguments.
    & $agentDockBinary tunnel configure `
        --runtime-root $runtimeDir `
        --mode named `
        --server-url $fixedUrl `
        --token-file $stableTokenFile
    if ($LASTEXITCODE -ne 0) {
        throw "Initial Named Tunnel configuration failed with exit code $LASTEXITCODE."
    }

    foreach ($path in @($tunnelTokenPath, $authPath, $oauthPasswordPath, $oauthSecretPath)) {
        if (-not (Test-Path -LiteralPath $path -PathType Leaf)) {
            throw "Named Tunnel install did not create protected credential: $path"
        }
    }
    $tokenHash = (Get-FileHash -LiteralPath $tunnelTokenPath -Algorithm SHA256).Hash
    $authHash = (Get-FileHash -LiteralPath $authPath -Algorithm SHA256).Hash
    $oauthPasswordHash = (Get-FileHash -LiteralPath $oauthPasswordPath -Algorithm SHA256).Hash
    $oauthSecretHash = (Get-FileHash -LiteralPath $oauthSecretPath -Algorithm SHA256).Hash
    Assert-NamedRuntime `
        -ExpectedVersion $sourceVersion `
        -ExpectedTokenHash $tokenHash `
        -ExpectedAuthHash $authHash `
        -ExpectedOAuthPasswordHash $oauthPasswordHash `
        -ExpectedOAuthSecretHash $oauthSecretHash

    # Kill only the isolated supervisor. The same Core must relaunch it and its child.
    $healthPath = Join-Path $runtimeDir 'tunnel-health.json'
    $before = Get-Content -LiteralPath $healthPath -Raw | ConvertFrom-Json
    $corePid = @(Get-ProcessIdsByPath -ProcessName 'agentdock-core' -BinaryPath (Join-Path $runtimeDir "versions\$sourceVersion\agentdock-core.exe") | Where-Object { $_ -ne $before.supervisor_pid })
    if ($corePid.Count -ne 1) { throw 'Expected one isolated Core before supervisor exit.' }
    $supervisor = Get-Process -Id $before.supervisor_pid -ErrorAction Stop
    if (-not [string]::Equals($supervisor.Path, (Join-Path $runtimeDir "versions\$sourceVersion\agentdock-core.exe"), [StringComparison]::OrdinalIgnoreCase)) {
        throw 'Supervisor PID does not belong to the isolated installation.'
    }
    Stop-Process -InputObject $supervisor -Force
    $deadline = [DateTime]::UtcNow.AddSeconds(25)
    do {
        Start-Sleep -Milliseconds 250
        $after = Get-Content -LiteralPath $healthPath -Raw -ErrorAction SilentlyContinue | ConvertFrom-Json
        if ($null -ne $after -and $after.supervisor_pid -ne $before.supervisor_pid -and $after.ready_connections -gt 0) { break }
        if ([DateTime]::UtcNow -ge $deadline) { throw 'Core did not recover the exited Named Tunnel supervisor.' }
    } while ($true)
    if (-not (Get-Process -Id $corePid[0] -ErrorAction SilentlyContinue)) { throw 'Core restarted while recovering the supervisor.' }
    Assert-NamedRuntime -ExpectedVersion $sourceVersion -ExpectedTokenHash $tokenHash -ExpectedAuthHash $authHash -ExpectedOAuthPasswordHash $oauthPasswordHash -ExpectedOAuthSecretHash $oauthSecretHash

    # A deliberately stopped Tunnel must stay stopped even across repair and Core restart.
    & $agentDockBinary tunnel stop --runtime-root $runtimeDir
    if ($LASTEXITCODE -ne 0) { throw 'Could not stop the isolated Named Tunnel.' }
    Invoke-Installer -Archive $sourcePayload.Archive -Checksum $sourcePayload.Checksum
    Start-Sleep -Seconds 6
    $stoppedTunnel = (& $agentDockBinary tunnel status --runtime-root $runtimeDir | ConvertFrom-Json)
    if ($stoppedTunnel.running) { throw 'Repair unexpectedly started a deliberately stopped Tunnel.' }
    & $agentDockBinary tunnel start --runtime-root $runtimeDir
    if ($LASTEXITCODE -ne 0) { throw 'Could not restart the isolated Named Tunnel before repair.' }

    # Same-version repair omits mode, origin and Token. Existing running state must be restored.
    Invoke-Installer -Archive $sourcePayload.Archive -Checksum $sourcePayload.Checksum
    Assert-NamedRuntime `
        -ExpectedVersion $sourceVersion `
        -ExpectedTokenHash $tokenHash `
        -ExpectedAuthHash $authHash `
        -ExpectedOAuthPasswordHash $oauthPasswordHash `
        -ExpectedOAuthSecretHash $oauthSecretHash

    # A bad Tunnel status read must not stop even a same-generation Core.
    $activeSourceCore = Join-Path $runtimeDir "versions\$sourceVersion\agentdock-core.exe"
    $corePidsBefore = @(Get-ProcessIdsByPath -ProcessName 'agentdock-core' -BinaryPath $activeSourceCore | Sort-Object)
    $tunnelPidsBefore = @(Get-ProcessIdsByPath -ProcessName 'cloudflared' -BinaryPath $cloudflaredBinary | Sort-Object)
    if ($corePidsBefore.Count -lt 2 -or $tunnelPidsBefore.Count -ne 1) {
        throw 'Snapshot test requires a running Core and Tunnel supervisor.'
    }
    $snapshotFailureInstaller = Join-Path $root 'install-fail-tunnel-status.ps1'
    $installerText = [IO.File]::ReadAllText((Resolve-Path -LiteralPath $InstallerPath).Path)
    $snapshotMarker = '$tunnelWasRunning = Get-AgentDockTunnelRunning -BinaryPath $sourceBinary -RuntimeRoot $runtimeDir'
    if (-not $installerText.Contains($snapshotMarker)) { throw 'Missing pre-upgrade Tunnel snapshot boundary.' }
    [IO.File]::WriteAllText(
        $snapshotFailureInstaller,
        $installerText.Replace($snapshotMarker, "throw 'simulated Tunnel status failure'"),
        [Text.UTF8Encoding]::new($false)
    )
    $originalInstaller = $InstallerPath
    $snapshotFailureObserved = $false
    try {
        $InstallerPath = $snapshotFailureInstaller
        Invoke-Installer -Archive $sourcePayload.Archive -Checksum $sourcePayload.Checksum
    } catch {
        if (-not $_.Exception.Message.Contains('simulated Tunnel status failure')) { throw }
        $snapshotFailureObserved = $true
    } finally {
        $InstallerPath = $originalInstaller
    }
    if (-not $snapshotFailureObserved) { throw 'Tunnel snapshot failure was not injected.' }
    $corePidsAfter = @(Get-ProcessIdsByPath -ProcessName 'agentdock-core' -BinaryPath $activeSourceCore | Sort-Object)
    $tunnelPidsAfter = @(Get-ProcessIdsByPath -ProcessName 'cloudflared' -BinaryPath $cloudflaredBinary | Sort-Object)
    if (($corePidsBefore -join ',') -ne ($corePidsAfter -join ',') -or
        ($tunnelPidsBefore -join ',') -ne ($tunnelPidsAfter -join ',')) {
        throw 'Failed Tunnel snapshot unexpectedly restarted the existing Core or supervisor.'
    }
    Assert-NamedRuntime `
        -ExpectedVersion $sourceVersion `
        -ExpectedTokenHash $tokenHash `
        -ExpectedAuthHash $authHash `
        -ExpectedOAuthPasswordHash $oauthPasswordHash `
        -ExpectedOAuthSecretHash $oauthSecretHash

    # Fail after candidate activation but before commit. Rollback must resume the
    # original Tunnel through the restored source generation, without test-side restart.
    $rollbackInstaller = Join-Path $root 'install-fail-before-commit.ps1'
    $installerText = [IO.File]::ReadAllText((Resolve-Path -LiteralPath $InstallerPath).Path)
    $commitMarker = '    if ($enginePrepared -and (-not $engineCommitted -or $healthStatus -eq ''healthy'')) {'
    if (-not $installerText.Contains($commitMarker)) { throw 'Missing pre-commit fault injection boundary.' }
    $installerText = $installerText.Replace($commitMarker, "    throw 'simulated pre-commit adapter failure'`r`n" + $commitMarker)
    [IO.File]::WriteAllText($rollbackInstaller, $installerText, [Text.UTF8Encoding]::new($false))
    $originalInstaller = $InstallerPath
    $rollbackObserved = $false
    try {
        $InstallerPath = $rollbackInstaller
        Invoke-Installer -Archive $TargetAgentDockArchive -Checksum $TargetAgentDockChecksumFile
    } catch {
        if (-not $_.Exception.Message.Contains('simulated pre-commit adapter failure')) { throw }
        $rollbackObserved = $true
    } finally {
        $InstallerPath = $originalInstaller
    }
    if (-not $rollbackObserved) { throw 'Pre-commit failure was not injected.' }
    Assert-NamedRuntime `
        -ExpectedVersion $sourceVersion `
        -ExpectedTokenHash $tokenHash `
        -ExpectedAuthHash $authHash `
        -ExpectedOAuthPasswordHash $oauthPasswordHash `
        -ExpectedOAuthSecretHash $oauthSecretHash

    # Core rollback remains complete even when recovering the Tunnel fails.
    # In particular, an OS-adapter rollback-failed journal must not be left behind.
    $resumeFailureInstaller = Join-Path $root 'install-fail-tunnel-resume.ps1'
    $rollbackInstallerText = [IO.File]::ReadAllText($rollbackInstaller)
    $resumeMarker = 'function Resume-AgentDockTunnel {'
    if (-not $rollbackInstallerText.Contains($resumeMarker)) { throw 'Missing Tunnel restore fault injection boundary.' }
    [IO.File]::WriteAllText(
        $resumeFailureInstaller,
        $rollbackInstallerText.Replace($resumeMarker, $resumeMarker + "`r`n    throw 'simulated Tunnel resume failure'"),
        [Text.UTF8Encoding]::new($false)
    )
    $resumeFailureResult = Join-Path $root 'resume-failure-result.ini'
    $rollbackObserved = $false
    try {
        $InstallerPath = $resumeFailureInstaller
        Invoke-Installer -Archive $TargetAgentDockArchive -Checksum $TargetAgentDockChecksumFile -ResultFile $resumeFailureResult
    } catch {
        if (-not $_.Exception.Message.Contains('simulated pre-commit adapter failure')) { throw }
        $rollbackObserved = $true
    } finally {
        $InstallerPath = $originalInstaller
    }
    if (-not $rollbackObserved) { throw 'Tunnel restore fault injection did not reach rollback.' }
    $failureResult = [IO.File]::ReadAllText($resumeFailureResult)
    if (-not $failureResult.Contains('WarningCode=tunnel-resume-deferred') -or
        $failureResult.Contains('Code=rollback-failed') -or
        -not $failureResult.Contains('simulated pre-commit adapter failure')) {
        throw "Tunnel resume failure obscured the original error or poisoned rollback: $failureResult"
    }
    $sourceActive = Get-Content -LiteralPath $activeVersionPath -Raw | ConvertFrom-Json
    if ($sourceActive.state -ne 'committed' -or $sourceActive.active_version -ne $sourceVersion) {
        throw 'Tunnel resume failure must leave the original Core generation committed.'
    }
    Wait-Healthy -Url $healthUrl
    Invoke-Installer -Archive $sourcePayload.Archive -Checksum $sourcePayload.Checksum
    & $agentDockBinary tunnel start --runtime-root $runtimeDir
    if ($LASTEXITCODE -ne 0) { throw 'Could not restore the isolated Named Tunnel after the warning test.' }
    Assert-NamedRuntime `
        -ExpectedVersion $sourceVersion `
        -ExpectedTokenHash $tokenHash `
        -ExpectedAuthHash $authHash `
        -ExpectedOAuthPasswordHash $oauthPasswordHash `
        -ExpectedOAuthSecretHash $oauthSecretHash

    # Upgrade to the real current payload, again without repeating Named configuration.
    Invoke-Installer -Archive $TargetAgentDockArchive -Checksum $TargetAgentDockChecksumFile
    Assert-NamedRuntime `
        -ExpectedVersion $targetVersion `
        -ExpectedTokenHash $tokenHash `
        -ExpectedAuthHash $authHash `
        -ExpectedOAuthPasswordHash $oauthPasswordHash `
        -ExpectedOAuthSecretHash $oauthSecretHash

    # Core upgrades are independent from Tunnel configuration. Commit the trial generation
    # first, then apply an invalid Token through the runtime command and prove that Tunnel
    # failure cannot roll back the already-healthy Core generation.
    Invoke-Installer -Archive $trialPayload.Archive -Checksum $trialPayload.Checksum
    Remove-Item -LiteralPath $namedTokenEnvMarker -Force -ErrorAction SilentlyContinue
    & $agentDockBinary tunnel configure `
        --runtime-root $runtimeDir `
        --mode named `
        --server-url $fixedUrl `
        --token-file $invalidTokenFile
    if ($LASTEXITCODE -eq 0) {
        throw 'Invalid Named Token unexpectedly reached ready state.'
    }

    Wait-Healthy -Url $healthUrl
    $invalidActive = Get-Content -LiteralPath $activeVersionPath -Raw | ConvertFrom-Json
    if ($invalidActive.state -ne 'committed' -or $invalidActive.active_version -ne $trialVersion) {
        throw "Invalid Named Token must not roll back a healthy Core generation: $($invalidActive | ConvertTo-Json -Compress)"
    }
    $invalidCore = Join-Path $runtimeDir "versions\$trialVersion\agentdock-core.exe"
    if ((Get-AgentDockVersion -BinaryPath $invalidCore) -ne $trialVersion) {
        throw "Committed Core does not report the expected trial version: $trialVersion"
    }
    Wait-TextFileContains `
        -Path (Join-Path $runtimeDir 'cloudflared.err.log') `
        -Expected 'Provided Tunnel token is not valid.'
    if (Test-Path -LiteralPath $namedTokenEnvMarker -PathType Leaf) {
        throw 'Invalid Named Token unexpectedly reached Tunnel ready state.'
    }
    if ((Get-FileHash -LiteralPath $tunnelTokenPath -Algorithm SHA256).Hash -eq $tokenHash) {
        throw 'Invalid Named Token update did not replace the protected Tunnel credential.'
    }
    if ((Get-FileHash -LiteralPath $authPath -Algorithm SHA256).Hash -ne $authHash -or
        (Get-FileHash -LiteralPath $oauthPasswordPath -Algorithm SHA256).Hash -ne $oauthPasswordHash -or
        (Get-FileHash -LiteralPath $oauthSecretPath -Algorithm SHA256).Hash -ne $oauthSecretHash) {
        throw 'Invalid Named Token update rotated unrelated AgentDock credentials.'
    }
    Assert-NoTunnelTokenInProcessArguments -Tokens @($stableTunnelToken, $invalidTunnelToken)

    # Reapply the valid Token through the runtime command. The same Core generation must
    # recover public readiness without another install or version transition.
    & $agentDockBinary tunnel configure `
        --runtime-root $runtimeDir `
        --mode named `
        --server-url $fixedUrl `
        --token-file $stableTokenFile
    if ($LASTEXITCODE -ne 0) {
        throw "Named Tunnel recovery failed with exit code $LASTEXITCODE."
    }
    $restoredTokenHash = (Get-FileHash -LiteralPath $tunnelTokenPath -Algorithm SHA256).Hash
    Assert-NamedRuntime `
        -ExpectedVersion $trialVersion `
        -ExpectedTokenHash $restoredTokenHash `
        -ExpectedAuthHash $authHash `
        -ExpectedOAuthPasswordHash $oauthPasswordHash `
        -ExpectedOAuthSecretHash $oauthSecretHash

    Write-Host "Windows Named Tunnel lifecycle passed: $sourceVersion repair -> $targetVersion upgrade -> $trialVersion soft-failure recovery"

    & $UninstallerPath `
        -InstallDir $installDir `
        -StartupValueName $startupName `
        -CloudflaredStartupValueName $cloudflaredStartupName `
        -TrayStartupValueName $trayStartupName
    if (Test-Path -LiteralPath $installDir) {
        throw 'Named Tunnel lifecycle uninstaller did not remove the install directory.'
    }
} catch {
    foreach ($path in @(
        $manifestPath,
        $activeVersionPath,
        $serverUrlPath,
        $namedServerUrlPath,
        $tunnelModePath,
        (Join-Path $runtimeDir 'cloudflared.err.log'),
        (Join-Path $runtimeDir 'logs\control-panel.err.log')
    )) {
        Write-Host "----- diagnostic: $path -----"
        if (Test-Path -LiteralPath $path -PathType Leaf) {
            Get-Content -LiteralPath $path -Raw | Write-Host
        } else {
            Write-Host '<missing>'
        }
    }
    throw
} finally {
    Stop-IsolatedRuntimeProcesses -RuntimeRoot $runtimeDir
    foreach ($name in @($startupName, $cloudflaredStartupName, $trayStartupName)) {
        Remove-ItemProperty -LiteralPath $runKey -Name $name -ErrorAction SilentlyContinue
    }
    if ($hadExistingTunnelRunValue) {
        Set-ItemProperty -LiteralPath $runKey -Name $cloudflaredStartupName -Value $existingTunnelRunValue
    }
    [Environment]::SetEnvironmentVariable('Path', $oldUserPath, 'User')
    $env:AGENTDOCK_HOME = $oldHome
    $env:AGENTDOCK_DEFAULT_DIR = $oldDefaultDir
    Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
}
