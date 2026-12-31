using System.Text;
using System.Text.Encodings.Web;
using System.Text.Json;
using System.Text.RegularExpressions;

namespace Mockly.Driver;

/// <summary>The capabilities a pack can be granted with <see cref="PackEntry.Allow"/>.</summary>
public static class PackCapabilities
{
    /// <summary>Lets the pack's webhooks fire, to public addresses only.</summary>
    public const string Webhooks = "webhooks";

    /// <summary>Lets the pack send its SNMP traps, to public addresses only.</summary>
    public const string SnmpTraps = "snmp-traps";

    /// <summary>
    /// Lets allowed webhooks and SNMP traps also reach this machine, loopback, link-local and private
    /// addresses. Only valid together with <see cref="Webhooks"/> or <see cref="SnmpTraps"/>.
    /// </summary>
    public const string LocalNetwork = "local-network";

    /// <summary>Keeps protocol-wide faults in the pack's scenarios.</summary>
    public const string GlobalFaults = "global-faults";

    internal static readonly string[] All = [Webhooks, LocalNetwork, GlobalFaults, SnmpTraps];
}

/// <summary>
/// One <c>packs:</c> entry: a pack reference plus its remaps (<see cref="PortOffset"/>,
/// <see cref="PathPrefix"/>) and the capabilities it is granted (<see cref="Allow"/>).
/// A plain reference in <see cref="MocklyServerOptions.Packs"/> is an entry with only <see cref="Ref"/>.
/// </summary>
/// <param name="Ref">The pack reference, <c>[host/]namespace/name[:tag]</c>.</param>
public sealed record PackEntry(string Ref)
{
    /// <summary>
    /// The registry a pack reference without a host resolves against, unless
    /// <c>MOCKLY_DEFAULT_REGISTRY_HOST</c> says otherwise.
    /// </summary>
    public const string DefaultRegistryHost = "mockly-packs.dever.dk";

    private static readonly Regex PrefixSegment = new(@"\A[A-Za-z0-9._~-]+\z", RegexOptions.CultureInvariant);
    private static readonly Regex PackSegment = new(@"\A[a-z0-9]+(?:[._-][a-z0-9]+)*\z", RegexOptions.CultureInvariant);
    private static readonly JsonSerializerOptions Quote = new() { Encoder = JavaScriptEncoder.UnsafeRelaxedJsonEscaping };

    /// <summary>Added to every port the pack binds (0–65534).</summary>
    public int PortOffset { get; init; }

    /// <summary>Confines the paths the pack serves to this prefix, such as <c>/orders</c> or <c>/api/v2</c>.</summary>
    public string? PathPrefix { get; init; }

    /// <summary>The capabilities the pack is granted (see <see cref="PackCapabilities"/>).</summary>
    public IReadOnlyList<string>? Allow { get; init; }

    /// <summary>Throws for what mockly would refuse in this entry, with mockly's own rules.</summary>
    /// <exception cref="ArgumentException">
    /// An empty ref, a port offset outside 0–65534, a malformed path prefix, an unknown capability,
    /// or <c>local-network</c> without <c>webhooks</c> or <c>snmp-traps</c>.
    /// </exception>
    public void Validate()
    {
        if (string.IsNullOrWhiteSpace(Ref))
            throw new ArgumentException("pack entry: ref must not be empty");
        if (PortOffset is < 0 or > 65534)
            throw new ArgumentException(
                $"pack {Ref}: port_offset {PortOffset} is out of range: it is added to every port the pack binds, so it must be between 0 and 65534");
        if (!string.IsNullOrEmpty(PathPrefix) && !IsPathPrefix(PathPrefix))
            throw new ArgumentException(
                $"pack {Ref}: path_prefix \"{PathPrefix}\": it must be one or more literal path segments such as \"/payments\" or \"/api/v2\" (letters, digits, \"-\", \"_\", \".\" and \"~\" only)");
        var allow = Allow ?? [];
        foreach (var a in allow)
        {
            if (!PackCapabilities.All.Contains(a))
                throw new ArgumentException(
                    $"pack {Ref}: allow: unknown capability \"{a}\" (known: {string.Join(", ", PackCapabilities.All)})");
        }
        if (allow.Contains(PackCapabilities.LocalNetwork) && !allow.Contains(PackCapabilities.Webhooks)
            && !allow.Contains(PackCapabilities.SnmpTraps))
            throw new ArgumentException(
                $"pack {Ref}: allow: \"local-network\" only widens what the pack's webhooks and SNMP traps may reach, so it needs \"webhooks\" or \"snmp-traps\" as well");
    }

    private static bool IsPathPrefix(string prefix)
    {
        if (!prefix.StartsWith('/') || prefix.EndsWith('/')) return false;
        return prefix[1..].Split('/').All(seg => seg is not ("." or "..") && PrefixSegment.IsMatch(seg));
    }

    /// <summary>
    /// This entry as an item of a <c>packs:</c> list (<c>  - ref: ...</c>, then the fields that are set),
    /// every string quoted, ending in a newline.
    /// </summary>
    public string ToYaml()
    {
        var sb = new StringBuilder();
        sb.Append("  - ref: ").Append(Q(Ref)).Append('\n');
        if (!string.IsNullOrEmpty(PathPrefix)) sb.Append("    path_prefix: ").Append(Q(PathPrefix)).Append('\n');
        if (PortOffset != 0) sb.Append("    port_offset: ").Append(PortOffset).Append('\n');
        if (Allow is { Count: > 0 }) sb.Append("    allow: [").Append(string.Join(", ", Allow.Select(Q))).Append("]\n");
        return sb.ToString();
    }

    // A JSON string is a valid YAML double-quoted scalar.
    private static string Q(string s) => JsonSerializer.Serialize(s, Quote);

    /// <summary>
    /// Returns the <c>host/namespace/name</c> id of a pack reference — what the <c>pack</c> argument of
    /// the call, scenario and state helpers (<c>?pack=</c>) takes — read as mockly reads it: a first
    /// segment is the registry host only if it contains a <c>.</c> or <c>:</c> or is <c>localhost</c>;
    /// otherwise <paramref name="defaultHost"/>, else <c>MOCKLY_DEFAULT_REGISTRY_HOST</c>, else
    /// <see cref="DefaultRegistryHost"/>. The tag is dropped: <c>acme/api:^1.0.0</c> is
    /// <c>mockly-packs.dever.dk/acme/api</c>.
    /// </summary>
    /// <exception cref="ArgumentException">The reference is not <c>[host/]namespace/name[:tag]</c>.</exception>
    public static string PackId(string reference, string? defaultHost = null)
    {
        ArgumentNullException.ThrowIfNull(reference);
        defaultHost ??= Environment.GetEnvironmentVariable("MOCKLY_DEFAULT_REGISTRY_HOST")?.Trim() is { Length: > 0 } env
            ? env
            : DefaultRegistryHost;
        var raw = reference.Trim();
        var hash = raw.IndexOf('#');
        if (hash >= 0) raw = raw[..hash];
        var segs = raw.Split('/').ToList();
        var host = defaultHost;
        if (segs[0].Contains('.') || segs[0].Contains(':') || segs[0] == "localhost")
        {
            host = segs[0];
            segs.RemoveAt(0);
        }
        if (segs.Count != 2)
            throw new ArgumentException($"pack reference \"{reference}\" must be [host/]namespace/name[:tag]", nameof(reference));
        var (ns, name) = (segs[0], segs[1]);
        var colon = name.LastIndexOf(':');
        if (colon >= 0)
        {
            if (colon == name.Length - 1)
                throw new ArgumentException($"pack reference \"{reference}\" has an empty tag", nameof(reference));
            name = name[..colon];
        }
        foreach (var seg in new[] { ns, name })
        {
            if (seg.Length > 128 || !PackSegment.IsMatch(seg))
                throw new ArgumentException($"pack reference \"{reference}\": invalid namespace or name \"{seg}\"", nameof(reference));
        }
        return $"{host}/{ns}/{name}";
    }
}
