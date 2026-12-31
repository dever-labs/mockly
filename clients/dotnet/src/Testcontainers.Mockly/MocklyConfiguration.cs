namespace Testcontainers.Mockly;

/// <summary>Holds Mockly-specific configuration merged by <see cref="MocklyBuilder"/>.</summary>
public sealed class MocklyConfiguration : ContainerConfiguration
{
    /// <summary>Initialises a new configuration with an optional inline YAML override.</summary>
    public MocklyConfiguration(string? inlineConfig = null, MocklyServerOptions? options = null,
        IReadOnlyList<string>? packs = null)
    {
        InlineConfig = inlineConfig;
        Options = options;
        Packs = packs;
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
        Packs = (oldValue.Packs, newValue.Packs) switch
        {
            (null, var n) => n,
            (var o, null) => o,
            (var o, var n) => o.Concat(n).ToArray(),
        };
    }

    /// <summary>
    /// Mock pack references added with <see cref="MocklyBuilder.WithPacks"/> (or the options'
    /// <c>Packs</c>), appended to the config as a top-level <c>packs:</c> block.
    /// </summary>
    public IReadOnlyList<string>? Packs { get; }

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
