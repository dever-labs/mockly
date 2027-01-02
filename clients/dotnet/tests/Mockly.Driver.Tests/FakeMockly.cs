using System.Diagnostics;
using System.Runtime.InteropServices;
using Xunit;

namespace Mockly.Driver.Tests;

/// <summary>
/// The fake mockly the start tests run as the binary: clients/fake-mockly, a small Go program
/// shared by every SDK (see its main.go for the files beside it that drive it). It is
/// <c>MOCKLY_FAKE_BINARY</c> if set, else built once per test run with <c>go build</c>. Without
/// Go the tests using it are skipped, except on CI (<c>CI=true</c>), where that is a failure.
/// </summary>
internal static class FakeMockly
{
    private static readonly Lazy<string?> Built = new(Build);

    private static string ExeName => OperatingSystem.IsWindows() ? "mockly.exe" : "mockly";

    /// <summary>
    /// Copies the fake into <paramref name="dir"/> (its control files go beside it) and returns its
    /// path, or null when it cannot be built here (the caller skips).
    /// </summary>
    public static string? CopyInto(string dir)
    {
        var src = Built.Value;
        if (src is null) return null;
        var dst = Path.Join(dir, ExeName);
        // On Unix a hard link, not a copy: while one test thread has the copy open for writing,
        // a mockly another thread forks inherits that fd, and exec'ing the copy then fails with
        // ETXTBSY. Windows has no fork, so a copy is fine there.
        if (OperatingSystem.IsWindows() || !TryLink(src, dst)) File.Copy(src, dst);
        return dst;
    }

    /// <summary>
    /// Deletes a test's directory with the fake in it. On Windows the exe can stay locked for a
    /// moment after the fake has exited (the image is unmapped, or scanned, after the exit is
    /// signalled), so this retries for a while before giving up.
    /// </summary>
    public static void DeleteDir(string dir)
    {
        var deadline = DateTime.UtcNow.AddSeconds(10);
        while (true)
        {
            try
            {
                Directory.Delete(dir, recursive: true);
                return;
            }
            catch (Exception e) when ((e is IOException or UnauthorizedAccessException) && DateTime.UtcNow < deadline)
            {
                Thread.Sleep(100);
            }
        }
    }

    private static bool TryLink(string src, string dst)
    {
        try
        {
            return link(src, dst) == 0;
        }
        catch (Exception e) when (e is DllNotFoundException or EntryPointNotFoundException)
        {
            return false;
        }
    }

    [DllImport("libc", SetLastError = true)]
    private static extern int link(string oldpath, string newpath);

    private static string? Build()
    {
        var env = Environment.GetEnvironmentVariable("MOCKLY_FAKE_BINARY");
        if (!string.IsNullOrEmpty(env)) return env;

        var src = FindSource();
        var outDir = Directory.CreateTempSubdirectory("mockly-dotnet-fake-").FullName;
        AppDomain.CurrentDomain.ProcessExit += (_, _) =>
        {
            try
            {
                Directory.Delete(outDir, recursive: true);
            }
            catch (Exception e) when (e is IOException or UnauthorizedAccessException)
            {
                // Only a temp dir left behind; not worth failing the run over.
                Console.Error.WriteLine($"could not remove the fake mockly build {outDir}: {e.Message}");
            }
        };
        var output = Path.Join(outDir, ExeName);
        var psi = new ProcessStartInfo("go", ["build", "-o", output, "."])
        {
            WorkingDirectory = src,
            RedirectStandardOutput = true,
            RedirectStandardError = true,
        };
        Process proc;
        try
        {
            proc = Process.Start(psi)!;
        }
        catch (System.ComponentModel.Win32Exception)
        {
            // No go on PATH.
            Assert.False(string.Equals(Environment.GetEnvironmentVariable("CI"), "true", StringComparison.OrdinalIgnoreCase),
                "go is not on PATH on CI: the fake mockly (clients/fake-mockly) cannot be built; set up Go or MOCKLY_FAKE_BINARY");
            return null;
        }
        using (proc)
        {
            var stdout = proc.StandardOutput.ReadToEndAsync();
            var stderr = proc.StandardError.ReadToEnd();
            proc.WaitForExit();
            if (proc.ExitCode != 0)
                throw new InvalidOperationException($"go build of {src} failed: {stdout.Result}{stderr}");
        }
        return output;
    }

    private static string FindSource()
    {
        for (var dir = new DirectoryInfo(AppContext.BaseDirectory); dir is not null; dir = dir.Parent)
        {
            var candidate = Path.Join(dir.FullName, "clients", "fake-mockly");
            if (File.Exists(Path.Join(candidate, "main.go"))) return candidate;
        }
        throw new DirectoryNotFoundException($"clients/fake-mockly not found above {AppContext.BaseDirectory}");
    }
}
