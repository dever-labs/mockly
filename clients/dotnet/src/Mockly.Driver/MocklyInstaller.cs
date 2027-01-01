using System.Net;
using System.Runtime.InteropServices;
using Mockly.Driver.Models;

namespace Mockly.Driver;

public static class MocklyInstaller
{
    public const string DefaultVersion = "v0.18.0"; // x-release-please-version

    public static string? GetBinaryPath(string? binDir = null)
        => GetBinaryPath(binDir, null);

    internal static string? GetBinaryPath(string? binDir, IReadOnlyDictionary<string, string>? env)
    {
        // 1. Explicit override via env var.
        var envPath = GetEnv("MOCKLY_BINARY_PATH", env);
        if (!string.IsNullOrEmpty(envPath) && File.Exists(envPath))
            return envPath;

        var exeName = BinaryName();

        // 2. Binary bundled inside the NuGet package and copied to output by MSBuild targets.
        var bundled = Path.Join(AppContext.BaseDirectory, exeName);
        if (File.Exists(bundled))
            return bundled;

        // 3. Explicit binDir or conventional <AppBase>/bin (downloaded on a previous run).
        var dirs = new List<string?> { binDir, Path.Join(AppContext.BaseDirectory, "bin") };
        foreach (var dir in dirs)
        {
            if (dir == null) continue;
            var candidate = Path.Join(dir, exeName);
            if (File.Exists(candidate)) return candidate;
        }
        return null;
    }

    public static Task<string> InstallAsync(InstallOptions? opts = null)
        => InstallAsync(opts, null);

    internal static async Task<string> InstallAsync(InstallOptions? opts, IReadOnlyDictionary<string, string>? env)
    {
        opts ??= new InstallOptions();

        var envPath = GetEnv("MOCKLY_BINARY_PATH", env);
        if (!string.IsNullOrEmpty(envPath) && File.Exists(envPath))
            return envPath;

        var existing = GetBinaryPath(opts.BinDir, env);
        if (existing != null && !opts.Force)
            return existing;

        if (!string.IsNullOrEmpty(GetEnv("MOCKLY_NO_INSTALL", env)))
            throw new InvalidOperationException(
                "MOCKLY_NO_INSTALL is set; refusing to download Mockly binary.");

        var version = opts.Version
            ?? GetEnv("MOCKLY_VERSION", env)
            ?? DefaultVersion;

        var baseUrl = opts.BaseUrl
            ?? GetEnv("MOCKLY_DOWNLOAD_BASE_URL", env)
            ?? "https://github.com/dever-labs/mockly/releases/download";

        var allowInsecure = GetEnv(AllowInsecureEnv, env) == "1";
        RequireSecure(new Uri(baseUrl), allowInsecure);

        var asset = GetAssetName();
        var releaseUrl = $"{baseUrl.TrimEnd('/')}/{version}";

        var binDir = opts.BinDir ?? Path.Join(AppContext.BaseDirectory, "bin");
        Directory.CreateDirectory(binDir);

        var dest = Path.Join(binDir, BinaryName());
        await DownloadVerifiedAsync(releaseUrl, asset, dest, allowInsecure);
        return dest;
    }

    /// <summary>The name goreleaser gives every release's checksum file (.goreleaser.yaml <c>checksum</c>).</summary>
    internal const string ChecksumsFile = "checksums.txt";

    /// <summary>
    /// Downloads <paramref name="asset"/> to a temporary file beside <paramref name="dest"/>, checks
    /// its sha256 against the release's checksums.txt, and only then moves it into place: a
    /// truncated or tampered download is never left where <see cref="GetBinaryPath(string?)"/> would find it.
    /// </summary>
    private static async Task DownloadVerifiedAsync(string releaseUrl, string asset, string dest, bool allowInsecure)
    {
        // Redirects are followed by GetAsync, which checks each hop's scheme.
        using var client = new HttpClient(new HttpClientHandler { AllowAutoRedirect = false });
        client.DefaultRequestHeaders.Add("User-Agent", $"Mockly.Driver/{DefaultVersion.TrimStart('v')}");

        var checksumsUrl = $"{releaseUrl}/{ChecksumsFile}";
        string checksums;
        using (var response = await GetAsync(client, checksumsUrl, ChecksumsFile, allowInsecure))
            checksums = await response.Content.ReadAsStringAsync();
        var expected = ExpectedChecksum(checksums, asset)
            ?? throw new InvalidOperationException($"{ChecksumsFile} at {releaseUrl} has no entry for {asset}");

        var url = $"{releaseUrl}/{asset}";
        var tmp = Path.Join(Path.GetDirectoryName(Path.GetFullPath(dest))!, $".mockly-download-{Guid.NewGuid():N}.tmp");
        try
        {
            string actual;
            using (var response = await GetAsync(client, url, "Mockly binary", allowInsecure))
            await using (var fs = new FileStream(tmp, FileMode.CreateNew, FileAccess.Write, FileShare.None))
            {
                using var sha = System.Security.Cryptography.IncrementalHash.CreateHash(
                    System.Security.Cryptography.HashAlgorithmName.SHA256);
                await using var body = await response.Content.ReadAsStreamAsync();
                var buffer = new byte[81920];
                int n;
                while ((n = await body.ReadAsync(buffer)) > 0)
                {
                    sha.AppendData(buffer, 0, n);
                    await fs.WriteAsync(buffer.AsMemory(0, n));
                }
                actual = Convert.ToHexString(sha.GetHashAndReset()).ToLowerInvariant();
            }
            if (!string.Equals(actual, expected, StringComparison.OrdinalIgnoreCase))
                throw new InvalidOperationException(
                    $"Checksum mismatch for {url}: expected sha256 {expected}, got {actual} (truncated or corrupt download?)");
            if (!OperatingSystem.IsWindows())
                File.SetUnixFileMode(tmp, UnixFileMode.UserRead | UnixFileMode.UserWrite | UnixFileMode.UserExecute
                    | UnixFileMode.GroupRead | UnixFileMode.GroupExecute | UnixFileMode.OtherRead | UnixFileMode.OtherExecute);
            File.Move(tmp, dest, overwrite: true);
        }
        finally
        {
            if (File.Exists(tmp)) File.Delete(tmp);
        }
    }

    /// <summary>Set to <c>1</c> to download over plain http (a mirror without TLS).</summary>
    internal const string AllowInsecureEnv = "MOCKLY_ALLOW_INSECURE_DOWNLOAD";

    private const int MaxRedirects = 10;

    /// <summary>
    /// Refuses a URL that isn't https unless <c>MOCKLY_ALLOW_INSECURE_DOWNLOAD=1</c>: checksums.txt
    /// comes from the same origin as the binary, so over http it proves nothing.
    /// </summary>
    internal static void RequireSecure(Uri url, bool allowInsecure)
    {
        if (url.Scheme != Uri.UriSchemeHttps && !allowInsecure)
            throw new InvalidOperationException(
                $"Refusing to download Mockly from {url}: not https. Use an https mirror, or set {AllowInsecureEnv}=1 " +
                "to allow it (checksums.txt then comes over the same insecure connection).");
    }

    /// <summary>GETs <paramref name="url"/>, following redirects itself so that an https→http hop is refused too.</summary>
    private static async Task<HttpResponseMessage> GetAsync(HttpClient client, string url, string what, bool allowInsecure)
    {
        var uri = new Uri(url);
        for (var hop = 0; ; hop++)
        {
            RequireSecure(uri, allowInsecure);
            var response = await client.GetAsync(uri, HttpCompletionOption.ResponseHeadersRead);
            var status = (int)response.StatusCode;
            if (status is >= 300 and < 400 && response.Headers.Location is { } location)
            {
                response.Dispose();
                if (hop == MaxRedirects)
                    throw new HttpRequestException($"Too many redirects downloading {what} from {url}");
                uri = location.IsAbsoluteUri ? location : new Uri(uri, location);
                continue;
            }
            if (!response.IsSuccessStatusCode)
            {
                response.Dispose();
                var hint = status == 404
                    ? $" (a MOCKLY_DOWNLOAD_BASE_URL mirror must serve {ChecksumsFile} alongside the binaries)"
                    : "";
                throw new HttpRequestException($"Failed to download {what} from {uri}: HTTP {status}{hint}", null, (HttpStatusCode)status);
            }
            return response;
        }
    }

    /// <summary>
    /// The sha256 a goreleaser checksums.txt (<c>&lt;hex&gt;  &lt;name&gt;</c> per line) lists for
    /// <paramref name="asset"/>, or null when it lists none.
    /// </summary>
    internal static string? ExpectedChecksum(string checksums, string asset)
    {
        foreach (var line in checksums.Split('\n'))
        {
            var parts = line.Split((char[]?)null, StringSplitOptions.RemoveEmptyEntries);
            if (parts.Length == 2 && parts[1].TrimStart('*') == asset) return parts[0];
        }
        return null;
    }

    private static string GetAssetName()
    {
        var os = RuntimeInformation.IsOSPlatform(OSPlatform.Windows) ? OSPlatform.Windows
                : RuntimeInformation.IsOSPlatform(OSPlatform.OSX) ? OSPlatform.OSX
                : OSPlatform.Linux;
        return GetAssetName(os, RuntimeInformation.OSArchitecture);
    }

    /// <summary>
    /// The release asset for an OS and architecture, named as .goreleaser.yaml's
    /// <c>mockly-{{ .Os }}-{{ .Arch }}</c> binary archives are (with <c>.exe</c> on Windows).
    /// There is no windows/arm64 build, so Windows always gets the amd64 binary, which
    /// Windows on Arm runs under emulation.
    /// </summary>
    internal static string GetAssetName(OSPlatform platform, Architecture architecture)
    {
        if (platform == OSPlatform.Windows) return "mockly-windows-amd64.exe";
        var os = platform == OSPlatform.OSX ? "darwin" : "linux";
        var arch = architecture switch
        {
            Architecture.X64 => "amd64",
            Architecture.Arm64 => "arm64",
            _ => throw new PlatformNotSupportedException($"Unsupported architecture: {architecture}")
        };
        return $"mockly-{os}-{arch}";
    }

    private static string BinaryName()
        => RuntimeInformation.IsOSPlatform(OSPlatform.Windows) ? "mockly.exe" : "mockly";

    private static string? GetEnv(string key, IReadOnlyDictionary<string, string>? env)
        => env != null
            ? (env.TryGetValue(key, out var v) ? v : null)
            : Environment.GetEnvironmentVariable(key);
}

public record InstallOptions(
    string? Version = null,
    string? BaseUrl = null,
    string? BinDir = null,
    bool Force = false);
