using System.Collections.Generic;

namespace Mockly.Driver;

/// <summary>
/// Management API paths for the helpers that address a mock by id: the local
/// config's mock, or with a pack (<c>host/namespace/name</c>) that pack's,
/// sent as <c>?pack=</c>. Every value is URL-encoded; a null or empty value
/// is left out.
/// </summary>
public static class MocklyPaths
{
    /// <summary><c>/api/calls/http/{mockId}[?pack=]</c>.</summary>
    public static string Calls(string mockId, string? pack = null)
        => WithQuery($"/api/calls/http/{Uri.EscapeDataString(mockId)}", ("pack", pack));

    /// <summary><c>/api/calls/http/{mockId}/wait[?pack=]</c>.</summary>
    public static string Wait(string mockId, string? pack = null)
        => WithQuery($"/api/calls/http/{Uri.EscapeDataString(mockId)}/wait", ("pack", pack));

    /// <summary><paramref name="path"/> (<c>/api/logs</c> or <c>/api/logs/count</c>) with <c>?matched_id=</c> and <c>?pack=</c>.</summary>
    public static string Logs(string path, string? matchedId, string? pack = null)
        => WithQuery(path, ("matched_id", matchedId), ("pack", pack));

    private static string WithQuery(string path, params (string Name, string? Value)[] parameters)
    {
        var parts = new List<string>();
        foreach (var (name, value) in parameters)
        {
            if (!string.IsNullOrEmpty(value))
            {
                parts.Add($"{name}={Uri.EscapeDataString(value)}");
            }
        }
        return parts.Count == 0 ? path : $"{path}?{string.Join("&", parts)}";
    }
}
