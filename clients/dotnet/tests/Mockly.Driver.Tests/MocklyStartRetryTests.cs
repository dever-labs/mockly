using Mockly.Driver;
using Xunit;

namespace Mockly.Driver.Tests;

/// <summary>
/// The port-conflict retry, against the fake mockly (Fixtures/fake_mockly.py): while its
/// conflict file holds a count above zero, a start exits with mockly's "address already in
/// use" error; every start logs its api port to starts.log.
/// </summary>
public sealed class MocklyStartRetryTests : IDisposable
{
    private readonly string _dir = Directory.CreateTempSubdirectory("mockly-dotnet-retry-test-").FullName;
    private readonly string _fake;

    public MocklyStartRetryTests()
    {
        _fake = Path.Join(_dir, "mockly");
        File.Copy(Path.Join(AppContext.BaseDirectory, "Fixtures", "fake_mockly.py"), _fake);
        if (!OperatingSystem.IsWindows())
            File.SetUnixFileMode(_fake, UnixFileMode.UserRead | UnixFileMode.UserWrite | UnixFileMode.UserExecute);
    }

    public void Dispose() => Directory.Delete(_dir, recursive: true);

    // The fake is a python script run through its #! line.
    private static bool Skip => OperatingSystem.IsWindows();

    private string[] Starts() => File.ReadAllLines(Path.Join(_dir, "starts.log"));

    [Fact]
    public async Task PortConflict_IsRetriedOnNewPorts()
    {
        if (Skip) return;
        File.WriteAllText(Path.Join(_dir, "conflict"), "1");

        await using var server = await MocklyServer.StartAsync(_fake, new MocklyServerOptions());

        var starts = Starts();
        Assert.Equal(2, starts.Length);
        Assert.NotEqual(starts[0], starts[1]);
        Assert.Equal(server.ApiPort.ToString(System.Globalization.CultureInfo.InvariantCulture), starts[1]);
    }

    [Fact]
    public async Task PortConflict_GivesUpAfterThreeAttempts()
    {
        if (Skip) return;
        File.WriteAllText(Path.Join(_dir, "conflict"), "5");

        var ex = await Assert.ThrowsAsync<InvalidOperationException>(
            () => MocklyServer.StartAsync(_fake, new MocklyServerOptions()));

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
            () => MocklyServer.StartAsync(_fake, new MocklyServerOptions()));

        Assert.Single(Starts());
        Assert.Contains("invalid config: boom", ex.Message);
    }
}
