using System.Diagnostics;
using System.Net;
using System.Net.Http;
using System.Net.Sockets;
using System.Text;
using Mockly.Driver;
using Mockly.Driver.Models;
using Xunit;

namespace Mockly.Driver.Tests;

/// <summary>
/// Drives a real mockly binary (the one <c>MOCKLY_BINARY</c> names; CI builds it from this
/// checkout), so the config the driver writes is parsed by mockly itself and every call goes to
/// its real management API. A no-op when <c>MOCKLY_BINARY</c> is not set (a failure on CI); run only these with
/// <c>dotnet test --filter Category=RealBinary</c>.
/// </summary>
[Trait("Category", "RealBinary")]
public sealed class MocklyRealBinaryTests
{
    private static readonly string? BinaryPath = Environment.GetEnvironmentVariable("MOCKLY_BINARY");

    /// <summary>
    /// Whether to run: locally only with MOCKLY_BINARY set, but on CI (<c>CI=true</c>, as GitHub
    /// Actions sets) a missing MOCKLY_BINARY is a failure, not a silent pass.
    /// </summary>
    private static bool ShouldRun()
    {
        if (!string.IsNullOrEmpty(BinaryPath)) return true;
        Assert.False(string.Equals(Environment.GetEnvironmentVariable("CI"), "true", StringComparison.OrdinalIgnoreCase),
            "MOCKLY_BINARY is not set on CI: build mockly and point MOCKLY_BINARY at it (or filter out Category=RealBinary)");
        return false;
    }

    /// <summary>A JSON body that needs escaping in YAML: quotes, a backslash, a line break, a tab, emoji.</summary>
    private const string BootBody = "{\"error\": \"it's down \U0001F389\", \"path\": \"C:\\\\tmp\"}\nline two\tend \U0001D11E";

    [Fact]
    public async Task FullLifecycle_AgainstARealBinary()
    {
        if (!ShouldRun()) return;

        var opts = new MocklyServerOptions(Scenarios:
        [
            new Scenario("boot", "Boot \"scenario\" \U0001F680",
            [
                new ScenarioPatch("ping", 503, BootBody, Headers: new() { ["X-Reason"] = "maintenance: planned" }),
            ], Description: "from the generated config"),
        ]);
        using var http = new HttpClient();
        var server = await MocklyServer.StartAsync(BinaryPath!, opts);
        try
        {
            // The startup scenario came through the generated YAML intact.
            var boot = Assert.Single(await server.ListScenariosAsync());
            Assert.Equal("boot", boot.Id);
            Assert.Equal("Boot \"scenario\" \U0001F680", boot.Name);
            Assert.Equal("from the generated config", boot.Description);
            Assert.Equal(BootBody, boot.Patches[0].Body);
            Assert.Equal("maintenance: planned", boot.Patches[0].Headers!["X-Reason"]);

            // No mocks yet: mockly answers null, the driver an empty list.
            Assert.Empty(await server.ListMocksAsync());

            await server.AddMockAsync(new Mock("ping", new MockRequest("GET", "/ping"),
                new MockResponse(200, "pong", new() { ["X-Mock"] = "yes" })));
            Assert.Equal("/ping", Assert.Single(await server.ListMocksAsync()).Request.Path);

            var resp = await http.GetAsync($"{server.HttpBase}/ping");
            Assert.Equal(200, (int)resp.StatusCode);
            Assert.Equal("pong", await resp.Content.ReadAsStringAsync());
            Assert.Equal("yes", resp.Headers.GetValues("X-Mock").Single());

            Assert.Equal(1, (await server.WaitForCallsAsync("ping", 1, TimeSpan.FromSeconds(5))).Count);
            var calls = await server.GetCallsAsync("ping");
            Assert.Equal("ping", calls.MockId);
            Assert.Equal(1, calls.Count);
            Assert.Equal(1, await server.GetLogsCountAsync("ping"));

            // The startup scenario patches the mock once activated.
            await server.ActivateScenarioAsync("boot");
            Assert.Equal(["boot"], (await server.ListActiveScenariosAsync()).Active);
            resp = await http.GetAsync($"{server.HttpBase}/ping");
            Assert.Equal(503, (int)resp.StatusCode);
            Assert.Equal(BootBody, await resp.Content.ReadAsStringAsync());
            await server.DeactivateScenarioAsync("boot");
            Assert.Equal(200, (int)(await http.GetAsync($"{server.HttpBase}/ping")).StatusCode);

            // A scenario created at runtime.
            var created = await server.CreateScenarioAsync(new Scenario("teapot", "Teapot", [new ScenarioPatch("ping", 418)]));
            Assert.Equal("teapot", created.Id);
            await server.ActivateScenarioAsync("teapot");
            Assert.Equal(418, (int)(await http.GetAsync($"{server.HttpBase}/ping")).StatusCode);
            await server.DeactivateScenarioAsync("teapot");

            // A fault, then clearing it.
            await server.SetFaultAsync(new FaultConfig(true, Status: 502));
            Assert.Equal(502, (int)(await http.GetAsync($"{server.HttpBase}/ping")).StatusCode);
            await server.ClearFaultAsync();
            Assert.Equal(200, (int)(await http.GetAsync($"{server.HttpBase}/ping")).StatusCode);

            // State.
            Assert.Equal("v1", (await server.SetStateAsync(new() { ["k1"] = "v1" }))["k1"]);
            Assert.Equal("v1", (await server.GetStateAsync())["k1"]);
            await server.DeleteStateAsync("k1");
            Assert.False((await server.GetStateAsync()).ContainsKey("k1"));

            // Reset drops the runtime mock and the recorded calls.
            await server.ResetAsync();
            Assert.Empty(await server.ListMocksAsync());
            Assert.Equal(0, await server.GetLogsCountAsync());
        }
        finally
        {
            await server.StopAsync();
        }

        // Stopped: the management API no longer answers.
        await Assert.ThrowsAsync<HttpRequestException>(() => http.GetAsync($"{server.ApiBase}/api/protocols"));
    }

    [Fact]
    public async Task InvalidConfig_FailsFastWithMocklysError()
    {
        if (!ShouldRun()) return;

        // A patch delay that is no duration: mockly refuses the config and exits, not retried.
        var opts = new MocklyServerOptions(Scenarios: [new Scenario("a", "a", [new ScenarioPatch("m", Delay: "soon")])]);
        var ex = await Assert.ThrowsAsync<InvalidOperationException>(() => MocklyServer.StartAsync(BinaryPath!, opts));
        Assert.Contains("invalid duration \"soon\"", ex.Message);
        Assert.DoesNotContain("after 3 attempts", ex.Message);
    }

    private static int FreePort()
    {
        using var socket = new Socket(AddressFamily.InterNetwork, SocketType.Stream, ProtocolType.Tcp);
        socket.Bind(new IPEndPoint(IPAddress.Loopback, 0));
        return ((IPEndPoint)socket.LocalEndPoint!).Port;
    }

    /// <summary>Starts <c>mockly</c> with these arguments, its output collected into <paramref name="output"/>.</summary>
    private static Process Spawn(StringBuilder output, IDictionary<string, string> env, params string[] args)
    {
        var psi = new ProcessStartInfo(BinaryPath!, args) { RedirectStandardOutput = true, RedirectStandardError = true };
        foreach (var (k, v) in env) psi.Environment[k] = v;
        var proc = new Process { StartInfo = psi };
        proc.OutputDataReceived += (_, e) => { lock (output) output.AppendLine(e.Data); };
        proc.ErrorDataReceived += (_, e) => { lock (output) output.AppendLine(e.Data); };
        proc.Start();
        proc.BeginOutputReadLine();
        proc.BeginErrorReadLine();
        return proc;
    }

    /// <summary>
    /// A pack published to a local <c>mockly registry serve</c>, served with a port offset and a path
    /// prefix, whose scenario and state are driven through the <c>pack</c> overloads (<c>?pack=</c>).
    /// </summary>
    [Fact]
    public async Task Pack_FromALocalRegistry_ScenarioAndStateByPack()
    {
        if (!ShouldRun()) return;

        var dir = Directory.CreateTempSubdirectory("mockly-dotnet-pack-e2e-").FullName;
        var savedCache = Environment.GetEnvironmentVariable("MOCKLY_CACHE_DIR");
        Environment.SetEnvironmentVariable("MOCKLY_CACHE_DIR", Path.Join(dir, "cache"));
        using var http = new HttpClient();
        var regPort = FreePort();
        var servedPort = FreePort();
        const int portOffset = 7;
        var host = $"localhost:{regPort}";
        const string token = "e2e-registry-token";
        var regOut = new StringBuilder();
        Process? registry = null;
        MocklyServer? server = null;
        try
        {
            await File.WriteAllTextAsync(Path.Join(dir, "registry.yaml"),
                $"listen: \"127.0.0.1:{regPort}\"\nstorage: {PackEntry.Q(Path.Join(dir, "storage"))}\ntokens:\n  - name: e2e\n    env: E2E_REGISTRY_TOKEN\n    publish: [\"*\"]\n");
            registry = Spawn(regOut, new Dictionary<string, string> { ["E2E_REGISTRY_TOKEN"] = token },
                "registry", "serve", "--config", Path.Join(dir, "registry.yaml"));
            var deadline = DateTime.UtcNow.AddSeconds(15);
            while (true)
            {
                try
                {
                    if ((await http.GetAsync($"http://127.0.0.1:{regPort}/readyz")).IsSuccessStatusCode) break;
                }
                catch (HttpRequestException) { }
                Assert.True(DateTime.UtcNow < deadline && !registry.HasExited, $"registry not ready: {regOut}");
                await Task.Delay(100);
            }

            // The pack declares servedPort - portOffset; the entry moves it to servedPort.
            var src = Path.Join(dir, "src");
            Directory.CreateDirectory(src);
            await File.WriteAllTextAsync(Path.Join(src, "pack.yaml"), "description: .NET driver e2e pack\n");
            await File.WriteAllTextAsync(Path.Join(src, "mockly.yaml"),
                $"protocols:\n  http:\n    enabled: true\n    port: {servedPort - portOffset}\n    mocks:\n" +
                "      - id: hello\n        request: {method: GET, path: /hello}\n        response: {status: 200, body: 'from-pack{{state \"mode\"}}'}\n" +
                "scenarios:\n  - id: down\n    name: Down\n    patches:\n      - mock_id: hello\n        status: 503\n        body: pack-down\n");
            var pubOut = new StringBuilder();
            using (var pub = Spawn(pubOut, new Dictionary<string, string> { [RegistryTokens.EnvVarName(host)] = token },
                       "publish", src, "-t", $"{host}/acme/hello:1.0.0"))
            {
                await pub.WaitForExitAsync();
                Assert.True(pub.ExitCode == 0, $"mockly publish: {pubOut}");
            }

            var reference = $"{host}/acme/hello:^1.0.0";
            server = await MocklyServer.StartAsync(BinaryPath!, new MocklyServerOptions
            {
                PackEntries = [new PackEntry(reference) { PortOffset = portOffset, PathPrefix = "/p", Allow = [PackCapabilities.Webhooks] }],
            });
            var pack = PackEntry.PackId(reference);
            Assert.Equal($"{host}/acme/hello", pack);

            async Task<(int, string)> Hit()
            {
                var resp = await http.GetAsync($"http://127.0.0.1:{servedPort}/p/hello");
                return ((int)resp.StatusCode, await resp.Content.ReadAsStringAsync());
            }

            Assert.Equal((200, "from-pack"), await Hit());

            // State: the pack's own namespace, not the local one.
            await server.SetStateAsync(new() { ["mode"] = "-on" }, pack);
            Assert.Equal((200, "from-pack-on"), await Hit());
            Assert.Equal("-on", (await server.GetStateAsync(pack))["mode"]);
            Assert.False((await server.GetStateAsync()).ContainsKey("mode"));

            // The pack's scenario, addressed by pack.
            await server.ActivateScenarioAsync("down", pack);
            Assert.Equal((503, "pack-down"), await Hit());
            Assert.Equal("Down", (await server.GetScenarioAsync("down", pack)).Name);
            await server.DeactivateScenarioAsync("down", pack);
            Assert.Equal((200, "from-pack-on"), await Hit());

            await server.DeleteStateAsync("mode", pack);
            Assert.Equal((200, "from-pack"), await Hit());
        }
        finally
        {
            if (server is not null) await server.StopAsync();
            if (registry is not null)
            {
                if (!registry.HasExited) registry.Kill();
                await registry.WaitForExitAsync();
                registry.Dispose();
            }
            Environment.SetEnvironmentVariable("MOCKLY_CACHE_DIR", savedCache);
            Directory.Delete(dir, recursive: true);
        }
    }
}
