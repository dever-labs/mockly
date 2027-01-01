using System.Net.Http;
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
}
