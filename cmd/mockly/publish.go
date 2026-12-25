package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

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

An argument that reads as a pack reference (namespace/name[:tag], with or
without a host) is taken as one. To publish a file or directory whose path
reads like that, write it as a path: ./payments/api, not payments/api.

The tag must be an exact version. Before anything is sent the tarball is put
through everything the registry will check (size, contents, that it was built
for this reference) and loaded the way a consumer's mockly will load it: a
published version is immutable, so one that can't be used would burn its tag.
Publishing identical bytes again is a no-op; different bytes for an existing
tag fail. Restricted registries need "mockly auth login <host>" first (or the
MOCKLY_REGISTRY_TOKEN_<HOST> env var; "mockly auth status" shows its exact
name).

A registry that is busy (429) or restarting (503) is retried for a while. An
upload is never redirected: a registry that answers with a redirect is an
error naming where it pointed.

Examples:
  mockly pack ./payments-api -t acme.internal/payments-team/payments-api:2.3.0
  mockly publish acme.internal/payments-team/payments-api:2.3.0

  mockly publish ./payments-api -t acme.internal/payments-team/payments-api:2.3.1`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			// Ctrl-C (or a CI job being cancelled) stops the upload and
			// still runs the cleanup below, instead of leaving the build's
			// temporary directory behind.
			ctx, stop := signal.NotifyContext(commandContext(cmd), os.Interrupt, syscall.SIGTERM)
			defer stop()

			ref, tarball, cleanup, err := publishInput(args[0], tag, out)
			var mistake *publishUsageError
			if errors.As(err, &mistake) {
				return asUsageError(cmd, mistake.err)
			}
			if err != nil {
				return err
			}
			defer cleanup()
			if err := checkTarball(tarball, ref); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("interrupted before anything was uploaded: %w", context.Cause(ctx))
			}
			m, created, err := pack.NewClient().PublishFile(ctx, ref, tarball)
			if err != nil {
				if ctx.Err() != nil {
					return fmt.Errorf("interrupted: %s was not published (%w)", ref, err)
				}
				return err
			}
			if created {
				_, _ = fmt.Fprintf(out, "Published %s\n", ref)
			} else {
				_, _ = fmt.Fprintf(out, "%s was already published with identical content — nothing to do\n", ref)
			}
			if m.Tarball != nil {
				_, _ = fmt.Fprintf(out, "  digest: sha256:%s\n", m.Tarball.SHA256)
				_, _ = fmt.Fprintf(out, "  size:   %d bytes\n", m.Tarball.SizeBytes)
			}
			_, _ = fmt.Fprintf(out, "\nUse it from mockly.yaml:\n\npacks:\n  - ref: %s\n", ref)
			return nil
		},
	}
	cmd.Flags().StringVarP(&tag, "tag", "t", "", "Reference to publish as, required when publishing a tarball path or source directory")
	return cmd
}

// looksLikePath reports whether a publish argument is written as a file or
// directory path rather than as a pack reference: it starts with "." or a
// path separator, is absolute, or names a tarball.
func looksLikePath(arg string) bool {
	return strings.HasPrefix(arg, ".") || strings.HasPrefix(arg, "/") || strings.HasPrefix(arg, `\`) || filepath.IsAbs(arg) ||
		strings.HasSuffix(arg, ".tar.gz") || strings.HasSuffix(arg, ".tgz")
}

// publishInput works out what to upload and as which reference. It returns
// the path of the tarball to send and a cleanup function to call once done
// with it.
//
// An argument that parses as a pack reference is a reference, whatever is on
// disk: `mockly publish acme/p:1.0.0` must not start meaning "the directory
// acme/p:1.0.0" (or, with -t, quietly build and publish a directory) because
// one of that name happens to exist where the command is run. A path that
// reads like a reference is written with a leading "./".
func publishInput(arg, tag string, out io.Writer) (pack.Reference, string, func(), error) {
	none := func() {}
	fail := func(err error) (pack.Reference, string, func(), error) {
		return pack.Reference{}, "", none, err
	}
	fi, statErr := os.Stat(arg)
	_, refErr := pack.ParseReference(arg)
	if isRef := refErr == nil && !looksLikePath(arg); isRef || statErr != nil {
		kind := "file"
		if statErr == nil && fi.IsDir() {
			kind = "directory"
		}
		if !isRef {
			if looksLikePath(arg) {
				if errors.Is(statErr, fs.ErrNotExist) {
					return fail(fmt.Errorf("%s: no such file or directory", arg))
				}
				return fail(statErr)
			}
			return fail(refErr)
		}
		// A reference whose build is in the local build store.
		if tag != "" {
			if statErr == nil {
				return fail(fmt.Errorf("%q reads as a pack reference, and there is also a %s of that name here; to publish the %s write it as a path (./%s), or drop -t to publish the reference",
					arg, kind, kind, arg))
			}
			return fail(usageMistake(fmt.Errorf("-t is only used with a tarball path or source directory; %q is not a file or directory", arg)))
		}
		ref, err := exactRef(arg)
		if err != nil {
			return fail(usageMistake(err))
		}
		p, err := pack.BuildStorePath(ref)
		if err != nil {
			return fail(err)
		}
		if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
			hint := ""
			if statErr == nil {
				hint = fmt.Sprintf(" (there is a %s named %q here: to publish that, write it as a path — `mockly publish ./%s -t <ref>`)", kind, arg, arg)
			}
			return fail(fmt.Errorf("no local build of %s — run `mockly pack <source-dir> -t %s` first, or publish a tarball path or source directory with -t%s", ref, ref, hint))
		} else if err != nil {
			return fail(err)
		}
		return ref, p, none, nil
	}

	if tag == "" {
		return fail(usageMistake(fmt.Errorf("publishing %s needs -t <host/namespace/name:version>", arg)))
	}
	ref, err := exactRef(tag)
	if err != nil {
		return fail(usageMistake(err))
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
	_, _ = fmt.Fprintf(out, "Built %s (%d file(s))\n", ref, len(res.Files))
	return ref, res.TarballPath, cleanup, nil
}

// checkTarball validates the tarball at path before any of it is uploaded:
// everything the registry will check (pack.CheckPublishable — its size, that
// it is a well-formed pack, that the manifest and the info inside it both
// name ref, that the metadata the registry would serve fits what clients
// read), and that a consumer will be able to load it (pack.CheckLoadable).
// The tarball is read as a stream, never into memory.
func checkTarball(path string, ref pack.Reference) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.Size() > pack.MaxTarballBytes {
		return fmt.Errorf("%s is %d bytes, over the %d-byte pack limit", path, fi.Size(), pack.MaxTarballBytes)
	}
	if _, err := pack.CheckPublishable(ref, path); err != nil {
		if errors.Is(err, pack.ErrInvalidPack) {
			return fmt.Errorf("%s is not a valid pack to publish as %s: %w", path, ref, err)
		}
		return err
	}
	// A published version is immutable: one that consumers can't load would
	// burn its tag. Load it exactly as they will before sending anything.
	if _, err := pack.CheckLoadable(path); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// publishUsageError marks a mistake in how `mockly publish` was invoked (a
// missing or misplaced -t, a reference that is not an exact version), which
// RunE reports with the command's usage like every other usage error.
type publishUsageError struct{ err error }

func (e *publishUsageError) Error() string { return e.err.Error() }
func (e *publishUsageError) Unwrap() error { return e.err }

func usageMistake(err error) error { return &publishUsageError{err: err} }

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
