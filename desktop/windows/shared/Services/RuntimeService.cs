using System.ComponentModel;
using System.Diagnostics;
using System.IO;
using System.Net.Http;
using System.Security.Cryptography;
using System.Security.Principal;
using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;
using System.Xml.Linq;
using Microsoft.Win32;

namespace AgentDock.ControlPanel;

public sealed class RuntimeService : IDisposable
{
    private const string AuthEntropy = "agentdock.startup.v1";
    private const string OAuthPasswordEntropy = "agentdock.oauth.password.v1";
    private const string TunnelTokenEntropy = "agentdock.cloudflare.tunnel.v1";
    private const string RunKeyPath = @"Software\Microsoft\Windows\CurrentVersion\Run";
    private const string UpdateUiHandoffEnvironment = "AGENTDOCK_UPDATE_UI_HANDOFF";

    private static readonly JsonSerializerOptions JsonOptions = new()
    {
        PropertyNameCaseInsensitive = true,
        WriteIndented = true
    };

    private readonly HttpClient _httpClient = new() { Timeout = TimeSpan.FromSeconds(10) };

    public RuntimeService(string? runtimeRoot = null)
    {
        RuntimeRoot = string.IsNullOrWhiteSpace(runtimeRoot)
            ? ResolveRuntimeRoot()
            : Path.GetFullPath(runtimeRoot);
    }

    public string RuntimeRoot { get; }
    public string ManifestPath => Path.Combine(RuntimeRoot, "runtime.json");
    public string SettingsPath => Path.Combine(RuntimeRoot, "control-panel-settings.json");
    public string LogsDirectory => Path.Combine(RuntimeRoot, "logs");
    public string ConfigDirectory => RuntimeRoot;

    public async Task<RuntimeSnapshot> GetSnapshotAsync(
        CancellationToken cancellationToken = default,
        bool includeNexusConnection = false)
    {
        var manifest = await ReadRuntimeManifestAsync(cancellationToken) ?? new RuntimeManifest();
        var settings = await ReadControlPanelSettingsAsync(manifest, cancellationToken);

        var localOrigin = $"http://127.0.0.1:{settings.Port}";
        var localMcpUrl = localOrigin + "/mcp";
        var publicOrigin = ReadFirstNonEmpty(
            Path.Combine(RuntimeRoot, "quick-tunnel-url.txt"),
            Path.Combine(RuntimeRoot, "server-url.txt"));
        if (string.IsNullOrWhiteSpace(publicOrigin))
        {
            publicOrigin = manifest.PublicUrl;
        }
        if (string.IsNullOrWhiteSpace(publicOrigin) && Uri.TryCreate(manifest.PublicMcpUrl, UriKind.Absolute, out var manifestPublicUri))
        {
            publicOrigin = manifestPublicUri.GetLeftPart(UriPartial.Authority);
        }

        publicOrigin = publicOrigin.TrimEnd('/');
        var publicMcpUrl = string.IsNullOrWhiteSpace(publicOrigin) ? "" : publicOrigin + "/mcp";
        var savedNamedOrigin = ReadText(Path.Combine(RuntimeRoot, "named-server-url.txt")).TrimEnd('/');
        var binaryPath = ResolveCoreBinaryPath(manifest);
        var serviceStatus = await ReadCoreStatusAsync(binaryPath, cancellationToken);
        var version = await ReadCoreVersionAsync(binaryPath, cancellationToken);
        var coreRunning = serviceStatus?.Running == true;
        var healthy = serviceStatus?.Healthy == true;
        var nexus = ReadNexusDeviceStatus(manifest);
        var nexusConnected = includeNexusConnection && coreRunning && nexus.Paired && string.IsNullOrWhiteSpace(nexus.Error)
            && serviceStatus?.NexusConnected == true;
        var nativeTunnel = await ReadNativeTunnelStatusAsync(binaryPath, cancellationToken);
        var tunnelMode = string.IsNullOrWhiteSpace(nativeTunnel?.Mode)
            ? ReadText(Path.Combine(RuntimeRoot, "cloudflared-mode.txt"))
            : nativeTunnel!.Mode;
        if (string.IsNullOrWhiteSpace(tunnelMode))
        {
            tunnelMode = string.IsNullOrWhiteSpace(manifest.TunnelMode) ? "none" : manifest.TunnelMode;
        }
        if (!string.IsNullOrWhiteSpace(nativeTunnel?.PublicUrl))
        {
            publicOrigin = nativeTunnel.PublicUrl.TrimEnd('/');
            publicMcpUrl = publicOrigin + "/mcp";
        }
        var componentState = string.IsNullOrWhiteSpace(nativeTunnel?.DependencyState)
            ? "not_installed"
            : nativeTunnel!.DependencyState;

        return new RuntimeSnapshot(
            manifest,
            settings,
            version,
            coreRunning,
            healthy,
            nativeTunnel?.Running == true,
            localMcpUrl,
            publicOrigin,
            publicMcpUrl,
            savedNamedOrigin,
            tunnelMode,
            componentState,
            nativeTunnel?.ComponentVersion ?? "",
            IsCoreStartupEnabled(manifest),
            IsRunValuePresent(manifest.TrayStartupValueName, "AgentDockTray"),
            File.Exists(Path.Combine(RuntimeRoot, "cloudflared-token.dpapi")),
            nexus,
            nexusConnected,
            DateTimeOffset.Now,
            nativeTunnel?.ConnectionState ?? "",
            nativeTunnel?.ReadyConnections ?? 0,
            nativeTunnel?.RecoveryCount ?? 0);
    }

    internal async Task<NativeTunnelStatus?> ReadTunnelStatusAsync(CancellationToken cancellationToken = default)
    {
        var manifest = await ReadRuntimeManifestAsync(cancellationToken) ?? new RuntimeManifest();
        return await ReadNativeTunnelStatusAsync(ResolveCoreBinaryPath(manifest), cancellationToken);
    }

    public async Task<ControlPanelSettings> GetControlPanelSettingsAsync(
        CancellationToken cancellationToken = default)
    {
        var manifest = await ReadRuntimeManifestAsync(cancellationToken) ?? new RuntimeManifest();
        return await ReadControlPanelSettingsAsync(manifest, cancellationToken);
    }

    public async Task<NexusConnectionSnapshot> GetNexusConnectionSnapshotAsync(
        CancellationToken cancellationToken = default)
    {
        var manifest = await ReadRuntimeManifestAsync(cancellationToken) ?? new RuntimeManifest();
        var nexus = ReadNexusDeviceStatus(manifest);
        if (!nexus.Paired || !string.IsNullOrWhiteSpace(nexus.Error))
        {
            return new NexusConnectionSnapshot(nexus, false);
        }

        var binaryPath = ResolveCoreBinaryPath(manifest);
        var serviceStatus = await ReadCoreStatusAsync(binaryPath, cancellationToken);
        var connected = serviceStatus?.NexusConnected == true;
        return new NexusConnectionSnapshot(nexus, connected);
    }

    private async Task<ControlPanelSettings> ReadControlPanelSettingsAsync(
        RuntimeManifest manifest,
        CancellationToken cancellationToken)
    {
        var manifestPort = manifest.ListenPort is >= 1 and <= 65535 ? manifest.ListenPort : 8765;
        var settings = await ReadJsonAsync<ControlPanelSettings>(SettingsPath, cancellationToken);
        if (settings is null)
        {
            settings = new ControlPanelSettings { Port = manifestPort };
        }
        else if (settings.Port is < 1 or > 65535)
        {
            settings.Port = manifestPort;
        }

        if (string.IsNullOrWhiteSpace(settings.LogLevel))
        {
            settings.LogLevel = "info";
        }
        settings.McpAppsMode = string.IsNullOrWhiteSpace(settings.McpAppsMode)
            ? settings.LegacyMcpAppsEnabled == false ? "off" : "full"
            : settings.McpAppsMode.Trim().ToLowerInvariant();
        settings.LegacyMcpAppsEnabled = null;
        settings.AcpProfiles ??= [];
        if (settings.AcpProfiles.Count == 0)
        {
            // 旧 control-panel-settings.json 只在读取边界迁移；保存后只保留 Profiles。
            var legacy = await ReadJsonAsync<LegacyAcpControlPanelSettings>(SettingsPath, cancellationToken);
            var legacyKind = string.IsNullOrWhiteSpace(legacy?.AcpAgent)
                ? "codex"
                : NormalizeAcpAgent(legacy.AcpAgent);
            settings.AcpProfiles.Add(new AcpProfileSettings
            {
                Id = legacyKind,
                Kind = legacyKind,
                Command = legacy?.AcpCommand?.Trim() ?? "",
                Args = legacy?.AcpArgs is null ? [] : [.. legacy.AcpArgs],
                Enabled = true
            });
            settings.AcpDefaultProfile = legacyKind;
        }
        else
        {
            foreach (var profile in settings.AcpProfiles)
            {
                profile.Id = (profile.Id ?? "").Trim();
                profile.DisplayName = (profile.DisplayName ?? "").Trim();
                profile.Kind = NormalizeAcpAgent(profile.Kind);
                if (profile.Kind == "custom" && profile.DisplayName.Length == 0)
                {
                    profile.DisplayName = profile.Id;
                }
                profile.Command = (profile.Command ?? "").Trim();
                profile.Args ??= [];
            }
            settings.AcpDefaultProfile = (settings.AcpDefaultProfile ?? "").Trim();
            if (settings.AcpDefaultProfile.Length == 0)
            {
                settings.AcpDefaultProfile = settings.AcpProfiles.FirstOrDefault(profile => profile.Enabled)?.Id
                    ?? settings.AcpProfiles[0].Id;
            }
        }

        return settings;
    }

    public async Task<PublicEndpointCheckResult> CheckPublicEndpointAsync(
        string publicMcpUrl,
        CancellationToken cancellationToken = default)
    {
        if (!Uri.TryCreate(publicMcpUrl, UriKind.Absolute, out var publicUri) ||
            !string.Equals(publicUri.Scheme, Uri.UriSchemeHttps, StringComparison.OrdinalIgnoreCase) ||
            string.IsNullOrWhiteSpace(publicUri.Host))
        {
            return new PublicEndpointCheckResult(false, UiText.Get("InvalidPublicAddress"), null);
        }

        var healthUri = new UriBuilder(publicUri)
        {
            Path = "/healthz",
            Query = "",
            Fragment = ""
        }.Uri;

        using var request = new HttpRequestMessage(HttpMethod.Get, healthUri);
        request.Headers.TryAddWithoutValidation("Accept", "application/json");
        request.Headers.TryAddWithoutValidation("Cache-Control", "no-cache");

        using var timeout = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
        timeout.CancelAfter(TimeSpan.FromSeconds(8));
        var stopwatch = Stopwatch.StartNew();

        try
        {
            using var response = await _httpClient.SendAsync(request, timeout.Token);
            stopwatch.Stop();
            var latency = Math.Max(0, (long)Math.Round(stopwatch.Elapsed.TotalMilliseconds));

            if (!response.IsSuccessStatusCode)
            {
                return new PublicEndpointCheckResult(
                    false,
                    UiText.Format("AccessFailed", $"HTTP {(int)response.StatusCode}"),
                    latency,
                    (int)response.StatusCode);
            }

            await using var stream = await response.Content.ReadAsStreamAsync(timeout.Token);
            using var payload = await JsonDocument.ParseAsync(stream, cancellationToken: timeout.Token);
            var healthy = payload.RootElement.TryGetProperty("ok", out var ok) && ok.ValueKind == JsonValueKind.True;
            if (!healthy)
            {
                return new PublicEndpointCheckResult(
                    false,
                    UiText.Format("AccessFailed", "invalid health response"),
                    latency,
                    (int)response.StatusCode);
            }

            return new PublicEndpointCheckResult(
                true,
                UiText.Format("AccessSuccess", healthUri.Host, latency),
                latency,
                (int)response.StatusCode);
        }
        catch (OperationCanceledException) when (!cancellationToken.IsCancellationRequested)
        {
            return new PublicEndpointCheckResult(false, UiText.Get("AccessTimeout"), null);
        }
        catch (Exception ex)
        {
            return new PublicEndpointCheckResult(false, UiText.Format("AccessFailed", ex.Message), null);
        }
    }

    public async Task<RuntimeDashboardSnapshot> GetDashboardAsync(
        RuntimeSnapshot snapshot,
        CancellationToken cancellationToken = default)
    {
        if (!snapshot.CoreRunning || !snapshot.Healthy ||
            !TryCreateLoopbackRuntimeUri(snapshot.LocalMcpUrl, "/internal/runtime/overview", out var overviewUri) ||
            !TryCreateLoopbackRuntimeUri(snapshot.LocalMcpUrl, "/internal/runtime/diagnostics", out var diagnosticsUri))
        {
            return RuntimeDashboardSnapshot.Empty;
        }

        var bearerToken = ReadBearerToken();
        var overviewTask = ReadRuntimeApiAsync<RuntimeOverviewPayload>(overviewUri, bearerToken, cancellationToken);
        var diagnosticsTask = ReadRuntimeApiAsync<RuntimeDiagnosticsPayload>(diagnosticsUri, bearerToken, cancellationToken);
        await Task.WhenAll(overviewTask, diagnosticsTask);

        var overview = await overviewTask;
        var diagnostics = await diagnosticsTask;
        return new RuntimeDashboardSnapshot(
            overview is not null,
            diagnostics is not null,
            overview?.Skills.Count ?? 0,
            overview?.Mcp.Count ?? 0,
            overview?.Plugins.Count ?? 0,
            diagnostics?.RecentCalls ?? []);
    }

    public async Task<RuntimeAnalyticsPayload?> GetRuntimeAnalyticsAsync(
        RuntimeSnapshot snapshot,
        CancellationToken cancellationToken = default)
    {
        if (!snapshot.CoreRunning || !snapshot.Healthy ||
            !TryCreateLoopbackRuntimeUri(snapshot.LocalMcpUrl, "/internal/runtime/analytics", out var analyticsUri))
        {
            return null;
        }

        return await ReadRuntimeApiAsync<RuntimeAnalyticsPayload>(
            analyticsUri,
            ReadBearerToken(),
            cancellationToken);
    }

    public string ReadBearerToken() => ReadProtectedText(Path.Combine(RuntimeRoot, "auth-token.dpapi"), AuthEntropy);
    public string ReadOAuthPassword() => ReadProtectedText(Path.Combine(RuntimeRoot, "oauth-password.dpapi"), OAuthPasswordEntropy);
    public string ReadTunnelToken() => ReadProtectedText(Path.Combine(RuntimeRoot, "cloudflared-token.dpapi"), TunnelTokenEntropy);

    public async Task<RuntimeExtensionOverview> GetRuntimeExtensionOverviewAsync(
        string localMcpUrl,
        CancellationToken cancellationToken = default)
    {
        if (!Uri.TryCreate(localMcpUrl, UriKind.Absolute, out var localUri) ||
            localUri.Scheme != Uri.UriSchemeHttp ||
            !IsLoopbackHost(localUri.Host))
        {
            return RuntimeExtensionOverview.Unavailable;
        }

        var overviewUri = new UriBuilder(localUri)
        {
            Path = "/internal/runtime/overview",
            Query = "",
            Fragment = ""
        }.Uri;

        try
        {
            using var request = new HttpRequestMessage(HttpMethod.Get, overviewUri);
            var bearer = ReadBearerToken();
            if (!string.IsNullOrWhiteSpace(bearer))
            {
                request.Headers.TryAddWithoutValidation("Authorization", "Bearer " + bearer);
            }

            using var response = await _httpClient.SendAsync(
                request,
                HttpCompletionOption.ResponseHeadersRead,
                cancellationToken);
            if (!response.IsSuccessStatusCode)
            {
                return RuntimeExtensionOverview.Unavailable;
            }

            var body = await response.Content.ReadAsStringAsync(cancellationToken);
            var payload = JsonSerializer.Deserialize<RuntimeOverviewPayload>(body, JsonOptions);
            if (payload is null)
            {
                return RuntimeExtensionOverview.Unavailable;
            }

            return new RuntimeExtensionOverview(
                true,
                Math.Max(0, payload.Skills.Count),
                Math.Max(0, payload.Plugins.Count),
                payload.Plugins.Available,
                Math.Max(0, payload.Mcp.Count));
        }
        catch (OperationCanceledException) when (cancellationToken.IsCancellationRequested)
        {
            throw;
        }
        catch (Exception ex) when (ex is HttpRequestException or TaskCanceledException or IOException or JsonException)
        {
            return RuntimeExtensionOverview.Unavailable;
        }
    }

    public AcpAdapterResolution ResolveAcpAdapter(
        string agent,
        string configuredCommand = "",
        IReadOnlyList<string>? configuredArguments = null) =>
        AcpAdapterResolver.Resolve(agent, RuntimeRoot, configuredCommand, configuredArguments);

    public async Task RunActionAsync(string action, CancellationToken cancellationToken = default)
    {
        switch (action)
        {
            case "start":
                await RunRuntimeStageAsync("core", "start", () => RunCoreActionAsync("start", cancellationToken));
                await RunRuntimeStageAsync("tunnel", "start", () => RunTunnelActionAsync("start", cancellationToken));
                break;
            case "stop":
                await RunRuntimeStageAsync("tunnel", "stop", () => RunTunnelActionAsync("stop", cancellationToken));
                await RunRuntimeStageAsync("core", "stop", () => RunCoreActionAsync("stop", cancellationToken));
                break;
            case "restart":
                var mode = ReadText(Path.Combine(RuntimeRoot, "cloudflared-mode.txt")).ToLowerInvariant();
                if (mode == "quick")
                {
                    // Quick Tunnel 重建会清理旧地址、重启核心、等待新地址并再次应用 OAuth Origin。
                    await RunRuntimeStageAsync(
                        "tunnel",
                        "regenerate",
                        () => RunTunnelActionAsync("regenerate", cancellationToken));
                }
                else
                {
                    await RunRuntimeStageAsync("tunnel", "stop", () => RunTunnelActionAsync("stop", cancellationToken));
                    await RunRuntimeStageAsync("core", "restart", () => RunCoreActionAsync("restart", cancellationToken));
                    await RunRuntimeStageAsync("tunnel", "start", () => RunTunnelActionAsync("start", cancellationToken));
                }
                break;
            default:
                throw new ArgumentOutOfRangeException(nameof(action), action, UiText.Get("UnsupportedRuntimeAction"));
        }
    }

    internal void RecordControlPanelFailure(string source, string action, Exception exception) =>
        ControlPanelDiagnostics.RecordFailure(RuntimeRoot, source, action, exception);

    private static async Task RunRuntimeStageAsync(string component, string stageAction, Func<Task> stage)
    {
        try
        {
            await stage();
        }
        catch (OperationCanceledException)
        {
            throw;
        }
        catch (Exception ex)
        {
            throw new RuntimeActionStageException(component, stageAction, ex);
        }
    }

    public async Task<UpdateCheckResult> CheckForUpdatesAsync(CancellationToken cancellationToken = default)
    {
        var binaryPath = await ResolveCoreBinaryAsync(cancellationToken);
        var startInfo = CreateRedirectedProcessStartInfo(binaryPath);
        startInfo.ArgumentList.Add("update");
        startInfo.ArgumentList.Add("--check");
        var output = await RunProcessAsync(startInfo, cancellationToken);
        try
        {
            return JsonSerializer.Deserialize<UpdateCheckResult>(output, JsonOptions)
                ?? throw new JsonException(UiText.Get("EmptyUpdateCheckResult"));
        }
        catch (JsonException ex)
        {
            throw new InvalidOperationException(UiText.Get("ParseUpdateCheckFailed"), ex);
        }
    }

    public async Task<UpdateRunResult> RunUpdateAsync(
        IProgress<UpdateProgress>? progress,
        CancellationToken cancellationToken = default)
    {
        var binaryPath = await ResolveCoreBinaryAsync(cancellationToken);
        var startInfo = CreateRedirectedProcessStartInfo(binaryPath);
        startInfo.ArgumentList.Add("update");
        startInfo.ArgumentList.Add("--progress-json");
        startInfo.Environment[UpdateUiHandoffEnvironment] = "1";
        return await RunUpdateProcessAsync(startInfo, progress, cancellationToken);
    }

    internal async Task<UpdateTransactionState?> ReadUpdateUiHandoffTransactionAsync(
        CancellationToken cancellationToken = default)
    {
        var transaction = await ReadJsonAsync<UpdateTransactionState>(
            Path.Combine(RuntimeRoot, "update", "transaction.json"),
            cancellationToken);
        if (transaction is null ||
            transaction.SchemaVersion != 1 ||
            !string.Equals(transaction.Platform, "windows", StringComparison.OrdinalIgnoreCase) ||
            string.IsNullOrWhiteSpace(transaction.TransactionId) ||
            transaction.Windows?.ProgressUiHandoff != true)
        {
            return null;
        }

        var acknowledgement = await ReadJsonAsync<UpdateUiHandoffAck>(
            Path.Combine(RuntimeRoot, "update", "ui-handoff-ack.json"),
            cancellationToken);
        if (acknowledgement is not null &&
            acknowledgement.SchemaVersion == 1 &&
            string.Equals(
                acknowledgement.TransactionId,
                transaction.TransactionId,
                StringComparison.OrdinalIgnoreCase))
        {
            return null;
        }

        return transaction.State.ToLowerInvariant() switch
        {
            "staged" or "trial" or "rolling_back" or "committed" or "rolled_back" or "failed" => transaction,
            _ => null
        };
    }

    internal async Task<UpdateTerminalResult?> ReadUpdateTerminalResultAsync(
        string transactionId,
        CancellationToken cancellationToken = default)
    {
        if (string.IsNullOrWhiteSpace(transactionId))
        {
            return null;
        }
        var result = await ReadJsonAsync<UpdateTerminalResult>(
            Path.Combine(RuntimeRoot, "update", "result.json"),
            cancellationToken);
        if (result is null ||
            result.SchemaVersion != 1 ||
            !string.Equals(result.Platform, "windows", StringComparison.OrdinalIgnoreCase) ||
            !string.Equals(result.TransactionId, transactionId, StringComparison.OrdinalIgnoreCase))
        {
            // transaction.json is the durable commit point. result.json is a projection and
            // can legitimately lag it if the machine stops between the two atomic writes.
            // A terminal transaction contains the same fields this UI needs, so fall back to
            // the journal instead of reporting a false four-minute result timeout.
            result = await ReadJsonAsync<UpdateTerminalResult>(
                Path.Combine(RuntimeRoot, "update", "transaction.json"),
                cancellationToken);
        }
        if (result is null ||
            result.SchemaVersion != 1 ||
            !string.Equals(result.Platform, "windows", StringComparison.OrdinalIgnoreCase) ||
            !string.Equals(result.TransactionId, transactionId, StringComparison.OrdinalIgnoreCase))
        {
            return null;
        }
        return result.State.ToLowerInvariant() switch
        {
            "committed" or "rolled_back" or "failed" => result,
            _ => null
        };
    }

    internal async Task AcknowledgeUpdateUiHandoffAsync(
        string transactionId,
        CancellationToken cancellationToken = default)
    {
        if (string.IsNullOrWhiteSpace(transactionId))
        {
            return;
        }

        string? temporaryPath = null;
        try
        {
            var updateDirectory = Path.Combine(RuntimeRoot, "update");
            Directory.CreateDirectory(updateDirectory);
            var acknowledgementPath = Path.Combine(updateDirectory, "ui-handoff-ack.json");
            temporaryPath = acknowledgementPath + $".tmp.{Guid.NewGuid():N}";
            var acknowledgement = new UpdateUiHandoffAck
            {
                TransactionId = transactionId.Trim()
            };
            await File.WriteAllTextAsync(
                temporaryPath,
                JsonSerializer.Serialize(acknowledgement, JsonOptions),
                new UTF8Encoding(false),
                cancellationToken);
            File.Move(temporaryPath, acknowledgementPath, overwrite: true);
        }
        catch (Exception ex) when (ex is IOException or UnauthorizedAccessException)
        {
            // UI acknowledgement is best-effort. If it cannot be persisted, the next Tray launch
            // may show the terminal result again, which is safer than hiding a completed transaction.
        }
        finally
        {
            if (!string.IsNullOrWhiteSpace(temporaryPath))
            {
                try
                {
                    File.Delete(temporaryPath);
                }
                catch (IOException)
                {
                    // The atomic move already succeeded or another cleanup can retry later.
                }
                catch (UnauthorizedAccessException)
                {
                    // Keep the terminal result visible even if best-effort temp cleanup is denied.
                }
            }
        }
    }

    // 消费完整安装器更新交接标记（update/installer-handoff.json），用于安装器完成升级并拉起新版托盘后展示一次完成提示。
    internal async Task<string?> ConsumeInstallerUpdateCompletionAsync(
        CancellationToken cancellationToken = default)
    {
        var markerPath = Path.Combine(RuntimeRoot, "update", "installer-handoff.json");
        if (!File.Exists(markerPath))
        {
            return null;
        }

        var consumedPath = markerPath + $".consumed.{Guid.NewGuid():N}";
        try
        {
            // 先移出固定路径再读取，确保无论成功与否都不会在后续启动里重复弹窗/通知。
            File.Move(markerPath, consumedPath, overwrite: true);
        }
        catch (Exception ex) when (ex is IOException or UnauthorizedAccessException)
        {
            return null;
        }

        try
        {
            var marker = await ReadJsonAsync<InstallerUpdateHandoffMarker>(consumedPath, cancellationToken);
            if (marker is null || marker.SchemaVersion != 1 || string.IsNullOrWhiteSpace(marker.TargetVersion))
            {
                return null;
            }

            var manifest = await ReadRuntimeManifestAsync(cancellationToken) ?? new RuntimeManifest();
            var binaryPath = ResolveCoreBinaryPath(manifest);
            var installedVersion = await ReadCoreVersionAsync(binaryPath, cancellationToken);
            if (!UpdateProgressStreamTracker.ShouldNotifyInstallerUpdateCompletion(
                    marker.TargetVersion,
                    marker.CreatedAt,
                    installedVersion,
                    DateTimeOffset.UtcNow))
            {
                return null;
            }

            var displayVersion = marker.TargetVersion.Trim();
            if (!displayVersion.StartsWith('v') && !displayVersion.StartsWith('V'))
            {
                displayVersion = "v" + displayVersion;
            }
            return UiText.Format("UpdateCompletedVersion", displayVersion);
        }
        finally
        {
            try
            {
                File.Delete(consumedPath);
            }
            catch (IOException)
            {
            }
            catch (UnauthorizedAccessException)
            {
            }
        }
    }

    public async Task SetTunnelModeAsync(
        string mode,
        string serverUrl,
        string tunnelToken,
        CancellationToken cancellationToken = default)
    {
        var arguments = new List<string>
        {
            "configure",
            "--mode", mode,
            "--server-url", serverUrl ?? ""
        };
        string? secretFile = null;
        try
        {
            if (!string.IsNullOrWhiteSpace(tunnelToken))
            {
                secretFile = await WriteSecretFileAsync(tunnelToken, cancellationToken);
                arguments.AddRange(["--token-file", secretFile]);
            }

            await RunNativeAgentDockAsync("tunnel", arguments, cancellationToken);
        }
        finally
        {
            DeleteSecretFile(secretFile);
        }
    }

    public Task RegenerateQuickTunnelAsync(CancellationToken cancellationToken = default) =>
        RunTunnelActionAsync("regenerate", cancellationToken);

    public async Task<ComponentStatus> GetCloudflaredComponentStatusAsync(CancellationToken cancellationToken = default)
    {
        var binaryPath = await ResolveCoreBinaryAsync(cancellationToken);
        var startInfo = CreateRedirectedProcessStartInfo(binaryPath);
        foreach (var argument in new[] { "component", "status", "cloudflared", "--runtime-root", RuntimeRoot, "--json" })
        {
            startInfo.ArgumentList.Add(argument);
        }
        var output = await RunProcessAsync(startInfo, cancellationToken);
        return JsonSerializer.Deserialize<ComponentStatus>(output, JsonOptions)
            ?? new ComponentStatus { State = "broken", Detail = UiText.Get("ComponentStatusUnavailable") };
    }

    public Task<ComponentStatus> InstallCloudflaredComponentAsync(
        IProgress<ComponentProgress>? progress = null,
        CancellationToken cancellationToken = default) =>
        RunCloudflaredComponentActionAsync("install", progress, cancellationToken);

    public Task<ComponentStatus> UpdateCloudflaredComponentAsync(
        IProgress<ComponentProgress>? progress = null,
        CancellationToken cancellationToken = default) =>
        RunCloudflaredComponentActionAsync("update", progress, cancellationToken);

    public async Task<ComponentStatus> UninstallCloudflaredComponentAsync(CancellationToken cancellationToken = default)
    {
        if (SnapshotTunnelModeForUninstallGuard(await GetSnapshotAsync(cancellationToken)) is "quick" or "named")
        {
            await SetTunnelModeAsync("none", "", "", cancellationToken);
        }
        return await RunCloudflaredComponentActionAsync("uninstall", null, cancellationToken);
    }

    private static string SnapshotTunnelModeForUninstallGuard(RuntimeSnapshot snapshot) =>
        snapshot.TunnelMode.Trim().ToLowerInvariant();

    private async Task<ComponentStatus> RunCloudflaredComponentActionAsync(
        string action,
        IProgress<ComponentProgress>? progress,
        CancellationToken cancellationToken)
    {
        var binaryPath = await ResolveCoreBinaryAsync(cancellationToken);
        var startInfo = CreateRedirectedProcessStartInfo(binaryPath);
        foreach (var argument in new[] { "component", action, "cloudflared", "--runtime-root", RuntimeRoot })
        {
            startInfo.ArgumentList.Add(argument);
        }
        if (action is "install" or "update")
        {
            startInfo.ArgumentList.Add("--progress-json");
        }
        else
        {
            startInfo.ArgumentList.Add("--json");
        }

        using var process = Process.Start(startInfo)
            ?? throw new InvalidOperationException(UiText.Format("ProcessStartFailed", startInfo.FileName));
        var errorTask = process.StandardError.ReadToEndAsync(cancellationToken);
        ComponentStatus? status = null;
        while (await process.StandardOutput.ReadLineAsync(cancellationToken) is { } line)
        {
            if (string.IsNullOrWhiteSpace(line))
            {
                continue;
            }
            try
            {
                using var document = JsonDocument.Parse(line);
                var root = document.RootElement;
                if (root.TryGetProperty("type", out _))
                {
                    var stage = root.TryGetProperty("stage", out var stageElement) ? stageElement.GetString() ?? "" : "";
                    var bytes = root.TryGetProperty("bytes", out var bytesElement) && bytesElement.TryGetInt64(out var parsedBytes) ? parsedBytes : 0;
                    var total = root.TryGetProperty("total", out var totalElement) && totalElement.TryGetInt64(out var parsedTotal) ? parsedTotal : 0;
                    progress?.Report(new ComponentProgress(stage, bytes, total));
                }
                else
                {
                    status = JsonSerializer.Deserialize<ComponentStatus>(line, JsonOptions);
                }
            }
            catch (JsonException)
            {
                // component CLI 的协议输出应是逐行 JSON；异常行不直接展示给普通用户，
                // 最终失败仍由退出码和 stderr 归一化为一个错误。
            }
        }
        await process.WaitForExitAsync(cancellationToken);
        var error = (await errorTask).Trim();
        if (process.ExitCode != 0)
        {
            throw new InvalidOperationException(string.IsNullOrWhiteSpace(error)
                ? UiText.Get("ComponentOperationFailed")
                : ControlPanelDiagnostics.LastNonEmptyLine(error));
        }
        return status ?? await GetCloudflaredComponentStatusAsync(cancellationToken);
    }

    public async Task SaveSettingsAsync(
        ControlPanelSettings settings,
        CancellationToken cancellationToken = default)
    {
        var arguments = new List<string>
        {
            "update",
            "--port", settings.Port.ToString(),
            "--log-level", settings.LogLevel,
            "--oauth-access-token-ttl", settings.OAuthAccessTokenTtl ?? "",
            "--mcp-apps-mode", settings.McpAppsMode,
            $"--browser-enabled={settings.BrowserEnabled.ToString().ToLowerInvariant()}",
            "--browser-cdp-url", settings.BrowserCdpUrl ?? "",
            $"--browser-reuse-existing-cdp={settings.BrowserReuseExistingCdp.ToString().ToLowerInvariant()}",
            $"--acp-enabled={settings.AcpEnabled.ToString().ToLowerInvariant()}",
            "--acp-profiles-json", JsonSerializer.Serialize(settings.AcpProfiles ?? []),
            "--acp-default-profile", settings.AcpDefaultProfile ?? "",
            "--acp-max-concurrent-prompts", settings.AcpMaxConcurrentPrompts.ToString()
        };
        await RunNativeAgentDockAsync("config", arguments, cancellationToken);
    }

    public async Task PairNexusAsync(string endpoint, string pairingCode, CancellationToken cancellationToken = default)
    {
        endpoint = endpoint.Trim();
        pairingCode = pairingCode.Trim();
        if (endpoint.Length == 0 || pairingCode.Length == 0)
        {
            throw new InvalidOperationException(UiText.Get("NexusPairingRequired"));
        }

        var manifest = await ReadRuntimeManifestAsync(cancellationToken) ?? new RuntimeManifest();
        var binaryPath = await ResolveCoreBinaryAsync(cancellationToken);
        var startInfo = CreateRedirectedProcessStartInfo(binaryPath);
        foreach (var argument in new[] { "nexus", "pair", "--endpoint", endpoint, "--code", pairingCode,
            "--agentdock-home", ResolveAgentDockHome(manifest) })
        {
            startInfo.ArgumentList.Add(argument);
        }
        _ = await RunProcessAsync(startInfo, cancellationToken);
        await RunCoreActionAsync("restart", cancellationToken);
    }

    public Task SetStartupAsync(string component, bool enabled, CancellationToken cancellationToken = default)
    {
        if (component is not ("core" or "tray"))
        {
            throw new ArgumentOutOfRangeException(nameof(component), component, UiText.Get("UnsupportedStartupComponent"));
        }
        return RunNativeAgentDockAsync(
            "service",
            ["autostart", "--component", component, "--enabled", enabled ? "true" : "false"],
            cancellationToken);
    }

    public async Task SetPrivilegeModeAsync(bool elevated, CancellationToken cancellationToken = default)
    {
        var manifest = await ReadRuntimeManifestAsync(cancellationToken)
            ?? throw new InvalidOperationException(UiText.Get("RuntimeJsonMissing"));
        var wasElevated = string.Equals(manifest.PrivilegeMode, "elevated", StringComparison.OrdinalIgnoreCase);
        if (wasElevated == elevated)
        {
            return;
        }

        var snapshot = await GetSnapshotAsync(cancellationToken);
        var backupDirectory = Path.Combine(Path.GetTempPath(), $"agentdock-privilege-{Guid.NewGuid():N}");
        var taskTransitionPrepared = false;
        Directory.CreateDirectory(backupDirectory);

        try
        {
            await RunTaskAdminTransitionAsync(
                elevated ? "prepare-elevated" : "prepare-standard",
                manifest,
                backupDirectory,
                cancellationToken);
            taskTransitionPrepared = true;

            // 任务迁移完成后再切换 manifest，避免普通控制链提前把半完成状态当成新模式。
            await WritePrivilegeModeAsync(elevated, cancellationToken);
            if (elevated)
            {
                SetStandardCoreStartup(manifest, enabled: false);

                // 任务创建时默认禁用。若 Core 当前正在运行，则临时启用任务用于启动；
                // 最后再恢复原本的开机启动选择，从而让“当前运行”和“开机启动”保持彼此独立。
                if (snapshot.CoreStartupEnabled || snapshot.CoreRunning)
                {
                    await SetStartupAsync("core", true, cancellationToken);
                }
                if (snapshot.CoreRunning)
                {
                    await RunCoreActionAsync("start", cancellationToken);
                }
                if (!snapshot.CoreStartupEnabled)
                {
                    await SetStartupAsync("core", false, cancellationToken);
                }
            }
            else
            {
                SetStandardCoreStartup(manifest, snapshot.CoreStartupEnabled);
                if (snapshot.CoreRunning)
                {
                    await RunCoreActionAsync("start", cancellationToken);
                }
            }
        }
        catch (Exception transitionError)
        {
            if (!taskTransitionPrepared)
            {
                throw;
            }

            try
            {
                await RunTaskAdminTransitionAsync("restore", manifest, backupDirectory, cancellationToken);
                await WritePrivilegeModeAsync(wasElevated, cancellationToken);
                SetStandardCoreStartup(manifest, !wasElevated && snapshot.CoreStartupEnabled);
                if (!wasElevated && snapshot.CoreRunning)
                {
                    await RunCoreActionAsync("start", cancellationToken);
                }
            }
            catch (Exception rollbackError)
            {
                throw new AggregateException(UiText.Get("PrivilegeSwitchRollbackFailed"), transitionError, rollbackError);
            }
            throw;
        }
        finally
        {
            try
            {
                Directory.Delete(backupDirectory, recursive: true);
            }
            catch
            {
            }
        }
    }

    public async Task<UrlTestResult> TestUrlAsync(string value, CancellationToken cancellationToken = default)
    {
        if (!Uri.TryCreate(value, UriKind.Absolute, out var uri) ||
            (uri.Scheme != Uri.UriSchemeHttp && uri.Scheme != Uri.UriSchemeHttps))
        {
            return new UrlTestResult(false, null, TimeSpan.Zero, UiText.Get("InvalidPublicAddress"));
        }

        var healthUri = new UriBuilder(uri) { Path = "/healthz", Query = "", Fragment = "" }.Uri;
        var stopwatch = Stopwatch.StartNew();
        try
        {
            using var request = new HttpRequestMessage(HttpMethod.Get, healthUri);
            using var response = await _httpClient.SendAsync(request, HttpCompletionOption.ResponseHeadersRead, cancellationToken);
            stopwatch.Stop();
            var success = response.IsSuccessStatusCode;
            return new UrlTestResult(
                success,
                (int)response.StatusCode,
                stopwatch.Elapsed,
                success ? UiText.Format("AccessSuccess", (int)response.StatusCode, stopwatch.ElapsedMilliseconds) : UiText.Format("AccessFailed", (int)response.StatusCode));
        }
        catch (Exception ex) when (ex is HttpRequestException or TaskCanceledException)
        {
            stopwatch.Stop();
            return new UrlTestResult(false, null, stopwatch.Elapsed, ex is TaskCanceledException ? UiText.Get("AccessTimeout") : ex.Message);
        }
    }

    public void OpenLogsDirectory() => OpenDirectory(LogsDirectory);
    public void OpenConfigDirectory() => OpenDirectory(ConfigDirectory);

    private static bool IsLoopbackHost(string host) =>
        string.Equals(host, "localhost", StringComparison.OrdinalIgnoreCase) ||
        string.Equals(host, "127.0.0.1", StringComparison.OrdinalIgnoreCase) ||
        string.Equals(host, "::1", StringComparison.OrdinalIgnoreCase);

    private static bool TryCreateLoopbackRuntimeUri(string localMcpUrl, string path, out Uri uri)
    {
        uri = null!;
        if (!Uri.TryCreate(localMcpUrl, UriKind.Absolute, out var localUri) ||
            localUri.Scheme != Uri.UriSchemeHttp ||
            !IsLoopbackHost(localUri.Host))
        {
            return false;
        }

        uri = new UriBuilder(localUri)
        {
            Path = path,
            Query = "",
            Fragment = ""
        }.Uri;
        return true;
    }

    private async Task<T?> ReadRuntimeApiAsync<T>(
        Uri uri,
        string bearerToken,
        CancellationToken cancellationToken)
        where T : class
    {
        try
        {
            using var request = new HttpRequestMessage(HttpMethod.Get, uri);
            if (!string.IsNullOrWhiteSpace(bearerToken))
            {
                request.Headers.Authorization =
                    new System.Net.Http.Headers.AuthenticationHeaderValue("Bearer", bearerToken);
            }
            using var response = await _httpClient.SendAsync(request, cancellationToken);
            if (!response.IsSuccessStatusCode)
            {
                return null;
            }
            await using var stream = await response.Content.ReadAsStreamAsync(cancellationToken);
            return await JsonSerializer.DeserializeAsync<T>(stream, JsonOptions, cancellationToken);
        }
        catch (OperationCanceledException) when (!cancellationToken.IsCancellationRequested)
        {
            return null;
        }
        catch (HttpRequestException)
        {
            return null;
        }
        catch (JsonException)
        {
            return null;
        }
    }

    private async Task<RuntimeManifest?> ReadRuntimeManifestAsync(CancellationToken cancellationToken)
    {
        var manifest = await ReadJsonAsync<RuntimeManifest>(ManifestPath, cancellationToken);
        if (manifest is null)
        {
            return null;
        }

        // runtime.json 的实际目录才是当前安装位置。打包应用文件系统重定向可能让
        // 安装时记录的绝对路径失效，因此先把属于旧 install_root 的路径整体重定位。
        var recordedRoot = manifest.InstallRoot;
        manifest.BinaryPath = ResolveRuntimeManagedPath(
            recordedRoot,
            manifest.BinaryPath,
            Path.Combine("bin", "agentdock.exe"),
            required: true);
        manifest.TrayBinaryPath = ResolveRuntimeManagedPath(
            recordedRoot,
            manifest.TrayBinaryPath,
            Path.Combine("bin", "agentdock-tray.exe"));
        manifest.LauncherPath = ResolveRuntimeManagedPath(
            recordedRoot,
            manifest.LauncherPath,
            "start-agentdock.ps1");
        manifest.InstallRoot = RuntimeRoot;
        return manifest;
    }

    private string ResolveRuntimeManagedPath(
        string? recordedRoot,
        string? recordedPath,
        string fallbackRelativePath,
        bool required = false)
    {
        var fallbackPath = Path.GetFullPath(Path.Combine(RuntimeRoot, fallbackRelativePath));
        var candidate = recordedPath?.Trim() ?? "";
        if (string.IsNullOrWhiteSpace(candidate))
        {
            return required || File.Exists(fallbackPath) ? fallbackPath : "";
        }

        var managedPath = IsPathWithinRoot(RuntimeRoot, candidate) ||
            (!string.IsNullOrWhiteSpace(recordedRoot) && IsPathWithinRoot(recordedRoot, candidate));
        if (!string.IsNullOrWhiteSpace(recordedRoot) &&
            IsPathWithinRoot(recordedRoot, candidate) &&
            !PathsEqual(recordedRoot, RuntimeRoot))
        {
            candidate = RebaseRuntimePath(recordedRoot, candidate);
        }

        if (File.Exists(candidate))
        {
            return Path.GetFullPath(candidate);
        }
        if (managedPath && File.Exists(fallbackPath))
        {
            return fallbackPath;
        }
        return candidate;
    }

    private static bool IsPathWithinRoot(string root, string path)
    {
        try
        {
            var relative = Path.GetRelativePath(Path.GetFullPath(root), Path.GetFullPath(path));
            return !Path.IsPathRooted(relative) &&
                !string.Equals(relative, "..", StringComparison.Ordinal) &&
                !relative.StartsWith($"..{Path.DirectorySeparatorChar}", StringComparison.Ordinal) &&
                !relative.StartsWith($"..{Path.AltDirectorySeparatorChar}", StringComparison.Ordinal) &&
                !string.Equals(relative, ".", StringComparison.Ordinal);
        }
        catch (Exception ex) when (ex is ArgumentException or NotSupportedException or PathTooLongException)
        {
            return false;
        }
    }

    private string RebaseRuntimePath(string recordedRoot, string recordedPath)
    {
        try
        {
            var relative = Path.GetRelativePath(Path.GetFullPath(recordedRoot), Path.GetFullPath(recordedPath));
            if (Path.IsPathRooted(relative) ||
                string.Equals(relative, "..", StringComparison.Ordinal) ||
                relative.StartsWith($"..{Path.DirectorySeparatorChar}", StringComparison.Ordinal) ||
                relative.StartsWith($"..{Path.AltDirectorySeparatorChar}", StringComparison.Ordinal))
            {
                return recordedPath;
            }
            return Path.GetFullPath(Path.Combine(RuntimeRoot, relative));
        }
        catch (Exception ex) when (ex is ArgumentException or NotSupportedException or PathTooLongException)
        {
            return recordedPath;
        }
    }

    private static bool PathsEqual(string left, string right)
    {
        try
        {
            return string.Equals(
                Path.TrimEndingDirectorySeparator(Path.GetFullPath(left)),
                Path.TrimEndingDirectorySeparator(Path.GetFullPath(right)),
                StringComparison.OrdinalIgnoreCase);
        }
        catch (Exception ex) when (ex is ArgumentException or NotSupportedException or PathTooLongException)
        {
            return false;
        }
    }

    private async Task<string> ResolveCoreBinaryAsync(CancellationToken cancellationToken)
    {
        var manifest = await ReadRuntimeManifestAsync(cancellationToken);
        var binaryPath = ResolveCoreBinaryPath(manifest);
        if (!File.Exists(binaryPath))
        {
            throw new FileNotFoundException(UiText.Format("CoreBinaryMissing", binaryPath), binaryPath);
        }
        return binaryPath;
    }

    private string ResolveCoreBinaryPath(RuntimeManifest? manifest)
    {
        var rootRelativePath = Path.Combine(RuntimeRoot, "bin", "agentdock.exe");
        var binaryPath = manifest?.BinaryPath;
        if (string.IsNullOrWhiteSpace(binaryPath))
        {
            return rootRelativePath;
        }
        return !File.Exists(binaryPath) && File.Exists(rootRelativePath)
            ? rootRelativePath
            : binaryPath;
    }

    private async Task RunTaskAdminTransitionAsync(
        string action,
        RuntimeManifest manifest,
        string backupDirectory,
        CancellationToken cancellationToken)
    {
        var taskName = string.IsNullOrWhiteSpace(manifest.AgentDockTaskName)
            ? "AgentDock"
            : manifest.AgentDockTaskName.Trim();
        var trayBinary = string.IsNullOrWhiteSpace(manifest.TrayBinaryPath)
            ? Path.Combine(RuntimeRoot, "bin", "agentdock-tray.exe")
            : manifest.TrayBinaryPath;
        if (!File.Exists(trayBinary))
        {
            throw new FileNotFoundException(UiText.Format("ManagementBinaryMissing", trayBinary), trayBinary);
        }

        var arguments = new List<string>
        {
            "--task-admin", action,
            "--task-name", taskName,
            "--backup-directory", backupDirectory,
            "--runtime-root", RuntimeRoot
        };
        if (action == "prepare-elevated")
        {
            var stableCoreEntry = ResolveCoreBinaryPath(manifest);
            if (!File.Exists(stableCoreEntry))
            {
                throw new FileNotFoundException(UiText.Format("ManagementBinaryMissing", stableCoreEntry), stableCoreEntry);
            }
            using var identity = WindowsIdentity.GetCurrent();
            var userSid = identity.User?.Value;
            if (string.IsNullOrWhiteSpace(userSid) || string.IsNullOrWhiteSpace(identity.Name))
            {
                throw new InvalidOperationException(UiText.Get("CurrentWindowsIdentityUnavailable"));
            }
            arguments.AddRange([
                "--launcher-path", trayBinary,
                "--user-sid", userSid,
                "--user-name", identity.Name
            ]);
        }

        try
        {
            await RunElevatedProcessAsync(trayBinary, arguments, cancellationToken);
        }
        catch (Win32Exception ex) when (ex.NativeErrorCode == 1223)
        {
            throw new InvalidOperationException(UiText.Get("AdminSwitchCancelled"), ex);
        }
    }

    private async Task WritePrivilegeModeAsync(bool elevated, CancellationToken cancellationToken)
    {
        var text = await File.ReadAllTextAsync(ManifestPath, cancellationToken);
        var manifest = JsonNode.Parse(text) as JsonObject
            ?? throw new InvalidOperationException(UiText.Get("RuntimeJsonInvalid"));
        manifest["privilege_mode"] = elevated ? "elevated" : "standard";
        manifest["agentdock_task_name"] = elevated ? "AgentDock" : "";

        var temporaryPath = ManifestPath + $".tmp.{Guid.NewGuid():N}";
        try
        {
            await File.WriteAllTextAsync(
                temporaryPath,
                manifest.ToJsonString(JsonOptions),
                new UTF8Encoding(false),
                cancellationToken);
            File.Move(temporaryPath, ManifestPath, overwrite: true);
        }
        finally
        {
            try
            {
                File.Delete(temporaryPath);
            }
            catch
            {
            }
        }
    }

    private void SetStandardCoreStartup(RuntimeManifest manifest, bool enabled)
    {
        var valueName = string.IsNullOrWhiteSpace(manifest.StartupValueName) ? "AgentDock" : manifest.StartupValueName;
        using var key = Registry.CurrentUser.CreateSubKey(RunKeyPath, writable: true)
            ?? throw new InvalidOperationException(UiText.Get("StartupRegistryUnavailable"));
        if (!enabled)
        {
            key.DeleteValue(valueName, throwOnMissingValue: false);
            return;
        }

        var trayBinary = string.IsNullOrWhiteSpace(manifest.TrayBinaryPath)
            ? Path.Combine(RuntimeRoot, "bin", "agentdock-tray.exe")
            : manifest.TrayBinaryPath;
        if (!File.Exists(trayBinary))
        {
            throw new FileNotFoundException(UiText.Format("TrayBinaryMissing", trayBinary), trayBinary);
        }
        var command = $"\"{trayBinary}\" --start-core --runtime-root \"{RuntimeRoot}\"";
        key.SetValue(valueName, command, RegistryValueKind.String);
    }

    internal async Task<int> RunElevatedCoreTaskAsync(CancellationToken cancellationToken = default)
    {
        var manifest = await ReadRuntimeManifestAsync(cancellationToken) ?? new RuntimeManifest();
        var binaryPath = ResolveCoreBinaryPath(manifest);
        if (!File.Exists(binaryPath))
        {
            throw new FileNotFoundException(UiText.Format("CoreBinaryMissing", binaryPath), binaryPath);
        }

        var workingDirectory = Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.UserProfile), "AgentDock");
        Directory.CreateDirectory(workingDirectory);

        var startInfo = new ProcessStartInfo
        {
            FileName = binaryPath,
            WorkingDirectory = workingDirectory,
            UseShellExecute = false,
            CreateNoWindow = true,
            WindowStyle = ProcessWindowStyle.Hidden
        };
        startInfo.ArgumentList.Add("service");
        startInfo.ArgumentList.Add("launch-core");
        startInfo.ArgumentList.Add("--runtime-root");
        startInfo.ArgumentList.Add(RuntimeRoot);

        // Highest 计划任务运行 WinExe 托管进程，再由它无控制台启动核心并持续等待。
        // Core 加入 KILL_ON_JOB_CLOSE Job Object，确保 Task Scheduler 强制结束 host 时不会留下孤儿进程。
        using var job = KillOnCloseJob.Create();
        using var process = Process.Start(startInfo) ?? throw new InvalidOperationException(UiText.Get("CoreStartFailed"));
        try
        {
            job.Assign(process);
        }
        catch
        {
            process.Kill(entireProcessTree: true);
            throw;
        }
        // Core 自己持有受限轮转日志；宿主只负责生命周期，避免第二个追加句柄绕过大小上限。
        await process.WaitForExitAsync(cancellationToken);
        return process.ExitCode;
    }

    internal Task RunCoreStartupAsync(CancellationToken cancellationToken = default) =>
        RunNativeAgentDockAsync("service", ["start"], cancellationToken, allowElevation: false);

    internal Task RunTunnelStartupAsync(CancellationToken cancellationToken = default) =>
        RunNativeAgentDockAsync("tunnel", ["start"], cancellationToken, allowElevation: false);

    internal Task RunCoreActionAsync(string action, CancellationToken cancellationToken = default)
    {
        if (action is not ("start" or "stop" or "restart"))
        {
            throw new ArgumentOutOfRangeException(nameof(action), action, UiText.Get("UnsupportedCoreServiceAction"));
        }
        return RunNativeAgentDockAsync("service", [action], cancellationToken);
    }

    internal Task RunTunnelActionAsync(string action, CancellationToken cancellationToken = default)
    {
        if (action is not ("start" or "stop" or "restart" or "regenerate"))
        {
            throw new ArgumentOutOfRangeException(nameof(action), action, UiText.Get("UnsupportedTunnelAction"));
        }
        return RunNativeAgentDockAsync("tunnel", [action], cancellationToken);
    }

    internal async Task<int> RunElevatedNativeCommandHostAsync(
        IReadOnlyList<string> startupArguments,
        CancellationToken cancellationToken = default)
    {
        var operationId = ReadRequiredStartupArgument(startupArguments, "--operation-id");
        var requestSha256 = ReadRequiredStartupArgument(startupArguments, "--request-sha256");
        var request = ControlPanelDiagnostics.ReadRequest(RuntimeRoot, operationId, requestSha256)
            ?? throw new InvalidOperationException(UiText.Get("ElevatedCommandRequestMissing"));
        var command = request.Command.Trim().ToLowerInvariant();
        var action = request.Arguments.FirstOrDefault()?.Trim().ToLowerInvariant() ?? "";
        var exitCode = 1;
        var detail = "";

        try
        {
            if (!IsSupportedElevatedCommand(command, request.Arguments))
            {
                throw new InvalidOperationException(UiText.Format("UnsupportedElevatedCommand", $"{command} {action}".Trim()));
            }

            var binaryPath = await ResolveCoreBinaryAsync(cancellationToken);
            var startInfo = CreateRedirectedProcessStartInfo(binaryPath);
            startInfo.ArgumentList.Add(command);
            foreach (var argument in request.Arguments)
            {
                startInfo.ArgumentList.Add(argument);
            }
            startInfo.ArgumentList.Add("--runtime-root");
            startInfo.ArgumentList.Add(RuntimeRoot);

            var result = await RunProcessResultAsync(startInfo, cancellationToken);
            exitCode = result.ExitCode;
            detail = result.ExitCode == 0
                ? ""
                : string.IsNullOrWhiteSpace(result.Error) ? result.Output : result.Error;
        }
        catch (OperationCanceledException)
        {
            throw;
        }
        catch (Exception ex)
        {
            detail = ex.Message;
        }

        _ = ControlPanelDiagnostics.TryWriteResult(
            RuntimeRoot,
            operationId,
            command,
            action,
            exitCode,
            detail);
        return exitCode;
    }

    private static bool IsSupportedElevatedCommand(string command, IReadOnlyList<string> arguments)
    {
        if (arguments.Count == 0)
        {
            return false;
        }

        var action = arguments[0].Trim().ToLowerInvariant();
        return command switch
        {
            "service" => action is "start" or "stop" or "restart" or "autostart",
            "tunnel" => action is "start" or "stop" or "restart" or "regenerate" or "configure",
            "config" => action == "update",
            _ => false
        };
    }

    private async Task RunNativeAgentDockAsync(
        string command,
        IReadOnlyCollection<string> arguments,
        CancellationToken cancellationToken,
        bool allowElevation = true)
    {
        var manifest = await ReadRuntimeManifestAsync(cancellationToken) ?? new RuntimeManifest();
        var binaryPath = await ResolveCoreBinaryAsync(cancellationToken);
        var commandArguments = new List<string> { command };
        commandArguments.AddRange(arguments);
        commandArguments.AddRange(["--runtime-root", RuntimeRoot]);

        var startInfo = CreateRedirectedProcessStartInfo(binaryPath);
        foreach (var argument in commandArguments)
        {
            startInfo.ArgumentList.Add(argument);
        }

        try
        {
            _ = await RunProcessAsync(startInfo, cancellationToken);
        }
        catch (InvalidOperationException initialFailure) when (
            allowElevation &&
            string.Equals(manifest.PrivilegeMode, "elevated", StringComparison.OrdinalIgnoreCase))
        {
            // 最高权限计划任务启动的核心进程不能保证允许普通托盘终止。
            // 原生命令真正失败时才请求 UAC；命令设计为幂等，可安全重试已完成的前置状态变更。
            // runas 无法重定向 stderr，因此复用当前 Tray 作为提权宿主，把真实 Core 结果写回诊断文件。
            try
            {
                await RunElevatedNativeCommandAsync(command, arguments, cancellationToken);
            }
            catch (OperationCanceledException)
            {
                throw;
            }
            catch (Exception elevatedFailure)
            {
                throw new InvalidOperationException(
                    UiText.Format(
                        "ElevatedRetryFailed",
                        ControlPanelDiagnostics.LastNonEmptyLine(initialFailure.Message),
                        elevatedFailure.Message),
                    elevatedFailure);
            }
        }
    }

    private async Task RunElevatedNativeCommandAsync(
        string command,
        IReadOnlyCollection<string> arguments,
        CancellationToken cancellationToken)
    {
        // UAC 子进程必须与当前控制面板使用同一代代码。稳定 Tray shim 会重新解析 active
        // generation；更新切代窗口内这可能把新内部参数转给另一代 Tray，造成诊断链自己失败。
        var trayBinary = Environment.ProcessPath;
        if (string.IsNullOrWhiteSpace(trayBinary) || !File.Exists(trayBinary))
        {
            throw new FileNotFoundException(UiText.Format("ManagementBinaryMissing", trayBinary ?? ""));
        }

        var operationId = ControlPanelDiagnostics.CreateOperationId();
        var requestLease = ControlPanelDiagnostics.CreateRequestLease(
            RuntimeRoot,
            operationId,
            command,
            arguments);
        var elevatedArguments = new[]
        {
            "--run-elevated-agentdock",
            "--runtime-root", RuntimeRoot,
            "--operation-id", operationId,
            "--request-sha256", requestLease.Sha256
        };

        try
        {
            await RunElevatedCommandWithResultAsync(
                trayBinary,
                elevatedArguments,
                command,
                arguments.FirstOrDefault() ?? "",
                operationId,
                cancellationToken);
        }
        finally
        {
            requestLease.Dispose();
            ControlPanelDiagnostics.DeleteOperationFiles(RuntimeRoot, operationId);
        }
    }

    private async Task RunElevatedCommandWithResultAsync(
        string binaryPath,
        IReadOnlyCollection<string> arguments,
        string command,
        string action,
        string operationId,
        CancellationToken cancellationToken)
    {
        var startInfo = new ProcessStartInfo
        {
            FileName = binaryPath,
            UseShellExecute = true,
            Verb = "runas",
            WindowStyle = ProcessWindowStyle.Hidden
        };
        foreach (var argument in arguments)
        {
            startInfo.ArgumentList.Add(argument);
        }

        using var process = Process.Start(startInfo) ?? throw new InvalidOperationException(UiText.Get("ManagerStartFailed"));
        await process.WaitForExitAsync(cancellationToken);

        var result = ControlPanelDiagnostics.ReadResult(RuntimeRoot, operationId);
        if (result is null)
        {
            throw new InvalidOperationException(
                UiText.Format("ManagerFailedResultMissing", command, action, process.ExitCode));
        }
        if (!string.Equals(result.Command, command, StringComparison.Ordinal) ||
            !string.Equals(result.Action, action, StringComparison.Ordinal) ||
            result.ExitCode != process.ExitCode)
        {
            throw new InvalidOperationException(
                UiText.Format("ManagerFailedResultInvalid", command, action, process.ExitCode));
        }
        if (process.ExitCode == 0)
        {
            return;
        }

        var detail = string.IsNullOrWhiteSpace(result.Detail)
            ? UiText.Get("NoDiagnosticDetail")
            : result.Detail;
        throw new InvalidOperationException(
            UiText.Format("ManagerFailedWithDetail", result.Command, result.Action, result.ExitCode, detail));
    }

    private static async Task RunElevatedProcessAsync(
        string binaryPath,
        IReadOnlyCollection<string> arguments,
        CancellationToken cancellationToken)
    {
        var startInfo = new ProcessStartInfo
        {
            FileName = binaryPath,
            UseShellExecute = true,
            Verb = "runas",
            WindowStyle = ProcessWindowStyle.Hidden
        };
        foreach (var argument in arguments)
        {
            startInfo.ArgumentList.Add(argument);
        }

        using var process = Process.Start(startInfo) ?? throw new InvalidOperationException(UiText.Get("ManagerStartFailed"));
        await process.WaitForExitAsync(cancellationToken);
        if (process.ExitCode != 0)
        {
            throw new InvalidOperationException(UiText.Format("ManagerFailedWithExitCode", process.ExitCode));
        }
    }

    private static string ReadRequiredStartupArgument(IReadOnlyList<string> arguments, string name)
    {
        for (var index = 0; index < arguments.Count - 1; index++)
        {
            if (!string.Equals(arguments[index], name, StringComparison.OrdinalIgnoreCase))
            {
                continue;
            }
            var value = arguments[index + 1];
            if (!string.IsNullOrWhiteSpace(value))
            {
                return value;
            }
            break;
        }
        throw new InvalidOperationException($"Missing control-panel argument: {name}");
    }

    private static ProcessStartInfo CreateRedirectedProcessStartInfo(string fileName)
    {
        var utf8 = new UTF8Encoding(false);
        return new ProcessStartInfo
        {
            FileName = fileName,
            UseShellExecute = false,
            CreateNoWindow = true,
            RedirectStandardOutput = true,
            RedirectStandardError = true,
            StandardOutputEncoding = utf8,
            StandardErrorEncoding = utf8
        };
    }

    private async Task<NativeTunnelStatus?> ReadNativeTunnelStatusAsync(
        string binaryPath,
        CancellationToken cancellationToken)
    {
        var startInfo = CreateRedirectedProcessStartInfo(binaryPath);
        foreach (var argument in new[] { "tunnel", "status", "--runtime-root", RuntimeRoot })
        {
            startInfo.ArgumentList.Add(argument);
        }

        try
        {
            var output = await RunProcessAsync(startInfo, cancellationToken);
            return JsonSerializer.Deserialize<NativeTunnelStatus>(output, JsonOptions);
        }
        catch (Exception ex) when (ex is InvalidOperationException or JsonException)
        {
            // 旧 Core 或损坏状态下保持设置页可打开；component status 操作会给出更精确错误。
            return null;
        }
    }

    private async Task<NativeServiceStatus?> ReadCoreStatusAsync(
        string binaryPath,
        CancellationToken cancellationToken)
    {
        if (!File.Exists(binaryPath))
        {
            return null;
        }

        var startInfo = CreateRedirectedProcessStartInfo(binaryPath);
        foreach (var argument in new[] { "service", "status", "--runtime-root", RuntimeRoot })
        {
            startInfo.ArgumentList.Add(argument);
        }

        try
        {
            var output = await RunProcessAsync(startInfo, cancellationToken);
            return JsonSerializer.Deserialize<NativeServiceStatus>(output, JsonOptions);
        }
        catch (OperationCanceledException) when (cancellationToken.IsCancellationRequested)
        {
            throw;
        }
        catch (Exception ex) when (ex is IOException or UnauthorizedAccessException or InvalidOperationException or Win32Exception or JsonException)
        {
            // 状态命令异常时保持控制面板可打开；具体管理动作仍会返回真实错误。
            return null;
        }
    }

    private static string ResolveAgentDockHome(RuntimeManifest manifest) =>
        AgentDockStatePaths.ResolveHome(manifest, Environment.GetEnvironmentVariable("AGENTDOCK_HOME"),
            Environment.GetFolderPath(Environment.SpecialFolder.UserProfile));

    private static NexusDeviceStatus ReadNexusDeviceStatus(RuntimeManifest manifest)
    {
        var path = AgentDockStatePaths.NexusIdentityPath(manifest,
            Environment.GetEnvironmentVariable("AGENTDOCK_HOME"),
            Environment.GetFolderPath(Environment.SpecialFolder.UserProfile));
        if (!File.Exists(path))
        {
            return new NexusDeviceStatus(false, "", "", "", false);
        }
        try
        {
            var identity = JsonSerializer.Deserialize<NexusDeviceIdentity>(File.ReadAllText(path), JsonOptions);
            if (identity is null || string.IsNullOrWhiteSpace(identity.Endpoint) ||
                string.IsNullOrWhiteSpace(identity.NodeId) || string.IsNullOrWhiteSpace(identity.DeviceId) ||
                string.IsNullOrWhiteSpace(identity.DeviceToken))
            {
                return new NexusDeviceStatus(false, "", "", "", false, UiText.Get("DeviceIdentityInvalid"));
            }
            return new NexusDeviceStatus(true, identity.Endpoint, identity.NodeId, identity.DeviceId, true);
        }
        catch (Exception ex) when (ex is IOException or JsonException or UnauthorizedAccessException)
        {
            return new NexusDeviceStatus(false, "", "", "", false, UiText.Format("DeviceIdentityReadFailed", ex.Message));
        }
    }

    private static async Task<ProcessResult> RunProcessResultAsync(
        ProcessStartInfo startInfo,
        CancellationToken cancellationToken)
    {
        using var process = Process.Start(startInfo) ?? throw new InvalidOperationException(UiText.Format("ProcessStartFailed", startInfo.FileName));
        var standardOutput = process.StandardOutput.ReadToEndAsync(cancellationToken);
        var standardError = process.StandardError.ReadToEndAsync(cancellationToken);
        await process.WaitForExitAsync(cancellationToken);
        var output = (await standardOutput).Trim();
        var error = (await standardError).Trim();
        return new ProcessResult(process.ExitCode, output, error);
    }

    private static async Task<string> RunProcessAsync(ProcessStartInfo startInfo, CancellationToken cancellationToken)
    {
        var result = await RunProcessResultAsync(startInfo, cancellationToken);
        if (result.ExitCode != 0)
        {
            throw new InvalidOperationException(string.IsNullOrWhiteSpace(result.Error) ? result.Output : result.Error);
        }

        if (string.IsNullOrWhiteSpace(result.Output))
        {
            return result.Error;
        }
        return string.IsNullOrWhiteSpace(result.Error)
            ? result.Output
            : result.Output + Environment.NewLine + result.Error;
    }

    private static async Task<UpdateRunResult> RunUpdateProcessAsync(
        ProcessStartInfo startInfo,
        IProgress<UpdateProgress>? progress,
        CancellationToken cancellationToken)
    {
        using var process = Process.Start(startInfo) ?? throw new InvalidOperationException(UiText.Format("ProcessStartFailed", startInfo.FileName));
        var output = new StringBuilder();
        var error = new StringBuilder();
        var tracker = new UpdateProgressStreamTracker();
        var outputTask = ReadProcessLinesAsync(process.StandardOutput, output, progress, tracker, cancellationToken);
        var errorTask = ReadProcessLinesAsync(process.StandardError, error, null, null, cancellationToken);

        await Task.WhenAll(process.WaitForExitAsync(cancellationToken), outputTask, errorTask);
        var outputText = output.ToString().Trim();
        var errorText = error.ToString().Trim();
        if (process.ExitCode != 0)
        {
            throw new InvalidOperationException(string.IsNullOrWhiteSpace(errorText) ? outputText : errorText);
        }

        var outcome = tracker.ResolveExitZeroOutcome();
        if (outcome == UpdateRunOutcome.HandedOff)
        {
            var handoffMessage = UiText.Get("UpdateInstallerHandedOff");
            progress?.Report(new UpdateProgress(null, true, handoffMessage));
            return new UpdateRunResult(UpdateRunOutcome.HandedOff, handoffMessage, tracker.TargetVersion);
        }

        var completedMessage = UiText.Get("UpdateCompleted");
        progress?.Report(new UpdateProgress(100, false, completedMessage));
        return new UpdateRunResult(UpdateRunOutcome.Completed, completedMessage, tracker.TargetVersion);
    }

    private static async Task ReadProcessLinesAsync(
        StreamReader reader,
        StringBuilder buffer,
        IProgress<UpdateProgress>? progress,
        UpdateProgressStreamTracker? tracker,
        CancellationToken cancellationToken)
    {
        while (await reader.ReadLineAsync(cancellationToken) is { } line)
        {
            buffer.AppendLine(line);
            if (!string.IsNullOrWhiteSpace(line))
            {
                var updateProgress = ParseUpdateProgress(line, tracker);
                if (updateProgress is not null)
                {
                    progress?.Report(updateProgress);
                }
            }
        }
    }

    private static UpdateProgress? ParseUpdateProgress(string line, UpdateProgressStreamTracker? tracker = null)
    {
        UpdateProgressEvent? updateEvent;
        try
        {
            updateEvent = JsonSerializer.Deserialize<UpdateProgressEvent>(line, JsonOptions);
        }
        catch (JsonException)
        {
            return null;
        }
        if (updateEvent is null || updateEvent.SchemaVersion != 1)
        {
            return null;
        }
        tracker?.Observe(updateEvent);
        if (string.Equals(updateEvent.Type, "handed_off", StringComparison.Ordinal))
        {
            return new UpdateProgress(null, true, UiText.Get("UpdateInstallerHandedOff"));
        }
        if (string.Equals(updateEvent.Type, "completed", StringComparison.Ordinal))
        {
            return new UpdateProgress(100, false, UiText.Get("UpdateCompleted"));
        }
        if (string.Equals(updateEvent.Type, "failed", StringComparison.Ordinal))
        {
            return new UpdateProgress(null, false, string.IsNullOrWhiteSpace(updateEvent.Error) ? UiText.Get("UpdateFailed") : updateEvent.Error);
        }
        if (string.Equals(updateEvent.Stage, "downloading", StringComparison.Ordinal) && updateEvent.Bytes is long bytesRead)
        {
            var totalBytes = updateEvent.TotalBytes.GetValueOrDefault(-1);
            if (totalBytes > 0)
            {
                var percentage = (int)Math.Clamp(bytesRead * 100 / totalBytes, 0, 100);
                return new UpdateProgress(percentage, false, UiText.Format("UpdateDownloadingProgress", FormatBytes(bytesRead), FormatBytes(totalBytes)));
            }
            return new UpdateProgress(null, true, UiText.Format("UpdateDownloadingUnknownSize", FormatBytes(bytesRead)));
        }
        var message = updateEvent.Stage switch
        {
            "checking" => UiText.Get("UpdateStageChecking"),
            "downloading" => UiText.Get("UpdateStageDownloading"),
            "verifying" => UiText.Get("UpdateStageVerifying"),
            "extracting" => UiText.Get("UpdateStageExtracting"),
            "installing" => UiText.Get("UpdateStageInstalling"),
            "updating_skills" => UiText.Get("UpdateStageUpdatingSkills"),
            "restarting" => UiText.Get("UpdateStageRestarting"),
            _ => UiText.Get("PleaseWaitUpdating")
        };
        return new UpdateProgress(null, true, message);
    }

    private static string FormatBytes(long value)
    {
        if (value < 1024) return $"{value} B";
        var kib = value / 1024d;
        if (kib < 1024) return $"{kib:0.0} KiB";
        var mib = kib / 1024d;
        if (mib < 1024) return $"{mib:0.0} MiB";
        return $"{mib / 1024d:0.0} GiB";
    }

    private static string LastNonEmptyLine(string value, string fallback)
    {
        var line = value
            .Split(['\r', '\n'], StringSplitOptions.RemoveEmptyEntries | StringSplitOptions.TrimEntries)
            .LastOrDefault();
        return string.IsNullOrWhiteSpace(line) ? fallback : line;
    }

    private static string NormalizeAcpAgent(string? value)
    {
        return value?.Trim().ToLowerInvariant() switch
        {
            "codex" => "codex",
            "claude" => "claude",
            "grok" => "grok",
            "custom" => "custom",
            var unsupported => throw new InvalidOperationException(UiText.Format("UnsupportedCodingAgentValue", unsupported ?? "<null>"))
        };
    }

    private static string ResolveRuntimeRoot()
    {
        var configured = Environment.GetEnvironmentVariable("AGENTDOCK_RUNTIME_DIR");
        if (!string.IsNullOrWhiteSpace(configured))
        {
            return Path.GetFullPath(configured);
        }

        var executableDirectory = new DirectoryInfo(AppContext.BaseDirectory);
        var baseDirectory = executableDirectory.FullName;
        if (File.Exists(Path.Combine(baseDirectory, "runtime.json")))
        {
            return baseDirectory;
        }

        var parent = executableDirectory.Parent?.FullName;
        if (!string.IsNullOrWhiteSpace(parent) && File.Exists(Path.Combine(parent, "runtime.json")))
        {
            return parent;
        }

        // generation Tray 位于 <root>\versions\<version>。运行时状态仍只属于稳定安装根，
        // 不能在 generation 目录旁再生成第二份 runtime.json。
        var versionsDirectory = executableDirectory.Parent;
        var generationRoot = versionsDirectory?.Parent?.FullName;
        if (versionsDirectory is not null &&
            string.Equals(versionsDirectory.Name, "versions", StringComparison.OrdinalIgnoreCase) &&
            !string.IsNullOrWhiteSpace(generationRoot) &&
            File.Exists(Path.Combine(generationRoot, "runtime.json")))
        {
            return generationRoot;
        }

        // 安装器会先启动 bin 中的托盘，再写入 runtime.json；此时仍应绑定当前安装目录。
        if (!string.IsNullOrWhiteSpace(parent) &&
            string.Equals(executableDirectory.Name, "bin", StringComparison.OrdinalIgnoreCase))
        {
            return parent;
        }

        return Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData), "AgentDock");
    }

    private async Task<string> ReadCoreVersionAsync(string binaryPath, CancellationToken cancellationToken)
    {
        if (!File.Exists(binaryPath))
        {
            return "";
        }

        var startInfo = CreateRedirectedProcessStartInfo(binaryPath);
        startInfo.ArgumentList.Add("version");
        startInfo.ArgumentList.Add("--json");
        try
        {
            var output = await RunProcessAsync(startInfo, cancellationToken);
            return JsonSerializer.Deserialize<CoreVersionInfo>(output, JsonOptions)?.Version?.Trim() ?? "";
        }
        catch (OperationCanceledException) when (cancellationToken.IsCancellationRequested)
        {
            throw;
        }
        catch (Exception ex) when (ex is IOException or UnauthorizedAccessException or InvalidOperationException or Win32Exception or JsonException)
        {
            return "";
        }
    }

    private static async Task<T?> ReadJsonAsync<T>(string path, CancellationToken cancellationToken)
    {
        try
        {
            await using var stream = File.OpenRead(path);
            return await JsonSerializer.DeserializeAsync<T>(stream, JsonOptions, cancellationToken);
        }
        catch (Exception ex) when (ex is IOException or UnauthorizedAccessException or JsonException)
        {
            return default;
        }
    }

    private static string ReadFirstNonEmpty(params string[] paths)
    {
        foreach (var path in paths)
        {
            var value = ReadText(path);
            if (!string.IsNullOrWhiteSpace(value))
            {
                return value;
            }
        }
        return "";
    }

    private static string ReadText(string path)
    {
        try
        {
            return File.Exists(path) ? File.ReadAllText(path, Encoding.UTF8).Trim() : "";
        }
        catch
        {
            return "";
        }
    }

    private static string ReadProtectedText(string path, string entropy)
    {
        try
        {
            var encoded = ReadText(path);
            if (string.IsNullOrWhiteSpace(encoded))
            {
                return "";
            }
            var protectedBytes = Convert.FromBase64String(encoded);
            var plainBytes = ProtectedData.Unprotect(protectedBytes, Encoding.UTF8.GetBytes(entropy), DataProtectionScope.CurrentUser);
            return Encoding.UTF8.GetString(plainBytes);
        }
        catch
        {
            return "";
        }
    }

    private static bool IsProcessRunningAtPath(string processName, string expectedPath)
    {
        if (string.IsNullOrWhiteSpace(expectedPath))
        {
            return false;
        }
        try
        {
            var normalizedExpected = Path.GetFullPath(expectedPath);
            return Process.GetProcessesByName(processName).Any(process =>
            {
                using (process)
                {
                    try
                    {
                        var actual = process.MainModule?.FileName;
                        return !string.IsNullOrWhiteSpace(actual) &&
                               string.Equals(Path.GetFullPath(actual), normalizedExpected, StringComparison.OrdinalIgnoreCase);
                    }
                    catch
                    {
                        return false;
                    }
                }
            });
        }
        catch
        {
            return false;
        }
    }

    private static bool IsCoreStartupEnabled(RuntimeManifest manifest)
    {
        if (!string.Equals(manifest.PrivilegeMode, "elevated", StringComparison.OrdinalIgnoreCase))
        {
            return IsRunValuePresent(manifest.StartupValueName, "AgentDock");
        }

        try
        {
            var taskName = string.IsNullOrWhiteSpace(manifest.AgentDockTaskName) ? "AgentDock" : manifest.AgentDockTaskName;
            var startInfo = new ProcessStartInfo
            {
                FileName = "schtasks.exe",
                UseShellExecute = false,
                CreateNoWindow = true,
                RedirectStandardOutput = true,
                RedirectStandardError = true
            };
            startInfo.ArgumentList.Add("/Query");
            startInfo.ArgumentList.Add("/TN");
            startInfo.ArgumentList.Add($"\\{taskName}");
            startInfo.ArgumentList.Add("/XML");

            using var process = Process.Start(startInfo);
            if (process is null)
            {
                return false;
            }
            var taskXml = process.StandardOutput.ReadToEnd();
            process.WaitForExit(3000);
            if (process.ExitCode != 0 || string.IsNullOrWhiteSpace(taskXml))
            {
                return false;
            }

            var enabledElement = XDocument.Parse(taskXml)
                .Descendants()
                .FirstOrDefault(element => element.Name.LocalName == "Enabled");
            // Task Scheduler 省略 Enabled 时使用 schema 默认值 true。
            return enabledElement is null || bool.TryParse(enabledElement.Value, out var enabled) && enabled;
        }
        catch
        {
            return false;
        }
    }

    private static bool IsRunValuePresent(string configuredName, string fallbackName)
    {
        var name = string.IsNullOrWhiteSpace(configuredName) ? fallbackName : configuredName;
        using var key = Registry.CurrentUser.OpenSubKey(RunKeyPath, false);
        return key?.GetValue(name) is string value && !string.IsNullOrWhiteSpace(value);
    }

    private static async Task<string> WriteSecretFileAsync(string value, CancellationToken cancellationToken)
    {
        var path = Path.Combine(Path.GetTempPath(), $"agentdock-secret-{Guid.NewGuid():N}.txt");
        await File.WriteAllTextAsync(path, value, new UTF8Encoding(false), cancellationToken);
        return path;
    }

    private static void DeleteSecretFile(string? path)
    {
        if (string.IsNullOrWhiteSpace(path))
        {
            return;
        }
        try
        {
            File.Delete(path);
        }
        catch
        {
        }
    }

    private static void OpenDirectory(string path)
    {
        Directory.CreateDirectory(path);
        Process.Start(new ProcessStartInfo("explorer.exe", $"\"{path}\"") { UseShellExecute = true });
    }

    public void Dispose()
    {
        _httpClient.Dispose();
    }

    private sealed record ProcessResult(int ExitCode, string Output, string Error);
}
