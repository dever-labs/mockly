package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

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

The tag must be an exact version. Published versions are immutable: publishing
identical bytes again is a no-op, different bytes for an existing tag fail.
Restricted registries need "mockly auth login <host>" first (or the
MOCKLY_REGISTRY_TOKEN_<HOST> env var).

Examples:
  mockly pack ./payments-api -t acme.internal/payments-team/payments-api:2.3.0
  mockly publish acme.internal/payments-team/payments-api:2.3.0

  mockly publish ./payments-api -t acme.internal/payments-team/payments-api:2.3.1`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, tarball, err := publishInput(args[0], tag)
			if err != nil {
				return err
			}
			m, created, err := pack.NewClient().Publish(cmd.Context(), ref, tarball)
			if err != nil {
				return err
			}
			if created {
				fmt.Printf("Published %s\n", ref)
			} else {
				fmt.Printf("%s was already published with identical content — nothing to do\n", ref)
			}
			if m.Tarball != nil {
				fmt.Printf("  digest: sha256:%s\n", m.Tarball.SHA256)
				fmt.Printf("  size:   %d bytes\n", m.Tarball.SizeBytes)
			}
			fmt.Printf("\nUse it from mockly.yaml:\n\npacks:\n  - ref: %s\n", ref)
			return nil
		},
	}
	cmd.Flags().StringVarP(&tag, "tag", "t", "", "Reference to publish as, required when publishing a tarball path or source directory")
	return cmd
}

// publishInput works out what to upload and as which reference.
func publishInput(arg, tag string) (pack.Reference, []byte, error) {
	fi, statErr := os.Stat(arg)
	if statErr != nil {
		// Not a path: a reference whose build is in the local build store.
		if tag != "" {
			return pack.Reference{}, nil, fmt.Errorf("-t is only used with a tarball path or source directory; %q is not a file or directory", arg)
		}
		ref, err := exactRef(arg)
		if err != nil {
			return pack.Reference{}, nil, err
		}
		p, err := pack.BuildStorePath(ref)
		if err != nil {
			return pack.Reference{}, nil, err
		}
		data, err := os.ReadFile(p) //nolint:gosec // build store path derived from a validated ref
		if errors.Is(err, os.ErrNotExist) {
			return pack.Reference{}, nil, fmt.Errorf("no local build of %s — run `mockly pack <source-dir> -t %s` first, or publish a tarball path or source directory with -t", ref, ref)
		}
		return ref, data, err
	}

	if tag == "" {
		return pack.Reference{}, nil, fmt.Errorf("publishing %s needs -t <host/namespace/name:version>", arg)
	}
	ref, err := exactRef(tag)
	if err != nil {
		return pack.Reference{}, nil, err
	}

	if !fi.IsDir() {
		data, err := os.ReadFile(arg) //nolint:gosec // the user named this file
		return ref, data, err
	}

	// A source directory: build into a temp file (the build store is left
	// alone, so an inline publish doesn't shadow a separate `mockly pack`).
	tmp, err := os.MkdirTemp("", "mockly-publish-*")
	if err != nil {
		return pack.Reference{}, nil, err
	}
	defer os.RemoveAll(tmp) //nolint:errcheck
	res, err := pack.Build(arg, ref, pack.BuildOptions{OutputPath: filepath.Join(tmp, pack.TarballName)})
	if err != nil {
		return pack.Reference{}, nil, err
	}
	fmt.Printf("Built %s (%d file(s))\n", ref, len(res.Files))
	data, err := os.ReadFile(res.TarballPath)
	return ref, data, err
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
