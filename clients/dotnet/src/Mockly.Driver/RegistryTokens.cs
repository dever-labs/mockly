using System.Globalization;
using System.Net;
using System.Net.Sockets;
using System.Text;
using System.Text.RegularExpressions;

namespace Mockly.Driver;

/// <summary>
/// The <c>MOCKLY_REGISTRY_TOKEN_&lt;HOST&gt;</c> environment variables mockly reads registry
/// bearer tokens from.
/// </summary>
public static class RegistryTokens
{
    private static readonly Regex Hostname = new(
        @"^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$",
        RegexOptions.CultureInvariant);

    /// <summary>
    /// Returns the environment variable mockly reads <paramref name="host"/>'s token from:
    /// <c>MOCKLY_REGISTRY_TOKEN_</c> followed by the host upper-cased, with <c>.</c> written as
    /// <c>_</c>, <c>-</c> as <c>__</c> and the <c>:</c> before a port as <c>___</c> (a bracketed
    /// IPv6 address becomes <c>_</c> and its 32 hex digits). A trailing dot and leading zeros of
    /// the port are dropped first, as mockly does: <c>localhost:5000</c> is
    /// <c>MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000</c>.
    /// </summary>
    /// <exception cref="ArgumentException">The host is not a <c>host[:port]</c>.</exception>
    public static string EnvVarName(string host)
    {
        var h = host.Trim();
        var invalid = new ArgumentException($"invalid registry host \"{host}\" (want host[:port])", nameof(host));
        string name;
        string? port = null;
        if (h.StartsWith('['))
        {
            var end = h.IndexOf(']');
            if (end < 0) throw invalid;
            var addrText = h[1..end];
            if (!addrText.Contains(':') || addrText.Contains('%')
                || !IPAddress.TryParse(addrText, out var addr) || addr.AddressFamily != AddressFamily.InterNetworkV6)
                throw invalid;
            var sb = new StringBuilder("_");
            foreach (var b in addr.GetAddressBytes()) sb.Append(b.ToString("X2", CultureInfo.InvariantCulture));
            name = sb.ToString();
            var rest = h[(end + 1)..];
            if (rest.Length > 0)
            {
                if (rest[0] != ':') throw invalid;
                port = rest[1..];
            }
        }
        else
        {
            var hostname = h;
            var i = h.LastIndexOf(':');
            if (i >= 0)
            {
                hostname = h[..i];
                port = h[(i + 1)..];
            }
            if (hostname.EndsWith('.')) hostname = hostname[..^1];
            if (hostname.Length > 253 || !Hostname.IsMatch(hostname)) throw invalid;
            name = hostname.ToUpperInvariant().Replace("-", "__").Replace(".", "_");
        }
        var suffix = "";
        if (port != null)
        {
            if (port.Length is < 1 or > 5 || !port.All(char.IsAsciiDigit)) throw invalid;
            var n = int.Parse(port, CultureInfo.InvariantCulture);
            if (n is < 1 or > 65535) throw invalid;
            suffix = "___" + n.ToString(CultureInfo.InvariantCulture);
        }
        return "MOCKLY_REGISTRY_TOKEN_" + name + suffix;
    }

    /// <summary>
    /// Maps registry host to token into environment variables. Errors name the host, never
    /// the token.
    /// </summary>
    public static IReadOnlyDictionary<string, string> ToEnv(IReadOnlyDictionary<string, string>? tokens)
    {
        var env = new Dictionary<string, string>();
        var seen = new Dictionary<string, string>();
        foreach (var (host, token) in tokens ?? new Dictionary<string, string>())
        {
            var name = EnvVarName(host);
            if (seen.TryGetValue(name, out var other))
                throw new ArgumentException($"registry hosts \"{other}\" and \"{host}\" are the same registry", nameof(tokens));
            seen[name] = host;
            env[name] = token;
        }
        return env;
    }
}
