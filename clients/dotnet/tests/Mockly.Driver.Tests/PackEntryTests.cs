using Mockly.Driver;
using Xunit;

namespace Mockly.Driver.Tests;

public sealed class PackEntryTests
{
    // The cases of mockly's own reference tests (internal/pack/ref_test.go) that decide the id.
    [Theory]
    [InlineData("payments-team/payments-api", "mockly-packs.dever.dk/payments-team/payments-api")]
    [InlineData("payments-team/payments-api:2.3.0", "mockly-packs.dever.dk/payments-team/payments-api")]
    [InlineData("mockly-registry.acme.internal/payments-team/payments-api:^2.3.0", "mockly-registry.acme.internal/payments-team/payments-api")]
    [InlineData("localhost:5000/ns/name:1.0.0", "localhost:5000/ns/name")]
    [InlineData("localhost/ns/name", "localhost/ns/name")]
    [InlineData("acme.example/a/b:~1.4.0", "acme.example/a/b")]
    [InlineData("a.io/ns/name:latest", "a.io/ns/name")]
    [InlineData("a.io/ns/name:1.2.3-rc.1", "a.io/ns/name")]
    [InlineData("a.io/my.ns/my-name_v2", "a.io/my.ns/my-name_v2")]
    [InlineData("[::1]:5000/ns/name:1.0.0", "[::1]:5000/ns/name")]
    [InlineData("  acme/api:^1.0.0  ", "mockly-packs.dever.dk/acme/api")]
    [InlineData("[::1]/ns/n", "[::1]/ns/n")]
    [InlineData("a/b#frag", "mockly-packs.dever.dk/a/b")]
    [InlineData("A.Example.COM/ns/name:1.0.0", "A.Example.COM/ns/name")]
    public void PackId(string reference, string want)
        => Assert.Equal(want, PackEntry.PackId(reference, PackEntry.DefaultRegistryHost));

    [Theory]
    [InlineData("")]
    [InlineData("   ")]
    [InlineData("just-a-name")]
    [InlineData("a.io/too/many/segments")]
    [InlineData("a.io/ns/name:")]
    [InlineData("a.io/UPPER/name")]
    [InlineData("a.io/ns/Name")]
    [InlineData("a.io/ns/-bad")]
    [InlineData("a.io/ns/bad-")]
    [InlineData("acme/api\n:1.0.0")]
    public void PackId_Rejects(string reference)
        => Assert.Throws<ArgumentException>(() => PackEntry.PackId(reference, PackEntry.DefaultRegistryHost));

    [Fact]
    public void PackId_DefaultHost()
    {
        Assert.Equal("packs.acme.internal/team/api", PackEntry.PackId("team/api:1.0.0", "packs.acme.internal"));
        Assert.Equal("other.host/team/api", PackEntry.PackId("other.host/team/api:1.0.0", "packs.acme.internal"));
        var env = Environment.GetEnvironmentVariable("MOCKLY_DEFAULT_REGISTRY_HOST")?.Trim();
        var host = string.IsNullOrEmpty(env) ? PackEntry.DefaultRegistryHost : env;
        Assert.Equal(host + "/team/api", PackEntry.PackId("team/api"));
    }

    public static TheoryData<PackEntry, string> InvalidEntries => new()
    {
        { new PackEntry(" "), "ref must not be empty" },
        { new PackEntry("a/b") { PortOffset = -1 }, "port_offset -1 is out of range" },
        { new PackEntry("a/b") { PortOffset = 65535 }, "port_offset 65535 is out of range" },
        { new PackEntry("a/b") { PathPrefix = "orders" }, "path_prefix" },
        { new PackEntry("a/b") { PathPrefix = "/orders/" }, "path_prefix" },
        { new PackEntry("a/b") { PathPrefix = "/a//b" }, "path_prefix" },
        { new PackEntry("a/b") { PathPrefix = "/a/.." }, "path_prefix" },
        { new PackEntry("a/b") { PathPrefix = "/{id}" }, "path_prefix" },
        { new PackEntry("a/b") { PathPrefix = "/orders\n" }, "path_prefix" },
        { new PackEntry("a/b") { Allow = ["webhook"] }, "unknown capability \"webhook\"" },
        { new PackEntry("a/b") { Allow = [PackCapabilities.LocalNetwork] }, "needs" },
    };

    [Theory]
    [MemberData(nameof(InvalidEntries))]
    public void Validate_Rejects(PackEntry entry, string want)
        => Assert.Contains(want, Assert.Throws<ArgumentException>(entry.Validate).Message);

    [Fact]
    public void Validate_AcceptsTheEdgesMocklyAccepts()
        => new PackEntry("a/b")
        {
            PortOffset = 65534,
            PathPrefix = "/api/v2.1~x_y-z",
            Allow = [PackCapabilities.SnmpTraps, PackCapabilities.LocalNetwork, PackCapabilities.GlobalFaults],
        }.Validate();

    [Fact]
    public void Validate_AcceptsDuplicateCapabilities() // as mockly does
        => new PackEntry("a/b") { Allow = [PackCapabilities.Webhooks, PackCapabilities.Webhooks] }.Validate();

    [Fact]
    public void ToYaml_QuotesEveryString()
    {
        Assert.Equal("  - ref: \"a/b\"\n", new PackEntry("a/b").ToYaml());
        Assert.Equal(
            "  - ref: \"team/o'neil\\\"x\"\n    path_prefix: \"/hooks\"\n    port_offset: 100\n    allow: [\"webhooks\", \"local-network\"]\n",
            new PackEntry("team/o'neil\"x") { PortOffset = 100, PathPrefix = "/hooks", Allow = ["webhooks", "local-network"] }.ToYaml());
    }
}
