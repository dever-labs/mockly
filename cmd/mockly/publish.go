package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/pack"
)

func publishCmd() *cobra.Command {
	var tag string
	cmd := &cobra.Command{
		Use:   "publish <ref | tarball | source-dir>",
		Short: "Upload a built mock pack to its registry (like docker push)",
		Long: `Upload a pack to the registry named by its reference, in a single PUT.

  mockly publish <ref>                  uploads the tarball "mockly pack -t <ref>"
                                        put in the local build store
  mockly publish <file.tar.gz> -t <ref> uploads that exact tarball (e.g. one
                                        built with "mockly pack -o")
  mockly publish <source-dir> -t <ref>  builds the directory first, then uploads

The tag must be an exact version. The tarball is validated locally (size,
contents, and that it was built for this reference) before anything is sent.
Published versions are immutable: publishing identical bytes again is a no-op,
different bytes for an existing tag fail. Restricted registries need
"mockly auth login <host>" first (or the MOCKLY_REGISTRY_TOKEN_<HOST> env var).

Examples:
  mockly pack ./payments-api -t acme.internal/payments-team/payments-api:2.3.0
  mockly publish acme.internal/payments-team/payments-api:2.3.0

  mockly publish ./payments-api -t acme.internal/payments-team/payments-api:2.3.1`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			ref, tarball, cleanup, err := publishInput(args[0], tag)
			if err != nil {
				return err
			}
			defer cleanup()
			if err := checkTarball(tarball, ref); err != nil {
				return err
			}
			m, created, err := pack.NewClient().PublishFile(commandContext(cmd), ref, tarball)
			if err != nil {
				return err
			}
			if created {
				fmt.Fprintf(out, "Published %s\n", ref)
			} else {
				fmt.Fprintf(out, "%s was already published with identical content — nothing to do\n", ref)
			}
			if m.Tarball != nil {
				fmt.Fprintf(out, "  digest: sha256:%s\n", m.Tarball.SHA256)
				fmt.Fprintf(out, "  size:   %d bytes\n", m.Tarball.SizeBytes)
			}
			fmt.Fprintf(out, "\nUse it from mockly.yaml:\n\npacks:\n  - ref: %s\n", ref)
			return nil
		},
	}
	cmd.Flags().StringVarP(&tag, "tag", "t", "", "Reference to publish as, required when publishing a tarball path or source directory")
	return cmd
}

// looksLikePath reports whether a publish argument that doesn't exist on
// disk was meant as a file or directory rather than a pack reference.
func looksLikePath(arg string) bool {
	return strings.HasPrefix(arg, ".") || strings.HasPrefix(arg, "/") || filepath.IsAbs(arg) ||
		strings.HasSuffix(arg, ".tar.gz") || strings.HasSuffix(arg, ".tgz")
}

// publishInput works out what to upload and as which reference. It returns
// the path of the tarball to send and a cleanup function to call once done
// with it.
func publishInput(arg, tag string) (pack.Reference, string, func(), error) {
	none := func() {}
	fail := func(err error) (pack.Reference, string, func(), error) {
		return pack.Reference{}, "", none, err
	}
	fi, statErr := os.Stat(arg)
	if statErr != nil {
		if looksLikePath(arg) {
			if errors.Is(statErr, fs.ErrNotExist) {
				return fail(fmt.Errorf("%s: no such file or directory", arg))
			}
			return fail(statErr)
		}
		// Not a path: a reference whose build is in the local build store.
		if tag != "" {
			return fail(fmt.Errorf("-t is only used with a tarball path or source directory; %q is not a file or directory", arg))
		}
		ref, err := exactRef(arg)
		if err != nil {
			return fail(err)
		}
		p, err := pack.BuildStorePath(ref)
		if err != nil {
			return fail(err)
		}
		if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
			return fail(fmt.Errorf("no local build of %s — run `mockly pack <source-dir> -t %s` first, or publish a tarball path or source directory with -t", ref, ref))
		} else if err != nil {
			return fail(err)
		}
		return ref, p, none, nil
	}

	if tag == "" {
		return fail(fmt.Errorf("publishing %s needs -t <host/namespace/name:version>", arg))
	}
	ref, err := exactRef(tag)
	if err != nil {
		return fail(err)
	}
	if !fi.IsDir() {
		return ref, arg, none, nil
	}

	// A source directory: build into a temp file (the build store is left
	// alone, so an inline publish doesn't shadow a separate `mockly pack`).
	tmp, err := os.MkdirTemp("", "mockly-publish-*")
	if err != nil {
		return fail(err)
	}
	cleanup := func() { os.RemoveAll(tmp) } //nolint:errcheck,gosec // best-effort
	res, err := pack.Build(arg, ref, pack.BuildOptions{OutputPath: filepath.Join(tmp, pack.TarballName)})
	if err != nil {
		cleanup()
		return fail(err)
	}
	fmt.Printf("Built %s (%d file(s))\n", ref, len(res.Files))
	return ref, res.TarballPath, cleanup, nil
}

// checkTarball validates the tarball at path the way the registry will,
// before any of it is uploaded: its size, that it is a well-formed pack, and
// that it was built as ref.
func checkTarball(path string, ref pack.Reference) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.Size() > pack.MaxTarballBytes {
		return fmt.Errorf("%s is %d bytes, over the %d-byte pack limit", path, fi.Size(), pack.MaxTarballBytes)
	}
	// Streamed: the tarball is never held in memory, here or by the upload.
	archive, err := pack.InspectArchiveFile(path)
	if err != nil {
		return fmt.Errorf("%s is not a valid pack: %w", path, err)
	}
	if archive.Manifest.Name != ref.Repository() || archive.Manifest.Tag != ref.Tag {
		return fmt.Errorf("%s was built as %s:%s, not %s:%s (rebuild with `mockly pack -t %s`)",
			path, archive.Manifest.Name, archive.Manifest.Tag, ref.Repository(), ref.Tag, ref)
	}
	// A published version is immutable: one that consumers can't load would
	// burn its tag. Load it exactly as they will before sending anything.
	if _, err := pack.CheckLoadable(path); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// exactRef parses a whole-pack reference that pins an exact version.
func exactRef(s string) (pack.Reference, error) {
	ref, err := pack.ParseReference(s)
	if err != nil {
		return pack.Reference{}, err
	}
	if ref.MockID != "" {
		return pack.Reference{}, fmt.Errorf("%q must not include a #mock-id fragment", s)
	}
	if !ref.IsExact() {
		return pack.Reference{}, fmt.Errorf("%q must pin an exact version (e.g. %s:1.0.0)", s, ref.RepositoryRef())
	}
	return ref, nil
}
