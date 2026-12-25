package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	yaml "gopkg.in/yaml.v3"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/presets"
)

func packCmd() *cobra.Command {
	var tag, output string
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "pack <source-dir>",
		Short: "Build a mock pack tarball from a source directory (build only, no upload)",
		Long: `Bundle a local pack source directory into a pack.tar.gz artifact, tagged with
its full reference — like "docker build -t". This is build-only: no network, no
upload (use "mockly publish" for that).

The source directory must contain a pack.yaml (metadata + an explicit include
allow-list) and an entrypoint mock file (mockly.yaml by default). By default the
tarball is written to the local build store keyed by its reference
(~/.cache/mockly/builds/<host>/<namespace>/<name>/<tag>/pack.tar.gz); pass
-o to write it somewhere else instead.

Examples:
  mockly pack ./payments-api -t acme.internal/payments-team/payments-api:2.3.0
  mockly pack ./payments-api -t payments-team/payments-api:2.3.0 --dry-run
  mockly pack ./payments-api -t payments-team/payments-api:2.3.0 -o /tmp/pack.tar.gz`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if tag == "" {
				return fmt.Errorf("-t/--tag is required (e.g. -t host/namespace/name:1.0.0)")
			}
			ref, err := pack.ParseReference(tag)
			if err != nil {
				return err
			}
			if ref.MockID != "" {
				return fmt.Errorf("pack reference %q must not include a #mock-id fragment", tag)
			}

			res, err := pack.Build(args[0], ref, pack.BuildOptions{OutputPath: output, DryRun: dryRun})
			if err != nil {
				return err
			}

			if dryRun {
				fmt.Printf("Pack %s (dry run) — %d file(s), %d bytes:\n", ref, len(res.Files), res.TotalBytes)
				for _, f := range res.Files {
					fmt.Printf("  %s\n", f)
				}
				return nil
			}
			fmt.Printf("Built %s\n", ref)
			fmt.Printf("  tarball: %s\n", res.TarballPath)
			fmt.Printf("  digest:  sha256:%s\n", res.Tarball.SHA256)
			fmt.Printf("  size:    %d bytes\n", res.Tarball.SizeBytes)
			return nil
		},
	}
	cmd.Flags().StringVarP(&tag, "tag", "t", "", "Pack reference to tag the build: [host/]namespace/name:tag")
	cmd.Flags().StringVarP(&output, "output", "o", "", "Write the tarball to this path instead of the local build store")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print the resolved file list and total size without writing a tarball")
	return cmd
}

const stubEntrypoint = `# mockly.yaml — the entrypoint mock definition for this pack.
# This is an ordinary Mockly config; everything "mockly start" understands works
# here. Replace the example below with your own mocks.
mockly:
  ui:
    port: 9090
  api:
    port: 9091
protocols:
  http:
    enabled: true
    port: 8080
    mocks:
      - id: example
        request:
          method: GET
          path: /hello
        response:
          status: 200
          body: "hello from your new mock pack"
`

func newCmd() *cobra.Command {
	var fromPreset string
	cmd := &cobra.Command{
		Use:   "new <dir>",
		Short: "Scaffold a new mock pack source directory",
		Long: `Create a starter pack source directory: a pack.yaml (metadata + include
allow-list) plus an entrypoint mockly.yaml.

With --from-preset, the entrypoint is seeded from a bundled preset and pack.yaml
is pre-filled from the preset's metadata — a one-command migration from a preset
to a pack.

Examples:
  mockly new ./payments-api
  mockly new ./keycloak-pack --from-preset keycloak`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := args[0]
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("creating %q: %w", dir, err)
			}
			packPath := filepath.Join(dir, pack.PackFileName)
			if _, err := os.Stat(packPath); err == nil {
				return fmt.Errorf("%s already exists in %q — refusing to overwrite", pack.PackFileName, dir)
			}

			entrypoint := []byte(stubEntrypoint)
			packYAML := scaffoldPackYAML("", "", nil)
			if fromPreset != "" {
				p, err := presets.Find(fromPreset)
				if err != nil {
					return err
				}
				data, err := presets.Read(fromPreset)
				if err != nil {
					return err
				}
				entrypoint = data
				packYAML = scaffoldPackYAML(p.Description, "", []string{p.Name})
			}

			if err := os.WriteFile(packPath, []byte(packYAML), 0o644); err != nil {
				return fmt.Errorf("writing %s: %w", pack.PackFileName, err)
			}
			entrypointPath := filepath.Join(dir, pack.DefaultEntrypoint)
			if err := os.WriteFile(entrypointPath, entrypoint, 0o644); err != nil {
				return fmt.Errorf("writing %s: %w", pack.DefaultEntrypoint, err)
			}

			fmt.Printf("Scaffolded mock pack in %s\n", dir)
			fmt.Printf("  %s\n", pack.PackFileName)
			fmt.Printf("  %s\n", pack.DefaultEntrypoint)
			fmt.Printf("\nNext: edit the files, then build with\n  mockly pack %s -t <host/namespace/name:tag>\n", dir)
			return nil
		},
	}
	cmd.Flags().StringVar(&fromPreset, "from-preset", "", "Seed the entrypoint and metadata from a bundled preset (see 'mockly preset list')")
	return cmd
}

// yamlScalar renders s as a single-line YAML string, quoted whenever a plain
// scalar would not read back as the same string ("TODO: describe me" is a
// mapping, "1.0" a number, "yes" a bool). Free text — the placeholder, or a
// preset's description — must never make the scaffolded pack.yaml unparseable.
func yamlScalar(s string) string {
	n := yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s}
	if out, err := yaml.Marshal(&n); err == nil && !strings.Contains(strings.TrimSpace(string(out)), "\n") {
		return strings.TrimSpace(string(out))
	}
	// Multi-line or unencodable: a double-quoted scalar takes anything.
	return strconv.Quote(s)
}

// scaffoldPackYAML renders a pack.yaml with the given metadata, leaving helpful
// placeholders/comments where fields are empty.
func scaffoldPackYAML(description, license string, tags []string) string {
	if description == "" {
		description = "TODO: one-line description of this mock pack"
	}
	if license == "" {
		license = "MIT"
	}
	out := "# pack.yaml — mock pack metadata and the explicit file allow-list.\n"
	out += fmt.Sprintf("description: %s\n", yamlScalar(description))
	out += fmt.Sprintf("license: %s\n", yamlScalar(license))
	if len(tags) > 0 {
		out += "tags:\n"
		for _, t := range tags {
			out += fmt.Sprintf("  - %s\n", yamlScalar(t))
		}
	} else {
		out += "tags: []\n"
	}
	out += "\n# entrypoint: mockly.yaml   # optional, this is the default\n"
	out += "\n# Only the entrypoint plus files listed here are packed (allow-list, not\n"
	out += "# ignore-list) — stray local files never leak into a published pack.\n"
	out += "include: []\n"
	return out
}
