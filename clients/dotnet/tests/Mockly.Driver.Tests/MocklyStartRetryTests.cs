using Mockly.Driver;
using Xunit;

namespace Mockly.Driver.Tests;

/// <summary>
/// The port-conflict retry, against the fake mockly (<see cref="FakeMockly"/>): with a
/// port-conflicts file holding N, the first N starts exit with mockly's "address already in
/// use" error; every start appends its api port to attempts.
/// </summary>
public sealed class MocklyStartRetryTests : IDisposable
{
    private readonly string _dir = Directory.CreateTempSubdirectory("mockly-dotnet-retry-test-").FullName;
    private readonly string? _fake;

    public MocklyStartRetryTests() => _fake = FakeMockly.CopyInto(_dir);

    public void Dispose() => Directory.Delete(_dir, recursive: true);

    // No Go to build the fake with (only off CI).
    private bool Skip => _fake is null;

    // Where the fake would be, for the tests that fail before starting it.
    private string Fake => _fake ?? Path.Join(_dir, "mockly");

    private string[] Starts() => File.ReadAllLines(Path.Join(_dir, "attempts"));

    [Fact]
    public async Task PortConflict_IsRetriedOnNewPorts()
    {
        if (Skip) return;
        File.WriteAllText(Path.Join(_dir, "port-conflicts"), "1");

        await using var server = await MocklyServer.StartAsync(Fake, new MocklyServerOptions());

        var starts = Starts();
        Assert.Equal(2, starts.Length);
        Assert.NotEqual(starts[0], starts[1]);
        Assert.Equal(server.ApiPort.ToString(System.Globalization.CultureInfo.InvariantCulture), starts[1]);
    }

    [Fact]
    public async Task PortConflict_GivesUpAfterThreeAttempts()
    {
        if (Skip) return;
        File.WriteAllText(Path.Join(_dir, "port-conflicts"), "5");

        var ex = await Assert.ThrowsAsync<InvalidOperationException>(
            () => MocklyServer.StartAsync(Fake, new MocklyServerOptions()));

        Assert.Equal(3, Starts().Length);
        Assert.Contains("after 3 attempts", ex.Message);
        Assert.Contains("address already in use", ex.Message);
    }

    [Fact]
    public async Task OtherStartupError_IsNotRetried()
    {
        if (Skip) return;
        File.WriteAllText(Path.Join(_dir, "fail"), "Error: invalid config: boom");

        var ex = await Assert.ThrowsAsync<InvalidOperationException>(
            () => MocklyServer.StartAsync(Fake, new MocklyServerOptions()));

        Assert.Single(Starts());
        Assert.Contains("invalid config: boom", ex.Message);
    }
}
