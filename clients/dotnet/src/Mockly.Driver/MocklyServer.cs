using System.ComponentModel;
using System.Net;
using System.Net.Http;
using System.Net.Sockets;
using System.Text;
using System.Text.Json;
using System.Text.Json.Serialization;
using Mockly.Driver.Models;

namespace Mockly.Driver;

public sealed class MocklyServer : IAsyncDisposable, IMocklyServer
{
    private static readonly JsonSerializerOptions JsonOpts = new()
    {
        DefaultIgnoreCondition = JsonIgnoreCondition.WhenWritingNull,
    };

    private readonly HttpClient _http;
    private readonly System.Diagnostics.Process? _process;

    public int HttpPort { get; }
    public int ApiPort { get; }
    public string HttpBase { get; }
    public string ApiBase { get; }

    // The temp directory StartAsync wrote the config to, removed on stop.
    private string? _configDir;

    private MocklyServer(System.Diagnostics.Process? process, int httpPort, int apiPort, HttpClient http)
    {
        _process = process;
        _http = http;
        HttpPort = httpPort;
        ApiPort = apiPort;
        HttpBase = $"http://127.0.0.1:{httpPort}";
        ApiBase = $"http://127.0.0.1:{apiPort}";
    }

    public static async Task<MocklyServer> CreateAsync(MocklyServerOptions? opts = null)
    {
        opts ??= new MocklyServerOptions();
        CheckOptions(opts);
        var binaryPath = await MocklyInstaller.InstallAsync(opts.InstallOptions);
        return await StartAsync(binaryPath, opts);
    }

    /// <summary>The default of <see cref="MocklyServerOptions.StartupTimeout"/>.</summary>
    public static readonly TimeSpan DefaultStartupTimeout = TimeSpan.FromSeconds(10);

    /// <summary>Rejects options mockly would refuse, before anything is installed or started.</summary>
    private static void CheckOptions(MocklyServerOptions opts)
    {
        if (opts.Offline && opts.DenyYanked)
            throw new ArgumentException(
                "DenyYanked can't be combined with Offline: --deny-yanked reads each pack's yank state from the registry",
                nameof(opts));
        if (opts.StartupTimeout is { } t && t <= TimeSpan.Zero)
            throw new ArgumentOutOfRangeException(nameof(opts), "StartupTimeout must be positive");
        if (opts.UpdateLock && opts.LockFile == null)
            throw new ArgumentException("UpdateLock needs a LockFile to write the lock back to", nameof(opts));
        if (opts.LockFile != null && !opts.UpdateLock && !File.Exists(opts.LockFile))
            throw new FileNotFoundException($"lockFile {opts.LockFile} does not exist", opts.LockFile);
        foreach (var entry in opts.AllPackEntries()) entry.Validate();
        RegistryTokens.ToEnv(opts.RegistryTokens); // fail fast on an invalid host
    }

    internal static async Task<MocklyServer> StartAsync(string binaryPath, MocklyServerOptions opts)
    {
        CheckOptions(opts);
        var tokens = RegistryTokens.ToEnv(opts.RegistryTokens);
        for (var attempt = 0; attempt < 3; attempt++)
        {
            var httpPort = await GetFreePortAsync();
            var apiPort = await GetFreePortAsync();

            // A directory of its own: `mockly start` reads and writes mockly.lock next to the config.
            var configDir = Directory.CreateTempSubdirectory("mockly-").FullName;
            var lockPath = Path.Join(configDir, "mockly.lock");
            string configPath;
            try
            {
                configPath = WriteConfigIn(configDir, apiPort, httpPort, opts.Scenarios, opts.AllPackEntries());
                if (opts.LockFile != null && File.Exists(opts.LockFile))
                    File.Copy(opts.LockFile, lockPath);
            }
            catch
            {
                DeleteDir(configDir);
                throw;
            }
            var stderr = new StringBuilder();

            var psi = new System.Diagnostics.ProcessStartInfo(binaryPath)
            {
                UseShellExecute = false,
                RedirectStandardOutput = true,
                RedirectStandardError = true,
                CreateNoWindow = true,
            };
            psi.ArgumentList.Add("start");
            psi.ArgumentList.Add("--config");
            psi.ArgumentList.Add(configPath);
            psi.ArgumentList.Add("--api-port");
            psi.ArgumentList.Add(apiPort.ToString(System.Globalization.CultureInfo.InvariantCulture));
            if (opts.FrozenLockfile) psi.ArgumentList.Add("--frozen-lockfile");
            if (opts.Offline) psi.ArgumentList.Add("--offline");
            if (opts.DenyYanked) psi.ArgumentList.Add("--deny-yanked");
            foreach (var (name, token) in tokens) psi.Environment[name] = token;

            var process = new System.Diagnostics.Process { StartInfo = psi, EnableRaisingEvents = true };
            process.ErrorDataReceived += (_, e) => { if (e.Data != null) { lock (stderr) stderr.AppendLine(e.Data); } };
            process.OutputDataReceived += (_, _) => { };
            try
            {
                process.Start();
            }
            catch
            {
                process.Dispose();
                DeleteDir(configDir);
                throw;
            }
            process.BeginErrorReadLine();
            process.BeginOutputReadLine();

            var http = new HttpClient { BaseAddress = new Uri($"http://127.0.0.1:{apiPort}") };

            try
            {
                await WaitReadyAsync(http, opts.StartupTimeout ?? DefaultStartupTimeout, process);
                if (opts.UpdateLock && opts.LockFile != null)
                    CopyBackLock(lockPath, opts.LockFile);
                return new MocklyServer(process, httpPort, apiPort, http) { _configDir = configDir };
            }
            catch (Exception ex) when (attempt < 2)
            {
                if (process.HasExited) process.WaitForExit(); // flush the stderr reader
                var stderrStr = stderr.ToString();
                http.Dispose();
                TryKill(process);
                process.Dispose();
                DeleteDir(configDir);
                if (IsPortConflict(stderrStr) || IsPortConflict(ex.Message))
                {
                    continue;
                }
                throw new InvalidOperationException(
                    $"Mockly failed to start: {ex.Message}\nStderr: {stderrStr}", ex);
            }
            catch (Exception ex)
            {
                if (process.HasExited) process.WaitForExit();
                var stderrStr = stderr.ToString();
                http.Dispose();
                TryKill(process);
                process.Dispose();
                DeleteDir(configDir);
                throw new InvalidOperationException(
                    $"Mockly failed to start after 3 attempts: {ex.Message}\nStderr: {stderrStr}", ex);
            }
        }

        throw new InvalidOperationException("Failed to start Mockly after 3 attempts (port conflict).");
    }

    /// <summary>Whether mockly's output says a port it was given is taken (as Go reports it on each OS).</summary>
    internal static bool IsPortConflict(string text)
        => text.Contains("address already in use", StringComparison.OrdinalIgnoreCase)
           || text.Contains("EADDRINUSE", StringComparison.OrdinalIgnoreCase)
           // Windows (WSAEADDRINUSE)
           || text.Contains("only one usage of each socket address", StringComparison.OrdinalIgnoreCase);

    /// <summary>Writes the lock mockly used back to the project's lock file when it differs.</summary>
    private static void CopyBackLock(string src, string dst)
    {
        if (!File.Exists(src)) return; // no packs: mockly never wrote one
        var data = File.ReadAllBytes(src);
        if (File.Exists(dst) && File.ReadAllBytes(dst).AsSpan().SequenceEqual(data)) return;
        var dir = Path.GetDirectoryName(Path.GetFullPath(dst))!;
        var tmp = Path.Join(dir, $".mockly.lock-{Guid.NewGuid():N}");
        try
        {
            File.WriteAllBytes(tmp, data);
            File.Move(tmp, dst, overwrite: true);
        }
        finally
        {
            if (File.Exists(tmp)) File.Delete(tmp);
        }
    }

    private static void TryKill(System.Diagnostics.Process process)
    {
        try
        {
            process.Kill();
        }
        catch (Exception ex) when (ex is InvalidOperationException or Win32Exception)
        {
            // Already exited, or can't be signalled: the caller reports the
            // startup failure, which is what matters.
        }
    }

    private static void DeleteDir(string dir)
    {
        try
        {
            Directory.Delete(dir, recursive: true);
        }
        catch (Exception ex) when (ex is IOException or UnauthorizedAccessException)
        {
            // Best effort: a temp config dir left behind is harmless, and
            // cleanup must not hide the caller's result or error.
        }
    }

    public static async Task<MocklyServer> EnsureAsync(MocklyServerOptions? opts = null)
    {
        var server = await CreateAsync(opts);
        await server.ResetAsync();
        return server;
    }

    public async Task StopAsync()
    {
        _http.Dispose();
        if (_process is { HasExited: false })
        {
            try
            {
                _process.Kill();
                await _process.WaitForExitAsync();
            }
            catch (InvalidOperationException) { }
            catch (Win32Exception) { }
        }
        _process?.Dispose();
        if (_configDir != null) DeleteDir(_configDir);
    }

    public ValueTask DisposeAsync() => new(StopAsync());

    public Task AddMockAsync(Mock mock)
        => PostAsync("/api/mocks/http", mock);

    // mockly answers `null` rather than `[]` for an empty list of mocks.
    public async Task<IReadOnlyList<Mock>> ListMocksAsync()
        => await GetAsync<IReadOnlyList<Mock>?>("/api/mocks/http") ?? [];

    public Task<Mock> UpdateMockAsync(string id, Mock mock)
        => PutAndReadAsync<Mock>($"/api/mocks/http/{Uri.EscapeDataString(id)}", mock);

    public Task<Mock> PatchMockAsync(string id, MockResponsePatch patch)
        => PatchAndReadAsync<Mock>($"/api/mocks/http/{Uri.EscapeDataString(id)}", patch);

    public Task DeleteMockAsync(string id)
        => DeleteAsync($"/api/mocks/http/{Uri.EscapeDataString(id)}");

    public Task<Dictionary<string, string>> GetStateAsync()
        => GetStateAsync(pack: null);

    /// <inheritdoc/>
    public Task<Dictionary<string, string>> GetStateAsync(string? pack)
        => GetAsync<Dictionary<string, string>>(MocklyPaths.State(pack));

    public Task<Dictionary<string, string>> SetStateAsync(Dictionary<string, string> kvMap)
        => SetStateAsync(kvMap, pack: null);

    /// <inheritdoc/>
    public Task<Dictionary<string, string>> SetStateAsync(Dictionary<string, string> kvMap, string? pack)
        => PostAndReadAsync<Dictionary<string, string>>(MocklyPaths.State(pack), kvMap);

    public Task DeleteStateAsync(string key)
        => DeleteStateAsync(key, pack: null);

    /// <inheritdoc/>
    public Task DeleteStateAsync(string key, string? pack)
        => DeleteAsync(MocklyPaths.StateKey(key, pack));

    public Task<IReadOnlyList<CallEntry>> GetLogsAsync(string? matchedId = null)
        => GetLogsAsync(matchedId, pack: null);

    /// <inheritdoc/>
    public async Task<IReadOnlyList<CallEntry>> GetLogsAsync(string? matchedId, string? pack)
        => await GetAsync<IReadOnlyList<CallEntry>?>(MocklyPaths.Logs("/api/logs", matchedId, pack)) ?? [];

    public Task ClearLogsAsync()
        => DeleteAsync("/api/logs");

    public Task<int> GetLogsCountAsync(string? matchedId = null)
        => GetLogsCountAsync(matchedId, pack: null);

    /// <inheritdoc/>
    public async Task<int> GetLogsCountAsync(string? matchedId, string? pack)
        => (await GetAsync<CountResponse>(MocklyPaths.Logs("/api/logs/count", matchedId, pack))).Count;

    public async Task<IReadOnlyList<Scenario>> ListScenariosAsync()
        => await GetAsync<IReadOnlyList<Scenario>?>("/api/scenarios") ?? [];

    public Task<Scenario> CreateScenarioAsync(Scenario scenario)
        => PostAndReadAsync<Scenario>("/api/scenarios", scenario);

    public Task<Scenario> GetScenarioAsync(string scenarioId)
        => GetScenarioAsync(scenarioId, pack: null);

    /// <inheritdoc/>
    public Task<Scenario> GetScenarioAsync(string scenarioId, string? pack)
        => GetAsync<Scenario>(MocklyPaths.Scenario(scenarioId, pack));

    public Task<Scenario> UpdateScenarioAsync(string scenarioId, Scenario scenario)
        => PutAndReadAsync<Scenario>($"/api/scenarios/{Uri.EscapeDataString(scenarioId)}", scenario);

    public Task DeleteScenarioAsync(string scenarioId)
        => DeleteAsync($"/api/scenarios/{Uri.EscapeDataString(scenarioId)}");

    public Task<ActiveScenariosResponse> ListActiveScenariosAsync()
        => GetAsync<ActiveScenariosResponse>("/api/scenarios/active");

    public Task ResetAsync()
        => PostAsync("/api/reset", null);

    public Task ActivateScenarioAsync(string scenarioId)
        => ActivateScenarioAsync(scenarioId, pack: null);

    /// <inheritdoc/>
    public Task ActivateScenarioAsync(string scenarioId, string? pack)
        => PostAsync(MocklyPaths.ActivateScenario(scenarioId, pack), null);

    public Task DeactivateScenarioAsync(string scenarioId)
        => DeactivateScenarioAsync(scenarioId, pack: null);

    /// <inheritdoc/>
    public Task DeactivateScenarioAsync(string scenarioId, string? pack)
        => PostAsync(MocklyPaths.DeactivateScenario(scenarioId, pack), null);

    public Task SetFaultAsync(FaultConfig config)
        => PostAsync("/api/fault/http", config);

    public Task ClearFaultAsync()
        => DeleteAsync("/api/fault");

    public Task<CallSummary> GetCallsAsync(string mockId)
        => GetCallsAsync(mockId, pack: null);

    /// <inheritdoc/>
    public Task<CallSummary> GetCallsAsync(string mockId, string? pack)
        => GetAsync<CallSummary>(MocklyPaths.Calls(mockId, pack));

    public Task ClearCallsAsync(string mockId)
        => ClearCallsAsync(mockId, pack: null);

    /// <inheritdoc/>
    public Task ClearCallsAsync(string mockId, string? pack)
        => DeleteAsync(MocklyPaths.Calls(mockId, pack));

    public Task ClearAllCallsAsync()
        => DeleteAsync("/api/calls/http");

    public Task<CallSummary> WaitForCallsAsync(string mockId, int count = 1, TimeSpan? timeout = null)
        => WaitForCallsAsync(mockId, count, timeout, pack: null);

    /// <inheritdoc/>
    public Task<CallSummary> WaitForCallsAsync(string mockId, int count, TimeSpan? timeout, string? pack)
    {
        var t = timeout ?? TimeSpan.FromSeconds(10);
        var body = new { count, timeout = $"{(long)t.TotalMilliseconds}ms" };
        return PostAndReadAsync<CallSummary>(MocklyPaths.Wait(mockId, pack), body);
    }

    private Task PostAsync(string path, object? body)
        => SendWithoutReadingAsync(HttpMethod.Post, path, body);

    private Task<T> PostAndReadAsync<T>(string path, object? body)
        => SendAndReadAsync<T>(HttpMethod.Post, path, body);

    private Task<T> PutAndReadAsync<T>(string path, object? body)
        => SendAndReadAsync<T>(HttpMethod.Put, path, body);

    private Task<T> PatchAndReadAsync<T>(string path, object? body)
        => SendAndReadAsync<T>(HttpMethod.Patch, path, body);

    private async Task<T> GetAsync<T>(string path)
    {
        var response = await _http.GetAsync(path);
        if (!response.IsSuccessStatusCode)
        {
            var msg = await response.Content.ReadAsStringAsync();
            throw new HttpRequestException($"Mockly API GET {path} failed ({(int)response.StatusCode}): {msg}");
        }
        var json = await response.Content.ReadAsStringAsync();
        return JsonSerializer.Deserialize<T>(json, JsonOpts)!;
    }

    private async Task DeleteAsync(string path)
    {
        var response = await _http.DeleteAsync(path);
        if (!response.IsSuccessStatusCode)
        {
            var msg = await response.Content.ReadAsStringAsync();
            throw new HttpRequestException($"Mockly API DELETE {path} failed ({(int)response.StatusCode}): {msg}");
        }
    }

    private async Task SendWithoutReadingAsync(HttpMethod method, string path, object? body)
    {
        using var request = new HttpRequestMessage(method, path)
        {
            Content = CreateContent(body),
        };

        var response = await _http.SendAsync(request);
        if (!response.IsSuccessStatusCode)
        {
            var msg = await response.Content.ReadAsStringAsync();
            throw new HttpRequestException($"Mockly API {method.Method} {path} failed ({(int)response.StatusCode}): {msg}");
        }
    }

    private async Task<T> SendAndReadAsync<T>(HttpMethod method, string path, object? body)
    {
        using var request = new HttpRequestMessage(method, path)
        {
            Content = CreateContent(body),
        };

        var response = await _http.SendAsync(request);
        if (!response.IsSuccessStatusCode)
        {
            var msg = await response.Content.ReadAsStringAsync();
            throw new HttpRequestException($"Mockly API {method.Method} {path} failed ({(int)response.StatusCode}): {msg}");
        }
        var json = await response.Content.ReadAsStringAsync();
        return JsonSerializer.Deserialize<T>(json, JsonOpts)!;
    }

    private static HttpContent CreateContent(object? body)
        => body != null
            ? new StringContent(JsonSerializer.Serialize(body, JsonOpts), Encoding.UTF8, "application/json")
            : new StringContent(string.Empty, Encoding.UTF8, "application/json");

    private static Task<int> GetFreePortAsync()
    {
        using var socket = new Socket(AddressFamily.InterNetwork, SocketType.Stream, ProtocolType.Tcp);
        socket.Bind(new IPEndPoint(IPAddress.Loopback, 0));
        return Task.FromResult(((IPEndPoint)socket.LocalEndPoint!).Port);
    }

    private static string WriteConfig(int apiPort, int httpPort, IReadOnlyList<Scenario>? scenarios)
        => WriteConfigIn(Directory.CreateTempSubdirectory("mockly-").FullName, apiPort, httpPort, scenarios, null);

    private static string WriteConfigIn(string dir, int apiPort, int httpPort, IReadOnlyList<Scenario>? scenarios,
        IReadOnlyList<PackEntry>? packs)
    {
        var scenariosYaml = new StringBuilder();
        if (scenarios != null && scenarios.Count > 0)
        {
            scenariosYaml.AppendLine("scenarios:");
            foreach (var scenario in scenarios)
            {
                scenariosYaml.AppendLine($"  - id: {PackEntry.Q(scenario.Id)}");
                scenariosYaml.AppendLine($"    name: {PackEntry.Q(scenario.Name)}");
                if (scenario.Description is not null) scenariosYaml.AppendLine($"    description: {PackEntry.Q(scenario.Description)}");
                if (scenario.Patches.Count > 0)
                {
                    scenariosYaml.AppendLine("    patches:");
                    foreach (var patch in scenario.Patches)
                    {
                        scenariosYaml.AppendLine($"      - mock_id: {PackEntry.Q(patch.MockId)}");
                        if (patch.Status.HasValue) scenariosYaml.AppendLine($"        status: {patch.Status}");
                        if (patch.Body != null) scenariosYaml.AppendLine($"        body: {PackEntry.Q(patch.Body)}");
                        if (patch.Headers is { Count: > 0 })
                        {
                            scenariosYaml.AppendLine("        headers:");
                            foreach (var header in patch.Headers)
                            {
                                scenariosYaml.AppendLine($"          {PackEntry.Q(header.Key)}: {PackEntry.Q(header.Value)}");
                            }
                        }
                        if (patch.Delay != null) scenariosYaml.AppendLine($"        delay: {PackEntry.Q(patch.Delay)}");
                        if (patch.Disabled.HasValue) scenariosYaml.AppendLine($"        disabled: {patch.Disabled.Value.ToString().ToLowerInvariant()}");
                    }
                }
            }
        }

        var yaml = $@"mockly:
  api:
    port: {apiPort}
protocols:
  http:
    enabled: true
    port: {httpPort}
{scenariosYaml}";

        if (packs is { Count: > 0 })
        {
            var packsYaml = new StringBuilder("packs:\n");
            foreach (var entry in packs) packsYaml.Append(entry.ToYaml());
            yaml += packsYaml;
        }

        var path = Path.Join(dir, "mockly.yaml");
        File.WriteAllText(path, yaml);
        return path;
    }

    private static async Task WaitReadyAsync(HttpClient http, TimeSpan maxWait, System.Diagnostics.Process? process = null)
    {
        var now = DateTime.UtcNow;
        // A wait too long for a DateTime never runs out (instead of overflowing).
        var deadline = maxWait >= DateTime.MaxValue - now ? DateTime.MaxValue : now + maxWait;
        while (DateTime.UtcNow < deadline)
        {
            if (process is { HasExited: true })
                throw new InvalidOperationException($"Mockly exited with code {process.ExitCode} before it became ready");
            try
            {
                var resp = await http.GetAsync("/api/protocols");
                if (resp.IsSuccessStatusCode) return;
            }
            catch (HttpRequestException) { }
            catch (TaskCanceledException) { }
            await Task.Delay(50);
        }
        throw new TimeoutException($"Mockly did not become ready within {maxWait.TotalSeconds}s");
    }

    private sealed record CountResponse([property: JsonPropertyName("count")] int Count);
}

public record MocklyServerOptions(
    IReadOnlyList<Scenario>? Scenarios = null,
    InstallOptions? InstallOptions = null)
{
    /// <summary>
    /// Mock packs to merge in at startup: references as in a <c>packs:</c> entry's <c>ref</c>
    /// (<c>[host/]namespace/name[:tag]</c>). A pack's mocks are served on the ports the pack declares.
    /// </summary>
    public IReadOnlyList<string>? Packs { get; init; }

    /// <summary>
    /// Mock packs with remaps or capabilities — <see cref="PackEntry.PortOffset"/>,
    /// <see cref="PackEntry.PathPrefix"/>, <see cref="PackEntry.Allow"/> — written after <see cref="Packs"/>
    /// and checked with mockly's own rules (<see cref="PackEntry.Validate"/>) before anything starts.
    /// A pack's mocks are served on the ports the pack declares, plus its port offset.
    /// </summary>
    public IReadOnlyList<PackEntry>? PackEntries { get; init; }

    /// <summary><see cref="Packs"/> followed by <see cref="PackEntries"/>, in the order they are written.</summary>
    internal IReadOnlyList<PackEntry> AllPackEntries()
        => (Packs ?? []).Select(r => new PackEntry(r)).Concat(PackEntries ?? []).ToArray();

    /// <summary>
    /// The project's <c>mockly.lock</c>: copied next to the generated config before start, so the
    /// versions it pins are used. Starting fails when it does not exist, unless
    /// <see cref="UpdateLock"/> is set (the write-back then creates it).
    /// </summary>
    public string? LockFile { get; init; }

    /// <summary>
    /// Write the lock Mockly ended up with back to <see cref="LockFile"/> (only when it changed),
    /// which it needs. Off by default, so tests never rewrite a committed lock on their own.
    /// </summary>
    public bool UpdateLock { get; init; }

    /// <summary>Pass <c>--frozen-lockfile</c>: fail unless the lock pins exactly the declared packs.</summary>
    public bool FrozenLockfile { get; init; }

    /// <summary>Pass <c>--offline</c>: packs come from the lock and the local cache only.</summary>
    public bool Offline { get; init; }

    /// <summary>
    /// Pass <c>--deny-yanked</c>: fail instead of warning when a pack version in use was yanked.
    /// It needs the network, so starting fails when it is combined with <see cref="Offline"/>.
    /// </summary>
    public bool DenyYanked { get; init; }

    /// <summary>
    /// Registry host (<c>host[:port]</c>) to bearer token, set as
    /// <c>MOCKLY_REGISTRY_TOKEN_&lt;HOST&gt;</c> on the mockly process only.
    /// </summary>
    public IReadOnlyDictionary<string, string>? RegistryTokens { get; init; }

    /// <summary>
    /// How long each start attempt waits for the management API to answer
    /// (default <see cref="MocklyServer.DefaultStartupTimeout"/>, 10 seconds). It must be positive.
    /// </summary>
    public TimeSpan? StartupTimeout { get; init; }
}
