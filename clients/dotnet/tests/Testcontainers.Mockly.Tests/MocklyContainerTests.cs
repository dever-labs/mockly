using System.Reflection;
using System.Text;
using System.Text.Json;
using Mockly.Driver;
using Mockly.Driver.Models;
using Testcontainers.Mockly;
using Xunit;

namespace Testcontainers.Mockly.Tests;

public sealed class MocklyContainerTests
{
    [Fact]
    public void MocklyBuilder_DefaultImage_IsCorrect()
    {
        Assert.Equal("ghcr.io/dever-labs/mockly:latest", MocklyBuilder.DefaultImage);
    }

    [Fact]
    public void MocklyBuilder_DefaultPorts_AreCorrect()
    {
        Assert.Equal((ushort)8090, MocklyBuilder.HttpPort);
        Assert.Equal((ushort)9091, MocklyBuilder.ApiPort);
    }

    [Fact]
    public async Task MocklyBuilder_WithInlineConfig_SetsConfig()
    {
        const string yaml = "mockly:\n  api:\n    port: 9091";

        var builder = new MocklyBuilder()
            .WithInlineConfig(yaml);

        var configuration = GetConfiguration(builder);

        Assert.Equal(yaml, configuration.InlineConfig);

        var resourceMappings = configuration.ResourceMappings
            .Where(resourceMapping => resourceMapping.Target == MocklyBuilder.ContainerConfigPath)
            .ToArray();

        Assert.NotEmpty(resourceMappings);
        var resourceMapping = resourceMappings[^1];
        var bytes = await resourceMapping.GetAllBytesAsync();

        Assert.Equal(yaml, Encoding.UTF8.GetString(bytes));
    }

    [Fact]
    public async Task MocklyBuilder_WithOptions_GeneratesScenarioYaml()
    {
        var options = new MocklyServerOptions(new[]
        {
            new Scenario(
                "my-scenario",
                "My Scenario",
                new[] { new ScenarioPatch("mock1", Status: 404) })
        });

        var builder = new MocklyBuilder()
            .WithOptions(options);

        var configuration = GetConfiguration(builder);
        var resourceMappings = configuration.ResourceMappings
            .Where(resourceMapping => resourceMapping.Target == MocklyBuilder.ContainerConfigPath)
            .ToArray();

        Assert.Same(options, configuration.Options);
        Assert.NotNull(configuration.InlineConfig);
        Assert.Contains("scenarios:", configuration.InlineConfig);
        Assert.Contains("id: \"my-scenario\"", configuration.InlineConfig);
        Assert.Contains("mock_id: \"mock1\"", configuration.InlineConfig);
        Assert.Contains("status: 404", configuration.InlineConfig);

        var bytes = await resourceMappings[^1].GetAllBytesAsync();
        var yaml = Encoding.UTF8.GetString(bytes);

        Assert.Contains("name: \"My Scenario\"", yaml);
    }

    [Fact]
    public void MocklyBuilder_WithOptions_WritesEmojiAsIsNotAsSurrogateEscapes()
    {
        // YAML rejects a "\ud83c\udf89" surrogate-pair escape; the character itself is fine.
        var options = new MocklyServerOptions(new[]
        {
            new Scenario("party", "Party \U0001F389", new[] { new ScenarioPatch("m1", Body: "{\"msg\":\"\U0001F389\"}\n") }),
        });

        var config = GetConfiguration(new MocklyBuilder().WithOptions(options)).InlineConfig!;

        Assert.Contains("name: \"Party \U0001F389\"", config);
        Assert.Contains("body: \"{\\\"msg\\\":\\\"\U0001F389\\\"}\\n\"", config);
        Assert.DoesNotContain("\\ud83c", config, StringComparison.OrdinalIgnoreCase);
    }

    [Fact]
    public void MocklyConfiguration_Merge_PrefersNewInlineConfig()
    {
        var merged = new MocklyConfiguration(
            new MocklyConfiguration("old"),
            new MocklyConfiguration("new"));

        Assert.Equal("new", merged.InlineConfig);
    }

    [Fact]
    public void MocklyConfiguration_Merge_PrefersNewOptions()
    {
        var oldOptions = new MocklyServerOptions(new[] { new Scenario("old", "Old", Array.Empty<ScenarioPatch>()) });
        var newOptions = new MocklyServerOptions(new[] { new Scenario("new", "New", Array.Empty<ScenarioPatch>()) });

        var merged = new MocklyConfiguration(
            new MocklyConfiguration(options: oldOptions),
            new MocklyConfiguration(options: newOptions));

        Assert.Same(newOptions, merged.Options);
    }

    [Fact]
    public async Task MocklyContainer_PostAsync_OmitsNullJsonValues()
    {
        var handler = new FakeHttpHandler();
        using var http = new HttpClient(handler) { BaseAddress = new Uri("http://127.0.0.1:9091") };

        var mock = new Mock(
            "m1",
            new MockRequest("GET", "/hello"),
            new MockResponse(200, "ok"));

        await MocklyContainer.PostAsync(http, "/api/mocks/http", mock);

        Assert.Single(handler.Requests);
        Assert.Equal("POST", handler.Requests[0].Method);
        Assert.Equal("/api/mocks/http", handler.Requests[0].PathAndQuery);

        using var json = JsonDocument.Parse(handler.Requests[0].Body!);
        var response = json.RootElement.GetProperty("response");
        Assert.False(response.TryGetProperty("headers", out _));
        Assert.False(response.TryGetProperty("delay", out _));
    }

    [Fact]
    public async Task MocklyContainer_GetListAsync_ReadsNullAsEmpty()
    {
        // mockly answers GET /api/mocks/http with `null` when there are no mocks.
        using var http = new HttpClient(new FakeHttpHandler { ResponseBody = "null" }) { BaseAddress = new Uri("http://127.0.0.1:9091") };

        Assert.Empty(await MocklyContainer.GetListAsync<Mock>(http, "/api/mocks/http", default));
    }

    [Fact]
    public async Task MocklyContainer_GetAsync_ParsesTypedLogs()
    {
        var handler = new FakeHttpHandler
        {
            ResponseBody = "[{\"id\":\"c1\",\"timestamp\":\"2026-01-01T00:00:00Z\",\"protocol\":\"http\",\"path\":\"/hello\",\"duration_ms\":1,\"matched_id\":\"m1\"}]"
        };
        using var http = new HttpClient(handler) { BaseAddress = new Uri("http://127.0.0.1:9091") };

        var logs = await MocklyContainer.GetAsync<IReadOnlyList<CallEntry>>(http, "/api/logs");

        Assert.Single(logs);
        Assert.Equal("m1", logs[0].MatchedId);
    }

    [Fact]
    public void MocklyContainer_ImplementsThePackOverloadsOfIMocklyServer()
    {
        // The interface's default implementations serve only local mocks;
        // MocklyContainer must replace every one of them.
        var map = typeof(MocklyContainer).GetInterfaceMap(typeof(IMocklyServer));
        var packMethods = map.InterfaceMethods
            .Select((m, i) => (Interface: m, Target: map.TargetMethods[i]))
            .Where(p => p.Interface.GetParameters().Any(x => x.Name == "pack"))
            .ToList();

        Assert.Equal(11, packMethods.Count);
        Assert.All(packMethods, p => Assert.Equal(typeof(MocklyContainer), p.Target.DeclaringType));
    }

    [Fact]
    public async Task MocklyContainer_GetAsync_ParsesMatchedSource()
    {
        var handler = new FakeHttpHandler
        {
            ResponseBody = "[{\"id\":\"c1\",\"timestamp\":\"t\",\"protocol\":\"http\",\"path\":\"/x\",\"duration_ms\":1,\"matched_id\":\"m1\",\"matched_source\":\"reg.example.com/acme/pay\"}]"
        };
        using var http = new HttpClient(handler) { BaseAddress = new Uri("http://127.0.0.1:9091") };

        var logs = await MocklyContainer.GetAsync<IReadOnlyList<CallEntry>>(http, MocklyPaths.Logs("/api/logs", "m1", "reg.example.com/acme/pay"));

        Assert.Equal("/api/logs?matched_id=m1&pack=reg.example.com%2Facme%2Fpay", handler.Requests.Single().PathAndQuery);
        Assert.Equal("reg.example.com/acme/pay", logs.Single().MatchedSource);
    }

    // A newer server adds fields (effective_path and source on a mock,
    // near_misses on a log entry, and more later): they must be ignored.
    [Fact]
    public async Task MocklyContainer_GetAsync_IgnoresUnknownFields()
    {
        using var mocksHttp = new HttpClient(new FakeHttpHandler { ResponseBody = "[{\"effective_path\":\"/svc/ping\",\"source\":\"reg.example.com/acme/pay\",\"future\":{\"id\":\"nested\"},\"id\":\"m1\",\"request\":{\"method\":\"GET\",\"path\":\"/ping\",\"x\":1},\"response\":{\"status\":201,\"y\":[1]}}]" }) { BaseAddress = new Uri("http://127.0.0.1:9091") };
        var mock = (await MocklyContainer.GetAsync<IReadOnlyList<Mock>>(mocksHttp, "/api/mocks/http")).Single();
        Assert.Equal(("m1", "/ping", 201), (mock.Id, mock.Request.Path, mock.Response.Status));

        using var logsHttp = new HttpClient(new FakeHttpHandler { ResponseBody = "[{\"near_misses\":[{\"mock_id\":\"m2\",\"reason\":\"path\"}],\"future\":true,\"id\":\"c1\",\"timestamp\":\"t\",\"protocol\":\"http\",\"path\":\"/x\",\"duration_ms\":1,\"matched_id\":\"m1\"}]" }) { BaseAddress = new Uri("http://127.0.0.1:9091") };
        var entry = (await MocklyContainer.GetAsync<IReadOnlyList<CallEntry>>(logsHttp, "/api/logs")).Single();
        Assert.Equal(("c1", "m1"), (entry.Id, entry.MatchedId));
    }

    private static MocklyConfiguration GetConfiguration(MocklyBuilder builder)
        => (MocklyConfiguration)typeof(MocklyBuilder)
            .GetProperty("DockerResourceConfiguration", BindingFlags.Instance | BindingFlags.NonPublic | BindingFlags.DeclaredOnly)!
            .GetValue(builder)!;

    private sealed class FakeHttpHandler : HttpMessageHandler
    {
        public List<(string Method, string PathAndQuery, string? Body)> Requests { get; } = new();

        public string ResponseBody { get; init; } = string.Empty;

        protected override async Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
        {
            var body = request.Content != null
                ? await request.Content.ReadAsStringAsync(cancellationToken)
                : null;

            Requests.Add((request.Method.Method, request.RequestUri!.PathAndQuery, body));
            return new HttpResponseMessage(System.Net.HttpStatusCode.OK)
            {
                Content = new StringContent(ResponseBody, Encoding.UTF8, "application/json"),
            };
        }
    }
}
