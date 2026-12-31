using System.Text.Json;
using Mockly.Driver;
using Xunit;

namespace Mockly.Driver.Tests;

/// <summary>
/// Starting with mock packs, against a fake mockly (Fixtures/fake_mockly.py) that records how
/// it was started to record.json beside itself, writes the content of write-lock (if any) as
/// the new mockly.lock, and serves /api/protocols.
/// </summary>
public sealed class MocklyPacksTests : IDisposable
{
    private readonly string _dir = Directory.CreateTempSubdirectory("mockly-dotnet-packs-test-").FullName;
    private readonly string _fake;
    private MocklyServer? _server;

    public MocklyPacksTests()
    {
        _fake = Path.Join(_dir, "mockly");
        File.Copy(Path.Join(AppContext.BaseDirectory, "Fixtures", "fake_mockly.py"), _fake);
        if (!OperatingSystem.IsWindows())
            File.SetUnixFileMode(_fake, UnixFileMode.UserRead | UnixFileMode.UserWrite | UnixFileMode.UserExecute);
    }

    public void Dispose()
    {
        _server?.StopAsync().GetAwaiter().GetResult();
        Directory.Delete(_dir, recursive: true);
    }

    private sealed record Record(
        string[] args,
        string config,
        string? lock_before,
        Dictionary<string, string> token_env);

    private async Task<Record> StartAsync(MocklyServerOptions opts)
    {
        _server = await MocklyServer.StartAsync(_fake, opts);
        return JsonSerializer.Deserialize<Record>(await File.ReadAllTextAsync(Path.Join(_dir, "record.json")))!;
    }

    private static bool Skip => OperatingSystem.IsWindows();

    [Fact]
    public async Task Packs_AreWrittenToTheConfig()
    {
        if (Skip) return;
        var rec = await StartAsync(new MocklyServerOptions { Packs = ["localhost:5000/acme/pay:^1.0.0", "team/o\"neil"] });
        Assert.Contains("packs:\n  - ref: \"localhost:5000/acme/pay:^1.0.0\"\n  - ref: \"team/o\\\"neil\"\n", rec.config);
        Assert.DoesNotContain("--frozen-lockfile", rec.args);
        Assert.DoesNotContain("--offline", rec.args);
        Assert.DoesNotContain("--deny-yanked", rec.args);
    }

    [Fact]
    public async Task PackEntries_AreWrittenAfterThePacks()
    {
        if (Skip) return;
        var rec = await StartAsync(new MocklyServerOptions
        {
            Packs = ["a/plain:1.0.0"],
            PackEntries = [new PackEntry("localhost:5000/acme/hooks:1.0.0") { PortOffset = 100, PathPrefix = "/hooks", Allow = [PackCapabilities.Webhooks] }],
        });
        Assert.Contains("packs:\n  - ref: \"a/plain:1.0.0\"\n  - ref: \"localhost:5000/acme/hooks:1.0.0\"\n"
            + "    path_prefix: \"/hooks\"\n    port_offset: 100\n    allow: [\"webhooks\"]\n", rec.config);
    }

    [Fact]
    public async Task InvalidPackEntry_IsRejectedBeforeStarting()
    {
        var e = await Assert.ThrowsAsync<ArgumentException>(() => MocklyServer.StartAsync(_fake,
            new MocklyServerOptions { PackEntries = [new PackEntry("a/b") { PortOffset = 70000 }] }));
        Assert.Contains("port_offset 70000", e.Message);
        Assert.False(File.Exists(Path.Join(_dir, "record.json")));
    }

    [Fact]
    public async Task NoPacks_NoPacksBlock()
    {
        if (Skip) return;
        var rec = await StartAsync(new MocklyServerOptions());
        Assert.DoesNotContain("packs:", rec.config);
    }

    [Fact]
    public async Task FrozenLockfileAndOffline_AreFlags()
    {
        if (Skip) return;
        var rec = await StartAsync(new MocklyServerOptions { Packs = ["a/b:1.0.0"], FrozenLockfile = true, Offline = true });
        Assert.Contains("--frozen-lockfile", rec.args);
        Assert.Contains("--offline", rec.args);
        Assert.DoesNotContain("--deny-yanked", rec.args);
    }

    [Fact]
    public async Task DenyYanked_IsAFlag()
    {
        if (Skip) return;
        var rec = await StartAsync(new MocklyServerOptions { Packs = ["a/b:1.0.0"], DenyYanked = true });
        Assert.Contains("--deny-yanked", rec.args);
    }

    [Fact]
    public async Task DenyYankedWithOffline_IsRejectedBeforeStarting()
    {
        var opts = new MocklyServerOptions { Packs = ["a/b:1.0.0"], Offline = true, DenyYanked = true };
        var ex = await Assert.ThrowsAsync<ArgumentException>(() => MocklyServer.StartAsync(_fake, opts));
        Assert.Contains("can't be combined with Offline", ex.Message);
        await Assert.ThrowsAsync<ArgumentException>(() => MocklyServer.CreateAsync(opts));
        Assert.False(File.Exists(Path.Join(_dir, "record.json")));
    }

    [Fact]
    public async Task StartupTimeout_IsHonoured()
    {
        if (Skip) return;
        await File.WriteAllTextAsync(Path.Join(_dir, "hang"), "");
        var watch = System.Diagnostics.Stopwatch.StartNew();
        await Assert.ThrowsAnyAsync<Exception>(() =>
            MocklyServer.StartAsync(_fake, new MocklyServerOptions { StartupTimeout = TimeSpan.FromMilliseconds(300) }));
        Assert.True(watch.Elapsed < TimeSpan.FromSeconds(8), $"took {watch.Elapsed}");
    }

    [Theory]
    [InlineData(0)]
    [InlineData(-1)]
    public async Task NonPositiveStartupTimeout_IsRejectedBeforeStarting(int ms)
    {
        var opts = new MocklyServerOptions { StartupTimeout = TimeSpan.FromMilliseconds(ms) };
        var ex = await Assert.ThrowsAsync<ArgumentOutOfRangeException>(() => MocklyServer.StartAsync(_fake, opts));
        Assert.Contains("StartupTimeout must be positive", ex.Message);
        Assert.False(File.Exists(Path.Join(_dir, "record.json")));
    }

    [Fact]
    public async Task HugeStartupTimeout_DoesNotOverflow()
    {
        if (Skip) return;
        await StartAsync(new MocklyServerOptions { StartupTimeout = TimeSpan.MaxValue });
    }

    [Fact]
    public async Task MissingLockFile_FailsFastWithoutUpdateLock()
    {
        var lockFile = Path.Join(_dir, "missing.lock");
        var opts = new MocklyServerOptions { Packs = ["a/b:1.0.0"], LockFile = lockFile };
        var ex = await Assert.ThrowsAsync<FileNotFoundException>(() => MocklyServer.StartAsync(_fake, opts));
        Assert.Equal($"lockFile {lockFile} does not exist", ex.Message);
        await Assert.ThrowsAsync<FileNotFoundException>(() => MocklyServer.CreateAsync(opts));
        Assert.False(File.Exists(Path.Join(_dir, "record.json")));
    }

    [Fact]
    public async Task UpdateLockWithoutLockFile_IsRejected()
    {
        var opts = new MocklyServerOptions { Packs = ["a/b:1.0.0"], UpdateLock = true };
        var ex = await Assert.ThrowsAsync<ArgumentException>(() => MocklyServer.StartAsync(_fake, opts));
        Assert.Contains("UpdateLock needs a LockFile", ex.Message);
    }

    [Fact]
    public async Task FailedLockCopy_RemovesTheConfigDir()
    {
        if (OperatingSystem.IsWindows()) return;
        var lockFile = Path.Join(_dir, "unreadable.lock");
        await File.WriteAllTextAsync(lockFile, "version: 1\nend: true\n");
        File.SetUnixFileMode(lockFile, UnixFileMode.None);
        if (Environment.UserName == "root") return; // root reads it anyway
        var marker = $"leak/check-{Guid.NewGuid():N}";
        await Assert.ThrowsAsync<UnauthorizedAccessException>(() =>
            MocklyServer.StartAsync(_fake, new MocklyServerOptions { Packs = [marker], LockFile = lockFile }));
        var leaked = Directory.EnumerateDirectories(Path.GetTempPath(), "mockly-*")
            .Select(d => Path.Join(d, "mockly.yaml"))
            .Where(f => File.Exists(f) && File.ReadAllText(f).Contains(marker));
        Assert.Empty(leaked);
    }

    [Fact]
    public async Task LockFile_IsCopiedIn_AndNotWrittenBackByDefault()
    {
        if (Skip) return;
        var lockFile = Path.Join(_dir, "project.lock");
        await File.WriteAllTextAsync(lockFile, "version: 1\nend: true\n");
        await File.WriteAllTextAsync(Path.Join(_dir, "write-lock"), "version: 1\nchanged\nend: true\n");
        var rec = await StartAsync(new MocklyServerOptions { Packs = ["a/b:1.0.0"], LockFile = lockFile });
        Assert.Equal("version: 1\nend: true\n", rec.lock_before);
        Assert.Equal("version: 1\nend: true\n", await File.ReadAllTextAsync(lockFile));
    }

    [Fact]
    public async Task UpdateLock_WritesTheNewLockBack()
    {
        if (Skip) return;
        var lockFile = Path.Join(_dir, "project.lock"); // does not exist yet
        await File.WriteAllTextAsync(Path.Join(_dir, "write-lock"), "version: 1\nnew\nend: true\n");
        var rec = await StartAsync(new MocklyServerOptions { Packs = ["a/b:1.0.0"], LockFile = lockFile, UpdateLock = true });
        Assert.Null(rec.lock_before);
        Assert.Equal("version: 1\nnew\nend: true\n", await File.ReadAllTextAsync(lockFile));
    }

    [Fact]
    public async Task ConfigDir_IsRemovedOnStop()
    {
        if (Skip) return;
        var rec = await StartAsync(new MocklyServerOptions());
        var cfg = rec.args[2];
        Assert.Equal("mockly.yaml", Path.GetFileName(cfg));
        await _server!.StopAsync();
        _server = null;
        Assert.False(Directory.Exists(Path.GetDirectoryName(cfg)));
    }

    [Fact]
    public async Task RegistryTokens_ReachTheProcessOnly()
    {
        if (Skip) return;
        var rec = await StartAsync(new MocklyServerOptions
        {
            RegistryTokens = new Dictionary<string, string>
            {
                ["localhost:5055"] = "tok-a",
                ["mockly-packs.dever.dk"] = "tok-b",
            },
        });
        Assert.Equal("tok-a", rec.token_env["MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"]);
        Assert.Equal("tok-b", rec.token_env["MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK"]);
        Assert.Null(Environment.GetEnvironmentVariable("MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"));
        Assert.DoesNotContain("tok-", string.Join(" ", rec.args) + rec.config);
    }

    [Fact]
    public async Task ExitDuringStartup_FailsWithStderrButNotTheToken()
    {
        if (Skip) return;
        await File.WriteAllTextAsync(Path.Join(_dir, "fail"), "Error: pack: mockly.lock is missing");
        var ex = await Assert.ThrowsAsync<InvalidOperationException>(() => StartAsync(new MocklyServerOptions
        {
            Packs = ["a/b:1.0.0"],
            FrozenLockfile = true,
            RegistryTokens = new Dictionary<string, string> { ["localhost:5055"] = "s3cr3t" },
        }));
        Assert.Contains("mockly.lock is missing", ex.Message);
        Assert.DoesNotContain("s3cr3t", ex.ToString());
    }

    [Fact]
    public async Task InvalidRegistryHost_NamesHostNotToken()
    {
        var ex = await Assert.ThrowsAsync<ArgumentException>(() => MocklyServer.CreateAsync(new MocklyServerOptions
        {
            RegistryTokens = new Dictionary<string, string> { ["bad host"] = "s3cr3t" },
        }));
        Assert.Contains("bad host", ex.Message);
        Assert.DoesNotContain("s3cr3t", ex.Message);
    }

    [Theory]
    [InlineData("mockly-packs.dever.dk", "MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK")]
    [InlineData("mockly-registry.acme.internal:5000", "MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL___5000")]
    [InlineData("localhost:5055", "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055")]
    [InlineData("LocalHost.:05055", "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055")]
    [InlineData("packs-acme.com", "MOCKLY_REGISTRY_TOKEN_PACKS__ACME_COM")]
    [InlineData("127.0.0.1:5000", "MOCKLY_REGISTRY_TOKEN_127_0_0_1___5000")]
    [InlineData("[::1]:5000", "MOCKLY_REGISTRY_TOKEN__00000000000000000000000000000001___5000")]
    [InlineData("[::ffff:1.2.3.4]", "MOCKLY_REGISTRY_TOKEN__00000000000000000000FFFF01020304")]
    public void EnvVarName_MatchesMockly(string host, string want)
        => Assert.Equal(want, RegistryTokens.EnvVarName(host));

    [Theory]
    [InlineData("")]
    [InlineData("bad host")]
    [InlineData("-x.com")]
    [InlineData("x.com:")]
    [InlineData("x.com:0")]
    [InlineData("x.com:70000")]
    [InlineData("[::1")]
    [InlineData("[1.2.3.4]")]
    [InlineData("a_b.com")]
    public void EnvVarName_RejectsInvalidHosts(string host)
        => Assert.Throws<ArgumentException>(() => RegistryTokens.EnvVarName(host));
}
