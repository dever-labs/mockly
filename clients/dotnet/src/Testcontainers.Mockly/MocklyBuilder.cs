namespace Testcontainers.Mockly;

using System.Text.Json;

/// <summary>Fluent builder for <see cref="MocklyContainer"/>.</summary>
public sealed class MocklyBuilder : ContainerBuilder<MocklyBuilder, MocklyContainer, MocklyConfiguration>
{
    /// <summary>The default Docker image used when no custom image is specified.</summary>
    public const string DefaultImage = "ghcr.io/dever-labs/mockly:latest";

    /// <summary>The container port on which Mockly serves HTTP mocks.</summary>
    public const ushort HttpPort = 8090;

    /// <summary>The container port on which the Mockly management API listens.</summary>
    public const ushort ApiPort = 9091;

    internal const string DefaultConfigYaml = """
        mockly:
          api:
            port: 9091
        protocols:
          http:
            enabled: true
            port: 8090
        """;

    internal const string ContainerConfigPath = "/config/mockly.yaml";

    /// <summary>Where <see cref="WithLockFile"/> puts the project's <c>mockly.lock</c>, next to the config.</summary>
    public const string ContainerLockPath = "/config/mockly.lock";

    /// <summary>Where <see cref="WithCacheDir"/> mounts the pack cache.</summary>
    public const string ContainerCacheDir = "/cache";

    /// <summary>Initialises a new <see cref="MocklyBuilder"/> with default configuration.</summary>
    public MocklyBuilder()
        : this(new MocklyConfiguration())
    {
        DockerResourceConfiguration = Init().WithImage(DefaultImage).DockerResourceConfiguration;
    }

    private MocklyBuilder(MocklyConfiguration resourceConfiguration)
        : base(resourceConfiguration)
    {
        DockerResourceConfiguration = resourceConfiguration;
    }

    /// <inheritdoc />
    protected override MocklyConfiguration DockerResourceConfiguration { get; }

    /// <summary>
    /// Overrides the YAML configuration file copied into the container at startup.
    /// The provided YAML replaces the default config; use this to customise ports,
    /// protocols, or scenarios.
    /// </summary>
    /// <param name="yaml">Full YAML content to write to <c>/config/mockly.yaml</c>.</param>
    public MocklyBuilder WithInlineConfig(string yaml)
    {
        return Merge(DockerResourceConfiguration, new MocklyConfiguration(yaml))
            .WithResourceMapping(Encoding.UTF8.GetBytes(yaml), ContainerConfigPath);
    }

    /// <summary>
    /// Generates Mockly YAML from structured options and applies it as the container configuration.
    /// </summary>
    public MocklyBuilder WithOptions(MocklyServerOptions options)
    {
        ArgumentNullException.ThrowIfNull(options);

        var yaml = BuildOptionsYaml(options);
        var builder = Merge(DockerResourceConfiguration, new MocklyConfiguration(yaml, options))
            .WithResourceMapping(Encoding.UTF8.GetBytes(yaml), ContainerConfigPath);
        if (options.Packs is { Count: > 0 }) builder = builder.WithPacks(options.Packs.ToArray());
        if (options.LockFile is not null) builder = builder.WithLockFile(options.LockFile);
        if (options.FrozenLockfile) builder = builder.WithFrozenLockfile();
        if (options.Offline) builder = builder.WithOffline();
        if (options.DenyYanked) builder = builder.WithDenyYanked();
        foreach (var (host, token) in options.RegistryTokens ?? new Dictionary<string, string>())
            builder = builder.WithRegistryToken(host, token);
        return builder;
    }

    /// <summary>
    /// Declares mock packs (references as in a <c>packs:</c> entry's <c>ref</c>), appended to the
    /// config — the default one, <see cref="WithInlineConfig"/>'s or <see cref="WithOptions"/>'s —
    /// as a top-level <c>packs:</c> block. A pack's mocks are served on the ports the pack declares:
    /// publish them with <c>WithPortBinding(port, true)</c>.
    /// </summary>
    public MocklyBuilder WithPacks(params string[] references)
        => Merge(DockerResourceConfiguration, new MocklyConfiguration(packs: references));

    /// <summary>
    /// Copies the project's <c>mockly.lock</c> (a host path) to <see cref="ContainerLockPath"/>, so the
    /// versions it pins are used. A file that does not exist is skipped (with
    /// <see cref="WithFrozenLockfile"/> Mockly then fails).
    /// </summary>
    public MocklyBuilder WithLockFile(string hostPath)
        => File.Exists(hostPath)
            ? WithResourceMapping(File.ReadAllBytes(hostPath), ContainerLockPath)
            : this;

    /// <summary>Passes <c>--frozen-lockfile</c> to <c>mockly start</c>.</summary>
    public MocklyBuilder WithFrozenLockfile() => WithCommand("--frozen-lockfile");

    /// <summary>Passes <c>--offline</c> to <c>mockly start</c>: packs come from the lock and the pack cache only.</summary>
    public MocklyBuilder WithOffline() => WithCommand("--offline");

    /// <summary>
    /// Passes <c>--deny-yanked</c> to <c>mockly start</c>: fail instead of warning when a pack version in use was yanked.
    /// It needs the network, so <see cref="Build"/> fails when it is combined with <see cref="WithOffline"/>.
    /// </summary>
    public MocklyBuilder WithDenyYanked() => WithCommand("--deny-yanked");

    /// <summary>
    /// Sets a registry's bearer token as <c>MOCKLY_REGISTRY_TOKEN_&lt;HOST&gt;</c> in the container's
    /// environment (see <see cref="RegistryTokens.EnvVarName"/>).
    /// </summary>
    /// <exception cref="ArgumentException">The host is invalid (the message names the host only).</exception>
    public MocklyBuilder WithRegistryToken(string host, string token)
        => WithEnvironment(RegistryTokens.EnvVarName(host), token);

    /// <summary>
    /// Bind-mounts a host directory as the pack cache (<c>MOCKLY_CACHE_DIR</c>), so packs are not
    /// downloaded on every run. The container runs as UID 65532, which must be able to write to it
    /// for downloads and <c>--frozen-lockfile</c>.
    /// </summary>
    public MocklyBuilder WithCacheDir(string hostDir)
        => WithEnvironment("MOCKLY_CACHE_DIR", ContainerCacheDir)
            .WithBindMount(Path.GetFullPath(hostDir), ContainerCacheDir, AccessMode.ReadWrite);

    /// <inheritdoc />
    public override MocklyContainer Build()
    {
        Validate();
        var configuration = DockerResourceConfiguration;
        if (configuration.Packs is { Count: > 0 } packs)
        {
            var yaml = AppendPacks(configuration.InlineConfig ?? DefaultConfigYaml, packs);
            configuration = WithResourceMapping(Encoding.UTF8.GetBytes(yaml), ContainerConfigPath).DockerResourceConfiguration;
        }
        return new MocklyContainer(configuration);
    }

    /// <inheritdoc />
    protected override void Validate()
    {
        var command = DockerResourceConfiguration.Command?.ToArray() ?? [];
        if (command.Contains("--offline") && command.Contains("--deny-yanked"))
            throw new ArgumentException(
                "WithDenyYanked can't be combined with WithOffline: --deny-yanked reads each pack's yank state from the registry");
        base.Validate();
    }

    internal static string AppendPacks(string yaml, IReadOnlyList<string> packs)
    {
        var sb = new StringBuilder(yaml);
        if (yaml.Length > 0 && !yaml.EndsWith('\n')) sb.Append('\n');
        sb.Append("packs:\n");
        foreach (var reference in packs) sb.Append("  - ref: ").Append(YamlStr(reference)).Append('\n');
        return sb.ToString();
    }

    /// <inheritdoc />
    protected override MocklyBuilder Init()
    {
        return base.Init()
            .WithPortBinding(HttpPort, true)
            .WithPortBinding(ApiPort, true)
            .WithCommand("start", "-c", ContainerConfigPath)
            .WithResourceMapping(Encoding.UTF8.GetBytes(DefaultConfigYaml), ContainerConfigPath)
            .WithWaitStrategy(Wait.ForUnixContainer().UntilHttpRequestIsSucceeded(request => request.ForPort(ApiPort).ForPath("/api/protocols")));
    }

    /// <inheritdoc />
    protected override MocklyBuilder Clone(IResourceConfiguration<CreateContainerParameters> resourceConfiguration)
    {
        return Merge(DockerResourceConfiguration, new MocklyConfiguration(resourceConfiguration));
    }

    /// <inheritdoc />
    protected override MocklyBuilder Clone(IContainerConfiguration resourceConfiguration)
    {
        return Merge(DockerResourceConfiguration, new MocklyConfiguration(resourceConfiguration));
    }

    /// <inheritdoc />
    protected override MocklyBuilder Merge(MocklyConfiguration oldValue, MocklyConfiguration newValue)
    {
        return new MocklyBuilder(new MocklyConfiguration(oldValue, newValue));
    }

    private static string BuildOptionsYaml(MocklyServerOptions options)
    {
        var yaml = new StringBuilder(DefaultConfigYaml.TrimEnd());
        AppendScenariosYaml(yaml, options.Scenarios);
        return yaml.AppendLine().ToString();
    }

    private static void AppendScenariosYaml(StringBuilder yaml, IReadOnlyList<Scenario>? scenarios)
    {
        if (scenarios is not { Count: > 0 })
        {
            return;
        }

        yaml.AppendLine();
        yaml.AppendLine("scenarios:");
        foreach (var scenario in scenarios)
        {
            yaml.AppendLine($"  - id: {YamlStr(scenario.Id)}");
            yaml.AppendLine($"    name: {YamlStr(scenario.Name)}");
            if (scenario.Description is not null)
            {
                yaml.AppendLine($"    description: {YamlStr(scenario.Description)}");
            }

            if (scenario.Patches.Count <= 0)
            {
                continue;
            }

            yaml.AppendLine("    patches:");
            foreach (var patch in scenario.Patches)
            {
                yaml.AppendLine($"      - mock_id: {YamlStr(patch.MockId)}");
                if (patch.Status.HasValue)
                {
                    yaml.AppendLine($"        status: {patch.Status}");
                }

                if (patch.Body is not null)
                {
                    yaml.AppendLine($"        body: {YamlStr(patch.Body)}");
                }

                if (patch.Headers is { Count: > 0 })
                {
                    yaml.AppendLine("        headers:");
                    foreach (var header in patch.Headers)
                    {
                        yaml.AppendLine($"          {YamlStr(header.Key)}: {YamlStr(header.Value)}");
                    }
                }

                if (patch.Delay is not null)
                {
                    yaml.AppendLine($"        delay: {YamlStr(patch.Delay)}");
                }

                if (patch.Disabled.HasValue)
                {
                    yaml.AppendLine($"        disabled: {patch.Disabled.Value.ToString().ToLowerInvariant()}");
                }
            }
        }
    }

    // JSON-serialized strings are valid YAML double-quoted scalars and safely
    // escape all special characters (quotes, backslashes, newlines, etc.).
    private static string YamlStr(string value) => JsonSerializer.Serialize(value);
}
