namespace Testcontainers.Mockly;

using System.Text.Json;

/// <summary>Fluent builder for <see cref="MocklyContainer"/>.</summary>
public sealed partial class MocklyBuilder : ContainerBuilder<MocklyBuilder, MocklyContainer, MocklyConfiguration>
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
    /// Generates Mockly YAML from structured options and applies it as the container configuration,
    /// with the pack options. <see cref="MocklyServerOptions.StartupTimeout"/> bounds the wait for the
    /// management API. <see cref="MocklyServerOptions.UpdateLock"/> is not supported: the lock Mockly
    /// writes stays inside the container, so run <c>mockly fetch</c> to update the project's lock.
    /// </summary>
    /// <exception cref="ArgumentException">
    /// <see cref="MocklyServerOptions.UpdateLock"/> is set, or <see cref="MocklyServerOptions.StartupTimeout"/> isn't positive.
    /// </exception>
    public MocklyBuilder WithOptions(MocklyServerOptions options)
    {
        ArgumentNullException.ThrowIfNull(options);
        if (options.UpdateLock)
            throw new ArgumentException(
                "UpdateLock isn't supported by the Testcontainers module: the lock mockly writes stays in the container; "
                + "run `mockly fetch` to update the project's lock",
                nameof(options));
        if (options.StartupTimeout is { } timeout && timeout <= TimeSpan.Zero)
            throw new ArgumentOutOfRangeException(nameof(options), "StartupTimeout must be positive");

        var yaml = BuildOptionsYaml(options);
        var builder = Merge(DockerResourceConfiguration, new MocklyConfiguration(yaml, options))
            .WithResourceMapping(Encoding.UTF8.GetBytes(yaml), ContainerConfigPath);
        if (options.Packs is { Count: > 0 }) builder = builder.WithPacks(options.Packs.ToArray());
        if (options.PackEntries is { Count: > 0 }) builder = builder.WithPackEntries(options.PackEntries.ToArray());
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
    /// as a top-level <c>packs:</c> block. <see cref="Build"/> fails when <see cref="WithInlineConfig"/>'s
    /// YAML has a <c>packs:</c> block of its own: list every pack in one place. A pack's mocks are
    /// served on the ports the pack declares: publish them with <c>WithPortBinding(port, true)</c>.
    /// </summary>
    /// <exception cref="ArgumentException">An empty reference.</exception>
    public MocklyBuilder WithPacks(params string[] references)
    {
        foreach (var reference in references) new PackEntry(reference).Validate();
        return Merge(DockerResourceConfiguration, new MocklyConfiguration(packs: references));
    }

    /// <summary>
    /// Declares mock packs with remaps or capabilities (<see cref="PackEntry.PortOffset"/>,
    /// <see cref="PackEntry.PathPrefix"/>, <see cref="PackEntry.Allow"/>), appended like
    /// <see cref="WithPacks"/>. A pack's ports move by its port offset, so publish the moved port: a
    /// pack on 8080 with <c>PortOffset = 100</c> is served on 8180 in the container
    /// (<c>WithPortBinding(8180, true)</c>, then <c>GetMappedPublicPort(8180)</c>).
    /// </summary>
    /// <exception cref="ArgumentException">An entry mockly would refuse (see <see cref="PackEntry.Validate"/>).</exception>
    public MocklyBuilder WithPackEntries(params PackEntry[] entries)
    {
        foreach (var entry in entries) entry.Validate();
        return Merge(DockerResourceConfiguration, new MocklyConfiguration(packEntries: entries));
    }

    /// <summary>
    /// The <c>host/namespace/name</c> id of a pack reference, for the <c>pack</c> argument of the call,
    /// scenario and state helpers. A reference without a host resolves against
    /// <see cref="PackEntry.DefaultRegistryHost"/>: the container does not see this process's
    /// <c>MOCKLY_DEFAULT_REGISTRY_HOST</c> (pass <paramref name="defaultHost"/> if you set it in the container).
    /// </summary>
    public static string PackId(string reference, string defaultHost = PackEntry.DefaultRegistryHost)
        => PackEntry.PackId(reference, defaultHost);

    /// <summary>
    /// Copies the project's <c>mockly.lock</c> (a host path) to <see cref="ContainerLockPath"/>, so the
    /// versions it pins are used.
    /// </summary>
    /// <exception cref="FileNotFoundException">The file does not exist.</exception>
    public MocklyBuilder WithLockFile(string hostPath)
        => File.Exists(hostPath)
            ? WithResourceMapping(File.ReadAllBytes(hostPath), ContainerLockPath)
            : throw new FileNotFoundException($"lockFile {hostPath} does not exist", hostPath);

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
    public override MocklyContainer Build() => new(BuildConfiguration());

    /// <summary>The validated configuration <see cref="Build"/> starts the container with.</summary>
    internal MocklyConfiguration BuildConfiguration()
    {
        Validate();
        var timeout = DockerResourceConfiguration.Options?.StartupTimeout;
        var builder = WithWaitStrategy(Wait.ForUnixContainer().UntilHttpRequestIsSucceeded(
            request => request.ForPort(ApiPort).ForPath("/api/protocols"),
            wait =>
            {
                if (timeout is { } t) wait.WithTimeout(t);
            }));
        if (DockerResourceConfiguration.PackEntries is { Count: > 0 } packs)
        {
            var yaml = AppendPacks(DockerResourceConfiguration.InlineConfig ?? DefaultConfigYaml, packs);
            builder = builder.WithResourceMapping(Encoding.UTF8.GetBytes(yaml), ContainerConfigPath);
        }
        return builder.DockerResourceConfiguration;
    }

    /// <inheritdoc />
    protected override void Validate()
    {
        var command = DockerResourceConfiguration.Command?.ToArray() ?? [];
        if (command.Contains("--offline") && command.Contains("--deny-yanked"))
            throw new ArgumentException(
                "WithDenyYanked can't be combined with WithOffline: --deny-yanked reads each pack's yank state from the registry");
        if (DockerResourceConfiguration.PackEntries is { Count: > 0 } && DockerResourceConfiguration.InlineConfig is { } yaml
            && TopLevelPacks().IsMatch(yaml))
            throw new ArgumentException(
                "the inline config already has a top-level packs: block; list every pack there or with WithPacks, not both");
        base.Validate();
    }

    [System.Text.RegularExpressions.GeneratedRegex(@"^packs[ \t]*:", System.Text.RegularExpressions.RegexOptions.Multiline)]
    private static partial System.Text.RegularExpressions.Regex TopLevelPacks();

    internal static string AppendPacks(string yaml, IReadOnlyList<PackEntry> packs)
    {
        var sb = new StringBuilder(yaml);
        if (yaml.Length > 0 && !yaml.EndsWith('\n')) sb.Append('\n');
        sb.Append("packs:\n");
        foreach (var entry in packs) sb.Append(entry.ToYaml());
        return sb.ToString();
    }

    /// <inheritdoc />
    protected override MocklyBuilder Init()
    {
        return base.Init()
            .WithPortBinding(HttpPort, true)
            .WithPortBinding(ApiPort, true)
            .WithCommand("start", "-c", ContainerConfigPath)
            .WithResourceMapping(Encoding.UTF8.GetBytes(DefaultConfigYaml), ContainerConfigPath);
        // The wait strategy is added by Build(), with the options' StartupTimeout.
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
    // Not JsonSerializer: it writes an emoji as a surrogate-pair escape, which YAML rejects.
    private static string YamlStr(string value) => global::Mockly.Driver.Internal.YamlScalar.Quote(value);
}
