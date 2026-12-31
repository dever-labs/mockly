namespace Testcontainers.Mockly;

/// <summary>Holds Mockly-specific configuration merged by <see cref="MocklyBuilder"/>.</summary>
public sealed class MocklyConfiguration : ContainerConfiguration
{
    /// <summary>Initialises a new configuration with an optional inline YAML override.</summary>
    public MocklyConfiguration(string? inlineConfig = null, MocklyServerOptions? options = null,
        IReadOnlyList<string>? packs = null, IReadOnlyList<PackEntry>? packEntries = null)
    {
        InlineConfig = inlineConfig;
        Options = options;
        if (packs is not null || packEntries is not null)
            PackEntries = (packs ?? []).Select(r => new PackEntry(r)).Concat(packEntries ?? []).ToArray();
    }

    /// <inheritdoc />
    public MocklyConfiguration(IResourceConfiguration<CreateContainerParameters> resourceConfiguration)
        : base(resourceConfiguration)
    {
    }

    /// <inheritdoc />
    public MocklyConfiguration(IContainerConfiguration resourceConfiguration)
        : base(resourceConfiguration)
    {
    }

    /// <inheritdoc />
    public MocklyConfiguration(MocklyConfiguration resourceConfiguration)
        : this(new MocklyConfiguration(), resourceConfiguration)
    {
    }

    /// <inheritdoc />
    public MocklyConfiguration(MocklyConfiguration oldValue, MocklyConfiguration newValue)
        : base(oldValue, newValue)
    {
        InlineConfig = BuildConfiguration.Combine(oldValue.InlineConfig, newValue.InlineConfig);
        Options = BuildConfiguration.Combine(oldValue.Options, newValue.Options);
        PackEntries = (oldValue.PackEntries, newValue.PackEntries) switch
        {
            (null, var n) => n,
            (var o, null) => o,
            (var o, var n) => o.Concat(n).ToArray(),
        };
    }

    /// <summary>
    /// The references of the mock packs added with <see cref="MocklyBuilder.WithPacks"/> and
    /// <see cref="MocklyBuilder.WithPackEntries"/> (or the options' <c>Packs</c> and <c>PackEntries</c>).
    /// </summary>
    public IReadOnlyList<string>? Packs => PackEntries?.Select(p => p.Ref).ToArray();

    /// <summary>
    /// The mock packs added with <see cref="MocklyBuilder.WithPacks"/> and
    /// <see cref="MocklyBuilder.WithPackEntries"/>, in that order, appended to the config as a
    /// top-level <c>packs:</c> block.
    /// </summary>
    public IReadOnlyList<PackEntry>? PackEntries { get; }

    /// <summary>
    /// The raw YAML string set via <see cref="MocklyBuilder.WithInlineConfig"/>,
    /// or <see langword="null"/> when using the default configuration.
    /// </summary>
    public string? InlineConfig { get; }

    /// <summary>
    /// The structured options set via <see cref="MocklyBuilder.WithOptions"/>,
    /// or <see langword="null"/> when using the default configuration.
    /// </summary>
    public MocklyServerOptions? Options { get; }
}
