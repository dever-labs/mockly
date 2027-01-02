package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/pack"
)

func cacheCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cache",
		Short: "Manage the local pack cache",
	}
	cmd.AddCommand(cacheListCmd(), cacheVerifyCmd(), cacheCleanCmd())
	return cmd
}

// cacheListEntry is one line of `mockly cache list --json`.
type cacheListEntry struct {
	Pack      string `json:"pack,omitempty"`
	Version   string `json:"version,omitempty"`
	Integrity string `json:"integrity"`
	Size      int64  `json:"size_bytes"`
	Path      string `json:"path"`
	Usable    bool   `json:"usable"`
}

func cacheListCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the downloaded packs in the local cache",
		Long: `List every pack in the local download cache: its name and version, the
digest of its tarball (the integrity mockly.lock pins) and its size on disk.

The cache is keyed by digest alone and shared by every project and registry
on the machine, so a pack is listed by namespace/name, without a host. An
entry that can't be used (damaged, or written by an earlier version) is
listed as unusable; it is downloaded again when needed, and
"mockly cache verify --remove" removes it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			entries, err := pack.ListCached()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				list := make([]cacheListEntry, 0, len(entries))
				for _, e := range entries {
					list = append(list, cacheListEntry{Pack: e.Name(), Version: e.Tag(), Integrity: e.Integrity, Size: e.Size, Path: e.Dir, Usable: e.Pack != nil})
				}
				return writeJSON(out, list)
			}
			if len(entries) == 0 {
				_, _ = fmt.Fprintln(out, "The pack cache is empty.")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "PACK\tVERSION\tDIGEST\tSIZE")
			var total int64
			for _, e := range entries {
				name, tag := termSafe(e.Name()), termSafe(e.Tag())
				if e.Pack == nil {
					name, tag = "(unusable entry)", "-"
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", name, tag, e.Integrity, humanSize(e.Size))
				total += e.Size
			}
			_ = tw.Flush()
			_, _ = fmt.Fprintf(out, "\n%d pack(s), %s\n", len(entries), humanSize(total))
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the entries as JSON")
	return cmd
}

func cacheVerifyCmd() *cobra.Command {
	var remove bool
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Re-hash every cached pack and report (or remove) corrupt ones",
		Long: `Check every pack in the local download cache the way
"mockly start --frozen-lockfile" checks the packs it uses: the kept
pack.tar.gz must still have the digest the entry is stored under, and the
extracted files must be exactly its content.

Corrupt entries are reported and the command exits non-zero. With --remove
they are deleted instead, and the command succeeds; each is downloaded again,
and verified against mockly.lock, the next time it is needed.

A plain "mockly start" (not "mockly start --frozen-lockfile") trusts a cached
pack once it is stored, so an edited cache entry is served as it is: this is
how to find one.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			entries, err := pack.ListCached()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			bad := 0
			for _, e := range entries {
				label := e.Integrity
				var problem error
				if e.Pack == nil {
					problem = errors.New("not a usable cache entry (damaged, or written by an earlier version)")
				} else {
					label = termSafe(e.Name()+":"+e.Tag()) + " (" + e.Integrity + ")"
					problem = e.Pack.Verify()
				}
				if problem == nil {
					continue
				}
				bad++
				if !remove {
					_, _ = fmt.Fprintf(out, "corrupt  %s: %s\n", label, termSafe(problem.Error()))
					continue
				}
				if err := pack.RemoveCached(cmd.Context(), e.Integrity); err != nil {
					return err
				}
				_, _ = fmt.Fprintf(out, "removed  %s: %s\n", label, termSafe(problem.Error()))
			}
			switch {
			case bad == 0:
				_, _ = fmt.Fprintf(out, "Verified %d cached pack(s): all intact.\n", len(entries))
			case remove:
				_, _ = fmt.Fprintf(out, "Verified %d cached pack(s): removed %d corrupt.\n", len(entries), bad)
			default:
				return fmt.Errorf("%d of %d cached pack(s) are corrupt; run `mockly cache verify --remove` to remove them", bad, len(entries))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&remove, "remove", false, "Remove the corrupt entries")
	return cmd
}

func cacheCleanCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "clean [<ref> ...]",
		Short: "Remove downloaded packs and locally built pack tarballs (all, or those of the given refs)",
		Long: `With no arguments, remove the local pack cache: every downloaded pack (its
verified tarball and the files extracted from it), every tarball built by
"mockly pack" into the local build store, and the cache's lock files.

With refs, remove only what belongs to those packs: the downloaded versions a
ref's tag matches (every version for a ref without a tag, that version for an
exact tag, the versions in a ^ or ~ range), and the build-store tarballs
built under that ref. Downloaded packs are matched by namespace/name: the
cache doesn't record which registry a pack came from, so the host of the ref
only narrows the build store.

Packs are downloaded again, and verified against mockly.lock, the next time
they are needed. Don't run it while another mockly is fetching packs.

The private copies a running "mockly start --frozen-lockfile" loaded its
packs from (the cache's snapshots directory) are left alone; they are removed
when that mockly exits.

Examples:
  mockly cache clean
  mockly cache clean payments-team/payments-api
  mockly cache clean payments-team/payments-api:^1.0.0 acme.internal/team/old:2.0.0`,
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			if len(args) == 0 {
				// The lock files go last: they guard the entries removed before.
				for _, root := range []func() (string, error){pack.PacksRoot, pack.BuildsRoot, pack.LocksRoot} {
					dir, err := root()
					if err != nil {
						return err
					}
					if err := os.RemoveAll(dir); err != nil {
						return fmt.Errorf("removing %s: %w", dir, err)
					}
					_, _ = fmt.Fprintf(out, "Removed %s\n", dir)
				}
				return nil
			}
			refs := make([]pack.Reference, len(args))
			for i, a := range args {
				ref, err := pack.ParseReference(a)
				if err != nil {
					return asUsageError(cmd, err)
				}
				if ref.MockID != "" {
					return usageErrorf(cmd, "%s: a #mock-id fragment is not supported here", a)
				}
				refs[i] = ref
			}
			return cleanRefs(cmd, out, refs)
		},
	}
}

// cleanRefs removes the cache entries and build-store tarballs of refs.
func cleanRefs(cmd *cobra.Command, out io.Writer, refs []pack.Reference) error {
	entries, err := pack.ListCached()
	if err != nil {
		return err
	}
	removed, gone := 0, map[string]bool{}
	for _, ref := range refs {
		n := 0
		for _, e := range entries {
			if e.Pack == nil || gone[e.Integrity] || e.Name() != ref.Repository() || !ref.Matches(e.Tag()) {
				continue
			}
			gone[e.Integrity] = true
			if err := pack.RemoveCached(cmd.Context(), e.Integrity); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "Removed %s %s (%s, %s)\n", e.Name(), e.Tag(), e.Integrity, humanSize(e.Size))
			n++
		}
		builds, err := pack.ListBuilds(ref)
		if err != nil {
			return err
		}
		for _, b := range builds {
			if err := os.RemoveAll(filepath.Dir(b.Path)); err != nil {
				return fmt.Errorf("removing %s: %w", b.Path, err)
			}
			_, _ = fmt.Fprintf(out, "Removed build %s (%s)\n", b.Ref, b.Path)
			n++
		}
		if n == 0 {
			_, _ = fmt.Fprintf(out, "Nothing cached for %s\n", ref)
		}
		removed += n
	}
	if removed > 0 {
		_, _ = fmt.Fprintf(out, "Removed %d item(s); they are downloaded (or built) again when needed.\n", removed)
	}
	return nil
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
