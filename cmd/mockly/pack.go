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
allow-list) and an entrypoint mock file (mockly.yaml by default). The tag must
be one exact version (1.0.0, 2.3.0-rc.1): that is what gets published, and a
published version can never be replaced.

The build fails if the pack would not load for the people who install it. It
is checked the way their Mockly will load it — from the bundled files alone,
without your environment variables or the rest of your directory — so a body
file missing from include:, a "${VAR}" without a default, a mock on an
undeclared listener or a duplicate mock id is caught here, not after the
version is published. --dry-run runs the same checks. By default the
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
				return usageErrorf(cmd, "-t/--tag is required (e.g. -t host/namespace/name:1.0.0)")
			}
			ref, err := pack.ParseReference(tag)
			if err != nil {
				return asUsageError(cmd, err)
			}
			if ref.MockID != "" {
				return usageErrorf(cmd, "pack reference %q must not include a #mock-id fragment", tag)
			}

			res, err := pack.Build(args[0], ref, pack.BuildOptions{OutputPath: output, DryRun: dryRun})
			if err != nil {
				return err
			}
			for _, w := range res.Warnings {
				fmt.Fprintln(os.Stderr, "warn:", w)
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
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Run the whole build and its checks and print the file list and total size, but keep no tarball")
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
	var force bool
	cmd := &cobra.Command{
		Use:   "new <dir>",
		Short: "Scaffold a new mock pack source directory, or turn an existing config into one",
		Long: `Create a starter pack source directory: a pack.yaml (metadata + include
allow-list) plus an entrypoint mockly.yaml.

With --from-preset, the entrypoint is seeded from a bundled preset and pack.yaml
is pre-filled from the preset's metadata — a one-command migration from a preset
to a pack.

If <dir> already has a mockly.yaml and no pack.yaml, the existing config is
turned into a pack: only pack.yaml is written, next to it, and mockly.yaml is
left exactly as it is. (Not with --from-preset, which has an entrypoint of its
own to write.)

Nothing is overwritten: if the directory already has a pack.yaml — or a
mockly.yaml that this command would have to write — it stops and names them.
Pass --force to replace both files with a fresh scaffold; a symlink with
one of those names is then replaced itself, never written through. If the
command fails, it removes what it created.

Examples:
  mockly new ./payments-api
  mockly new ./keycloak-pack --from-preset keycloak
  mockly new .                 # in a directory with a mockly.yaml: add pack.yaml`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := args[0]
			packPath := filepath.Join(dir, pack.PackFileName)
			entrypointPath := filepath.Join(dir, pack.DefaultEntrypoint)

			// Everything that can be refused is, before anything is created.
			entrypoint := []byte(stubEntrypoint)
			packYAML := scaffoldPackYAML("", "", nil)
			if fromPreset != "" {
				p, err := presets.Find(fromPreset)
				if err != nil {
					return asUsageError(cmd, err)
				}
				data, err := presets.Read(fromPreset)
				if err != nil {
					return err
				}
				entrypoint = data
				packYAML = scaffoldPackYAML(p.Description, "", []string{p.Name})
			}
			packInfo, err := lstatIfExists(packPath)
			if err != nil {
				return err
			}
			entrypointInfo, err := lstatIfExists(entrypointPath)
			if err != nil {
				return err
			}
			// An existing config with no pack.yaml around it yet is wrapped:
			// it becomes the pack's entrypoint as it is. (It has to be a
			// regular file — a directory or a symlink of that name is not a
			// config this command can vouch for.)
			wrap := !force && fromPreset == "" && packInfo == nil &&
				entrypointInfo != nil && entrypointInfo.Mode().IsRegular()
			if !force && !wrap {
				// An existing mockly.yaml is as much somebody's work as an
				// existing pack.yaml.
				var existing []string
				if packInfo != nil {
					existing = append(existing, packPath)
				}
				if entrypointInfo != nil {
					existing = append(existing, entrypointPath)
				}
				if len(existing) > 0 {
					return fmt.Errorf("refusing to overwrite existing file(s): %s (pass --force to replace them, or scaffold into an empty directory)", strings.Join(existing, ", "))
				}
			}

			s := &scaffolder{force: force}
			err = s.mkdirAll(dir)
			if err != nil {
				err = fmt.Errorf("creating %q: %w", dir, err)
			}
			if err == nil {
				if err = s.write(packPath, []byte(packYAML)); err != nil {
					err = fmt.Errorf("writing %s: %w", pack.PackFileName, err)
				}
			}
			if err == nil && !wrap {
				if err = s.write(entrypointPath, entrypoint); err != nil {
					err = fmt.Errorf("writing %s: %w", pack.DefaultEntrypoint, err)
				}
			}
			if err != nil {
				s.undo()
				return err
			}

			if wrap {
				fmt.Printf("Turned the existing %s in %s into a mock pack\n", pack.DefaultEntrypoint, dir)
				fmt.Printf("  %s (new)\n", pack.PackFileName)
				fmt.Printf("  %s (existing, left unchanged)\n", pack.DefaultEntrypoint)
				fmt.Printf("\nNext: list the files %s refers to (body files, certificates, schemas) under include: in %s, then build with\n  mockly pack %s -t <host/namespace/name:tag>\n",
					pack.DefaultEntrypoint, pack.PackFileName, dir)
				return nil
			}
			fmt.Printf("Scaffolded mock pack in %s\n", dir)
			fmt.Printf("  %s\n", pack.PackFileName)
			fmt.Printf("  %s\n", pack.DefaultEntrypoint)
			fmt.Printf("\nNext: edit the files, then build with\n  mockly pack %s -t <host/namespace/name:tag>\n", dir)
			return nil
		},
	}
	cmd.Flags().StringVar(&fromPreset, "from-preset", "", "Seed the entrypoint and metadata from a bundled preset (see 'mockly preset list')")
	cmd.Flags().BoolVar(&force, "force", false, "Replace an existing pack.yaml / mockly.yaml in <dir> with a fresh scaffold")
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
