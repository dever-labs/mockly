using System.Reflection;
using System.Text;
using Mockly.Driver;
using Testcontainers.Mockly;
using Xunit;

namespace Testcontainers.Mockly.Tests;

public sealed class MocklyBuilderPacksTests
{
    private static MocklyConfiguration GetConfiguration(MocklyBuilder builder)
        => (MocklyConfiguration)typeof(MocklyBuilder)
            .GetProperty("DockerResourceConfiguration", BindingFlags.Instance | BindingFlags.NonPublic | BindingFlags.DeclaredOnly)!
            .GetValue(builder)!;

    [Fact]
    public void WithPacks_AccumulatesAndIsAppendedToTheConfig()
    {
        var builder = new MocklyBuilder().WithPacks("localhost:5000/acme/pay:^1.0.0").WithInlineConfig("protocols: {}").WithPacks("team/orders");
        var configuration = GetConfiguration(builder);

        Assert.Equal(new[] { "localhost:5000/acme/pay:^1.0.0", "team/orders" }, configuration.Packs);
        Assert.Equal("protocols: {}\npacks:\n  - ref: \"localhost:5000/acme/pay:^1.0.0\"\n  - ref: \"team/orders\"\n",
            MocklyBuilder.AppendPacks(configuration.InlineConfig!, configuration.PackEntries!));
    }

    [Fact]
    public void WithPackEntries_KeepOrderAndWriteRemapsAndAllow()
    {
        var builder = new MocklyBuilder().WithInlineConfig("protocols: {}")
            .WithPacks("a/plain:1.0.0")
            .WithPackEntries(new PackEntry("team/o'neil:1.0.0") { PortOffset = 100, PathPrefix = "/hooks", Allow = ["webhooks", "local-network"] })
            .WithOptions(new MocklyServerOptions { PackEntries = [new PackEntry("z/last") { PortOffset = 1 }] })
            .WithInlineConfig("protocols: {}");
        var configuration = GetConfiguration(builder);

        Assert.Equal(new[] { "a/plain:1.0.0", "team/o'neil:1.0.0", "z/last" }, configuration.Packs);
        Assert.Equal("protocols: {}\npacks:\n  - ref: \"a/plain:1.0.0\"\n  - ref: \"team/o'neil:1.0.0\"\n"
            + "    path_prefix: \"/hooks\"\n    port_offset: 100\n    allow: [\"webhooks\", \"local-network\"]\n"
            + "  - ref: \"z/last\"\n    port_offset: 1\n",
            MocklyBuilder.AppendPacks(configuration.InlineConfig!, configuration.PackEntries!));
    }

    [Fact]
    public void WithPackEntries_RejectsAnEntryMocklyWouldRefuse()
    {
        Assert.Throws<ArgumentException>(() => new MocklyBuilder().WithPackEntries(new PackEntry("a/b") { PortOffset = 65535 }));
        Assert.Throws<ArgumentException>(() => new MocklyBuilder().WithPackEntries(new PackEntry("a/b") { PathPrefix = "/x/" }));
        Assert.Throws<ArgumentException>(() => new MocklyBuilder().WithPackEntries(new PackEntry("a/b") { Allow = ["local-network"] }));
        Assert.Throws<ArgumentException>(() => new MocklyBuilder().WithPackEntries(new PackEntry("a/b") { PathPrefix = "/x\n" }));
        Assert.Throws<ArgumentException>(() => new MocklyBuilder().WithPacks(" "));
    }

    [Fact]
    public void PackId_UsesTheBuiltInDefaultHost()
    {
        Assert.Equal("mockly-packs.dever.dk/acme/api", MocklyBuilder.PackId("acme/api:^1.0.0"));
        Assert.Equal("registry.example.com/acme/api", MocklyBuilder.PackId("registry.example.com/acme/api:1.2.0"));
        Assert.Equal("packs.acme.internal/acme/api", MocklyBuilder.PackId("acme/api", "packs.acme.internal"));
        Assert.Throws<ArgumentException>(() => MocklyBuilder.PackId("acme/api\n:1.0.0"));
    }

    [Fact]
    public void NoPacks_LeavesPacksNull()
        => Assert.Null(GetConfiguration(new MocklyBuilder()).Packs);

    [Fact]
    public async Task WithLockFile_CopiesAnExistingLock()
    {
        var lockFile = Path.Join(Path.GetTempPath(), $"mockly-{Guid.NewGuid():N}.lock");
        await File.WriteAllTextAsync(lockFile, "version: 1\nend: true\n");
        try
        {
            var mapping = GetConfiguration(new MocklyBuilder().WithLockFile(lockFile)).ResourceMappings
                .Single(m => m.Target == MocklyBuilder.ContainerLockPath);
            Assert.Equal("version: 1\nend: true\n", Encoding.UTF8.GetString(await mapping.GetAllBytesAsync()));
        }
        finally
        {
            File.Delete(lockFile);
        }

        var ex = Assert.Throws<FileNotFoundException>(() => new MocklyBuilder().WithLockFile(lockFile));
        Assert.Equal($"lockFile {lockFile} does not exist", ex.Message);
        Assert.Throws<FileNotFoundException>(() => new MocklyBuilder().WithOptions(new MocklyServerOptions { LockFile = lockFile }));
    }

    [Fact]
    public void WithPacks_AndAnInlineConfigWithPacks_FailBuild()
    {
        var ex = Assert.Throws<ArgumentException>(() =>
            new MocklyBuilder().WithInlineConfig("protocols: {}\npacks:\n  - ref: x/y:1.0.0\n").WithPacks("a/b:1.0.0").Build());
        Assert.Contains("already has a top-level packs: block", ex.Message);
        Assert.Throws<ArgumentException>(() =>
            new MocklyBuilder().WithPacks("a/b:1.0.0").WithInlineConfig("packs: [{ref: x/y:1.0.0}]").Build());
        new MocklyBuilder().WithInlineConfig("packs:\n  - ref: x/y:1.0.0\n").Build(); // alone: fine
    }

    [Fact]
    public void WithOptions_RejectsUpdateLock()
    {
        var ex = Assert.Throws<ArgumentException>(() =>
            new MocklyBuilder().WithOptions(new MocklyServerOptions { Packs = ["a/b:1.0.0"], UpdateLock = true }));
        Assert.Contains("UpdateLock isn't supported", ex.Message);
    }

    [Theory]
    [InlineData(0)]
    [InlineData(-1)]
    public void WithOptions_RejectsANonPositiveStartupTimeout(int ms)
        => Assert.Throws<ArgumentOutOfRangeException>(() =>
            new MocklyBuilder().WithOptions(new MocklyServerOptions { StartupTimeout = TimeSpan.FromMilliseconds(ms) }));

    [Fact]
    public void WithOptions_StartupTimeoutBoundsTheWait()
    {
        var configuration = new MocklyBuilder()
            .WithOptions(new MocklyServerOptions { StartupTimeout = TimeSpan.FromSeconds(7) })
            .BuildConfiguration();
        var waits = configuration.WaitStrategies.Cast<DotNet.Testcontainers.Configurations.WaitStrategy>().ToList();
        Assert.Equal(TimeSpan.FromSeconds(7), waits[^1].Timeout); // the API wait, added last
        Assert.Equal(new MocklyBuilder().BuildConfiguration().WaitStrategies.Count(), waits.Count); // replaced, not added
    }

    [Fact]
    public void FlagsTokensAndCacheDir_ReachTheContainerConfiguration()
    {
        var configuration = GetConfiguration(new MocklyBuilder()
            .WithFrozenLockfile()
            .WithOffline()
            .WithRegistryToken("localhost:5055", "tok")
            .WithCacheDir("/host/cache"));

        Assert.Equal(new[] { "start", "-c", "/config/mockly.yaml", "--frozen-lockfile", "--offline" }, configuration.Command);
        Assert.Equal("tok", configuration.Environments["MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"]);
        Assert.Equal(MocklyBuilder.ContainerCacheDir, configuration.Environments["MOCKLY_CACHE_DIR"]);
        Assert.Contains(configuration.Mounts, m => m.Source == "/host/cache" && m.Target == MocklyBuilder.ContainerCacheDir);
    }

    [Fact]
    public void WithDenyYanked_AddsTheFlag()
        => Assert.Contains("--deny-yanked", GetConfiguration(new MocklyBuilder().WithDenyYanked()).Command);

    [Fact]
    public void DenyYankedWithOffline_FailsBuild()
    {
        var ex = Assert.Throws<ArgumentException>(() => new MocklyBuilder().WithOffline().WithDenyYanked().Build());
        Assert.Contains("can't be combined with WithOffline", ex.Message);
        Assert.Throws<ArgumentException>(() =>
            new MocklyBuilder().WithOptions(new MocklyServerOptions { Offline = true, DenyYanked = true }).Build());
    }

    [Fact]
    public void WithOptions_AppliesThePackOptions()
    {
        var configuration = GetConfiguration(new MocklyBuilder().WithOptions(new MocklyServerOptions
        {
            Packs = ["a/b:1.0.0"],
            FrozenLockfile = true,
            Offline = true,
            RegistryTokens = new Dictionary<string, string> { ["localhost:5055"] = "tok" },
        }));

        Assert.Equal(new[] { "a/b:1.0.0" }, configuration.Packs);
        Assert.Contains("--frozen-lockfile", configuration.Command);
        Assert.Contains("--offline", configuration.Command);
        Assert.Equal("tok", configuration.Environments["MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"]);
    }

    [Fact]
    public void WithRegistryToken_InvalidHost_NamesHostNotToken()
    {
        var ex = Assert.Throws<ArgumentException>(() => new MocklyBuilder().WithRegistryToken("bad host", "s3cr3t"));
        Assert.Contains("bad host", ex.Message);
        Assert.DoesNotContain("s3cr3t", ex.Message);
    }
}
