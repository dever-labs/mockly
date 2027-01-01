using System.Net;
using System.Net.Sockets;
using System.Runtime.InteropServices;
using System.Security.Cryptography;
using System.Text;
using Mockly.Driver;
using Xunit;

namespace Mockly.Driver.Tests;

/// <summary>
/// The download path of <see cref="MocklyInstaller.InstallAsync(InstallOptions?)"/>, against a
/// local release server that <c>MOCKLY_DOWNLOAD_BASE_URL</c> points at, serving
/// <c>/&lt;version&gt;/checksums.txt</c> and <c>/&lt;version&gt;/&lt;asset&gt;</c> as goreleaser publishes them.
/// </summary>
public sealed class MocklyInstallerDownloadTests : IAsyncDisposable
{
    private const string Version = "v9.9.9";
    private static readonly byte[] Binary = Encoding.UTF8.GetBytes("#!/bin/sh\necho fake mockly\n");

    private readonly string _binDir = Directory.CreateTempSubdirectory("mockly-dotnet-install-test-").FullName;
    private readonly TcpListener _listener = new(IPAddress.Loopback, 0);
    private readonly CancellationTokenSource _cts = new();
    private readonly Task _serving;

    /// <summary>Path to body, and how many of its bytes to send before hanging up (null: all).</summary>
    private readonly Dictionary<string, (byte[] Body, int? Send)> _routes = new();
    private readonly List<string> _requested = new();

    /// <summary>Path to the Location a 302 sends it to.</summary>
    private readonly Dictionary<string, string> _redirects = new();

    public MocklyInstallerDownloadTests()
    {
        _listener.Start();
        _serving = ServeAsync();
    }

    public async ValueTask DisposeAsync()
    {
        _cts.Cancel();
        _listener.Stop();
        try
        {
            await _serving;
        }
        catch (Exception ex) when (ex is OperationCanceledException or ObjectDisposedException or SocketException or IOException)
        {
            // Stopped: the pending accept was cancelled, or the listener closed under it.
        }
        Directory.Delete(_binDir, recursive: true);
    }

    /// <summary>
    /// A minimal HTTP/1.1 server: one request per connection, announcing the whole body's
    /// Content-Length and then hanging up — after all of it, or after a cut-off part.
    /// </summary>
    private async Task ServeAsync()
    {
        while (!_cts.IsCancellationRequested)
        {
            using var client = await _listener.AcceptTcpClientAsync(_cts.Token);
            var stream = client.GetStream();
            using var reader = new StreamReader(stream, Encoding.ASCII, leaveOpen: true);
            var requestLine = await reader.ReadLineAsync() ?? "";
            while (!string.IsNullOrEmpty(await reader.ReadLineAsync())) { }
            var path = requestLine.Split(' ').ElementAtOrDefault(1) ?? "";
            lock (_requested) _requested.Add(path);
            byte[] head;
            if (_redirects.TryGetValue(path, out var to))
            {
                head = Encoding.ASCII.GetBytes($"HTTP/1.1 302 Found\r\nLocation: {to}\r\nContent-Length: 0\r\nConnection: close\r\n\r\n");
                await stream.WriteAsync(head);
            }
            else if (_routes.TryGetValue(path, out var route))
            {
                head = Encoding.ASCII.GetBytes($"HTTP/1.1 200 OK\r\nContent-Length: {route.Body.Length}\r\nConnection: close\r\n\r\n");
                await stream.WriteAsync(head);
                await stream.WriteAsync(route.Body.AsMemory(0, route.Send ?? route.Body.Length));
            }
            else
            {
                head = Encoding.ASCII.GetBytes("HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n");
                await stream.WriteAsync(head);
            }
            await stream.FlushAsync();
        }
    }

    private string BaseUrl => $"http://127.0.0.1:{((IPEndPoint)_listener.LocalEndpoint).Port}";

    private static string Asset => MocklyInstaller.GetAssetName(
        OperatingSystem.IsWindows() ? OSPlatform.Windows : OperatingSystem.IsMacOS() ? OSPlatform.OSX : OSPlatform.Linux,
        RuntimeInformation.OSArchitecture);

    private static string Sha256(byte[] data) => Convert.ToHexString(SHA256.HashData(data)).ToLowerInvariant();

    private void Serve(string name, byte[] body, int? send = null) => _routes[$"/{Version}/{name}"] = (body, send);

    private void ServeChecksumsFor(byte[] binary)
        => Serve(MocklyInstaller.ChecksumsFile, Encoding.UTF8.GetBytes(
            $"{Sha256(Encoding.UTF8.GetBytes("other"))}  mockly-other-os\n{Sha256(binary)}  {Asset}\n"));

    private Task<string> InstallAsync(string? baseUrl = null)
        => MocklyInstaller.InstallAsync(new InstallOptions(BinDir: _binDir), new Dictionary<string, string>
        {
            ["MOCKLY_DOWNLOAD_BASE_URL"] = baseUrl ?? BaseUrl,
            ["MOCKLY_VERSION"] = Version,
            // The test server is plain http.
            [MocklyInstaller.AllowInsecureEnv] = "1",
        });

    private string Dest => Path.Join(_binDir, OperatingSystem.IsWindows() ? "mockly.exe" : "mockly");

    /// <summary>Nothing left behind: no partial binary, no temp file.</summary>
    private void AssertNothingInstalled() => Assert.Empty(Directory.GetFiles(_binDir));

    [Fact]
    public async Task Install_DownloadsVerifiesAndMakesTheBinaryExecutable()
    {
        Serve(Asset, Binary);
        ServeChecksumsFor(Binary);

        var path = await InstallAsync(BaseUrl + "/"); // a trailing slash is tolerated

        Assert.Equal(Dest, path);
        Assert.Equal(Binary, await File.ReadAllBytesAsync(Dest));
        if (!OperatingSystem.IsWindows())
            Assert.True(File.GetUnixFileMode(Dest).HasFlag(UnixFileMode.UserExecute));
        Assert.Contains($"/{Version}/{Asset}", _requested);
        Assert.Contains($"/{Version}/checksums.txt", _requested);
        Assert.Single(Directory.GetFiles(_binDir)); // no temp file left behind
    }

    [Theory]
    [InlineData(null)]
    [InlineData("true")] // only 1 opts in
    public async Task Install_HttpMirror_IsRefusedWithoutTheOptIn(string? optIn)
    {
        Serve(Asset, Binary);
        ServeChecksumsFor(Binary);
        var env = new Dictionary<string, string> { ["MOCKLY_DOWNLOAD_BASE_URL"] = BaseUrl, ["MOCKLY_VERSION"] = Version };
        if (optIn != null) env[MocklyInstaller.AllowInsecureEnv] = optIn;

        var ex = await Assert.ThrowsAsync<InvalidOperationException>(
            () => MocklyInstaller.InstallAsync(new InstallOptions(BinDir: _binDir), env));

        Assert.Contains("not https", ex.Message);
        Assert.Contains("MOCKLY_ALLOW_INSECURE_DOWNLOAD=1", ex.Message);
        lock (_requested) Assert.Empty(_requested); // nothing fetched over http
        AssertNothingInstalled();
    }

    [Fact]
    public void RequireSecure_PassesOnlyHttpsWithoutTheOptIn()
    {
        MocklyInstaller.RequireSecure(new Uri("https://github.com/x"), allowInsecure: false);
        // What a redirect from an https mirror to http is checked with, hop by hop.
        var ex = Assert.Throws<InvalidOperationException>(
            () => MocklyInstaller.RequireSecure(new Uri("http://mirror.example/x"), allowInsecure: false));
        Assert.Contains("http://mirror.example/x", ex.Message);
        MocklyInstaller.RequireSecure(new Uri("http://mirror.example/x"), allowInsecure: true);
    }

    [Fact]
    public async Task Install_FollowsRedirects()
    {
        _redirects[$"/{Version}/{Asset}"] = "/storage/blob";
        _routes["/storage/blob"] = (Binary, null);
        ServeChecksumsFor(Binary);

        await InstallAsync();

        Assert.Equal(Binary, await File.ReadAllBytesAsync(Dest));
        Assert.Contains("/storage/blob", _requested);
    }

    [Fact]
    public async Task Install_MissingBinary_IsAClearError()
    {
        ServeChecksumsFor(Binary);

        var ex = await Assert.ThrowsAsync<HttpRequestException>(() => InstallAsync());

        Assert.Contains($"{BaseUrl}/{Version}/{Asset}", ex.Message);
        Assert.Contains("HTTP 404", ex.Message);
        Assert.Equal(HttpStatusCode.NotFound, ex.StatusCode);
        AssertNothingInstalled();
    }

    [Fact]
    public async Task Install_MissingChecksumsFile_IsAClearError()
    {
        Serve(Asset, Binary);

        var ex = await Assert.ThrowsAsync<HttpRequestException>(() => InstallAsync());

        Assert.Contains("checksums.txt", ex.Message);
        Assert.Contains("HTTP 404", ex.Message);
        Assert.Contains("mirror must serve checksums.txt alongside the binaries", ex.Message);
        AssertNothingInstalled();
    }

    [Fact]
    public async Task Install_ChecksumsWithoutTheAsset_IsRejected()
    {
        Serve(Asset, Binary);
        Serve(MocklyInstaller.ChecksumsFile, Encoding.UTF8.GetBytes($"{Sha256(Binary)}  mockly-plan9-mips\n"));

        var ex = await Assert.ThrowsAsync<InvalidOperationException>(() => InstallAsync());

        Assert.Contains($"no entry for {Asset}", ex.Message);
        AssertNothingInstalled();
    }

    [Fact]
    public async Task Install_CorruptDownload_FailsTheChecksum()
    {
        Serve(Asset, Encoding.UTF8.GetBytes("tampered"));
        ServeChecksumsFor(Binary);

        var ex = await Assert.ThrowsAsync<InvalidOperationException>(() => InstallAsync());

        Assert.Contains("Checksum mismatch", ex.Message);
        Assert.Contains(Sha256(Binary), ex.Message);
        AssertNothingInstalled();
    }

    [Fact]
    public async Task Install_TruncatedDownload_IsNotInstalled()
    {
        Serve(Asset, Binary, send: Binary.Length / 2);
        ServeChecksumsFor(Binary);

        await Assert.ThrowsAnyAsync<Exception>(() => InstallAsync());

        AssertNothingInstalled();
    }

    [Theory]
    [InlineData("linux", Architecture.X64, "mockly-linux-amd64")]
    [InlineData("linux", Architecture.Arm64, "mockly-linux-arm64")]
    [InlineData("osx", Architecture.X64, "mockly-darwin-amd64")]
    [InlineData("osx", Architecture.Arm64, "mockly-darwin-arm64")]
    [InlineData("windows", Architecture.X64, "mockly-windows-amd64.exe")]
    // No windows/arm64 build is released: the amd64 one runs under emulation.
    [InlineData("windows", Architecture.Arm64, "mockly-windows-amd64.exe")]
    public void AssetName_IsTheReleaseAsset(string os, Architecture arch, string expected)
        => Assert.Equal(expected, MocklyInstaller.GetAssetName(OSPlatform.Create(os.ToUpperInvariant()), arch));

    [Fact]
    public void AssetNaming_MatchesGoreleaser()
    {
        // Walk up from the test output to the repository root, where .goreleaser.yaml is.
        var dir = new DirectoryInfo(AppContext.BaseDirectory);
        while (dir != null && !File.Exists(Path.Join(dir.FullName, ".goreleaser.yaml"))) dir = dir.Parent;
        if (dir == null) return; // not in the mockly repository
        var yaml = File.ReadAllText(Path.Join(dir.FullName, ".goreleaser.yaml")).Replace("\r\n", "\n");

        Assert.Contains("formats: [binary]\n    name_template: \"mockly-{{ .Os }}-{{ .Arch }}\"", yaml);
        Assert.Contains($"checksum:\n  name_template: {MocklyInstaller.ChecksumsFile}", yaml);
        // windows/arm64 is not built; if it ever is, GetAssetName should pick it.
        Assert.Contains("ignore:\n      - goos: windows\n        goarch: arm64", yaml);
    }
}
