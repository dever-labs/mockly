package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/pack"
)

func searchCmd() *cobra.Command {
	var (
		registry      string
		limit, offset int
		asJSON        bool
	)
	cmd := &cobra.Command{
		Use:   "search [<query> ...]",
		Short: "Search a registry for packs",
		Long: `Search a pack registry with its GET /v1/search endpoint.

Every word of the query must appear (case-insensitively) in a pack's name,
description, owner, tags or protocols. With no query, every pack is listed.
Results are sorted by name, one line per pack, describing its latest version.

The registry is the default one (` + pack.DefaultRegistryHost + `, or
MOCKLY_DEFAULT_REGISTRY_HOST) unless --registry names another. Its token is
used as for any other registry call (MOCKLY_REGISTRY_TOKEN_<HOST>, or
"mockly auth login"), so a private registry can be searched too. A registry
that only serves static files has no search endpoint.

Examples:
  mockly search payments
  mockly search --registry registry.acme.internal payments http
  mockly search --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			host := registry
			if host == "" {
				host = pack.DefaultHost()
			}
			if err := pack.ValidateHost(host); err != nil {
				return usageErrorf(cmd, "--registry: %v", err)
			}
			if limit < 1 {
				return usageErrorf(cmd, "--limit must be at least 1")
			}
			if offset < 0 {
				return usageErrorf(cmd, "--offset must not be negative")
			}
			res, err := pack.NewClient().Search(cmd.Context(), host, strings.Join(args, " "), limit, offset)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				return writeJSON(out, struct {
					Registry string              `json:"registry"`
					Results  []pack.IndexSummary `json:"results"`
					Total    int                 `json:"total"`
				}{host, res.Results, res.Total})
			}
			printSearch(out, host, res, offset)
			return nil
		},
	}
	cmd.Flags().StringVar(&registry, "registry", "", "Registry host to search (default: the default registry)")
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum number of results (the registry caps it at 200)")
	cmd.Flags().IntVar(&offset, "offset", 0, "Number of results to skip, for paging")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the results as JSON")
	return cmd
}

func printSearch(w io.Writer, host string, res *pack.SearchResult, offset int) {
	if len(res.Results) == 0 {
		if res.Total > 0 {
			_, _ = fmt.Fprintf(w, "No results past %d (%d match).\n", offset, res.Total)
		} else {
			_, _ = fmt.Fprintf(w, "No packs found on %s.\n", host)
		}
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "PACK\tLATEST\tPUBLISHED\tDESCRIPTION")
	for _, r := range res.Results {
		_, _ = fmt.Fprintf(tw, "%s/%s\t%s\t%s\t%s\n", host, termSafe(r.Name), termSafe(r.Latest), formatDate(r.PublishedAt), termSafe(truncate(r.Description, 72)))
	}
	_ = tw.Flush()
	if shown := offset + len(res.Results); offset > 0 || shown < res.Total {
		_, _ = fmt.Fprintf(w, "\n%d-%d of %d (use --offset %d for more)\n", offset+1, shown, res.Total, shown)
	}
}

// packInfo is what `mockly info --json` prints.
type packInfo struct {
	Ref         string             `json:"ref"`
	Requested   string             `json:"requested,omitempty"`
	Resolved    string             `json:"resolved,omitempty"`
	Latest      string             `json:"latest,omitempty"`
	Description string             `json:"description,omitempty"`
	License     string             `json:"license,omitempty"`
	Owner       string             `json:"owner,omitempty"`
	Tags        []string           `json:"tags,omitempty"`
	Mocks       []pack.MockSummary `json:"mocks,omitempty"`
	Versions    []packInfoVersion  `json:"versions"`
}

type packInfoVersion struct {
	Tag         string    `json:"tag"`
	PublishedAt time.Time `json:"published_at"`
	Integrity   string    `json:"integrity,omitempty"`
}

func infoCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "info <[host/]namespace/name[:tag]>",
		Short: "Show a pack's published versions and what a tag resolves to",
		Long: `Show what a registry knows about a pack: its published versions (with
publish time and tarball digest, the integrity mockly.lock would pin), its
latest version, and the description, license, owner, tags and mocks of the
version the reference resolves to.

With a tag or range (":2.3.0", ":^2.3.0", ":~2.3.0") it also shows which
published version that resolves to — what "mockly fetch" would pin for it
today. Without one, the latest version is described. It exits non-zero if no
published version matches.

Nothing is downloaded beyond the pack's index.json and one info.json; the
cache and mockly.lock are not touched.

Examples:
  mockly info payments-team/payments-api
  mockly info registry.acme.internal/payments-team/payments-api:^2.0.0
  mockly info payments-team/payments-api --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := pack.ParseReference(args[0])
			if err != nil {
				return asUsageError(cmd, err)
			}
			if ref.MockID != "" {
				return usageErrorf(cmd, "%s: a #mock-id fragment is not supported here", args[0])
			}
			client := pack.NewClient()
			ix, err := client.FetchIndex(cmd.Context(), ref)
			if errors.Is(err, pack.ErrNotFound) {
				return fmt.Errorf("%s: no such pack on %s", ref.RepositoryRef(), ref.Host)
			}
			if err != nil {
				return err
			}
			out := packInfo{Ref: ref.RepositoryRef(), Requested: ref.Tag, Latest: ix.Latest, Versions: []packInfoVersion{}}
			tags := ix.Tags()
			pack.SortVersionsDesc(tags)
			for _, tag := range tags {
				v := ix.Find(tag)
				e := packInfoVersion{Tag: v.Tag, PublishedAt: v.PublishedAt}
				if v.SHA256 != "" {
					e.Integrity = pack.FormatIntegrity(v.SHA256)
				}
				out.Versions = append(out.Versions, e)
			}
			resolved, resolveErr := pack.ResolveTag(ref, ix.Tags())
			if resolveErr == nil {
				out.Resolved = resolved
				info, _, err := client.FetchInfo(cmd.Context(), ref, resolved)
				if err != nil && !errors.Is(err, pack.ErrNotFound) {
					return err
				}
				if info != nil {
					out.Description, out.License, out.Owner = info.Description, info.License, info.Owner
					out.Tags, out.Mocks = info.Tags, info.Mocks
				}
			}
			if asJSON {
				if err := writeJSON(cmd.OutOrStdout(), out); err != nil {
					return err
				}
			} else {
				printInfo(cmd.OutOrStdout(), out)
			}
			if resolveErr != nil {
				return resolveErr
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the result as JSON")
	return cmd
}

func printInfo(w io.Writer, in packInfo) {
	_, _ = fmt.Fprintln(w, in.Ref)
	if in.Description != "" {
		_, _ = fmt.Fprintf(w, "  %s\n", termSafe(in.Description))
	}
	_, _ = fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	row := func(k, v string) {
		if v != "" {
			_, _ = fmt.Fprintf(tw, "  %s\t%s\n", k, v)
		}
	}
	row("latest:", termSafe(in.Latest))
	if in.Requested != "" && in.Requested != pack.LatestTag {
		resolved := in.Resolved
		if resolved == "" {
			resolved = "(no published version matches)"
		}
		row(termSafe(in.Requested)+" resolves to:", termSafe(resolved))
	}
	if in.Resolved != "" {
		row("described:", termSafe(in.Resolved))
	}
	row("license:", termSafe(in.License))
	row("owner:", termSafe(in.Owner))
	row("tags:", termSafe(strings.Join(in.Tags, ", ")))
	if len(in.Mocks) > 0 {
		perProto := map[string]int{}
		var order []string
		for _, m := range in.Mocks {
			if perProto[m.Protocol] == 0 {
				order = append(order, m.Protocol)
			}
			perProto[m.Protocol]++
		}
		parts := make([]string, len(order))
		for i, p := range order {
			parts[i] = fmt.Sprintf("%d %s", perProto[p], termSafe(p))
		}
		row("mocks:", strings.Join(parts, ", "))
	}
	_ = tw.Flush()

	_, _ = fmt.Fprintf(w, "\nversions (%d):\n", len(in.Versions))
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, v := range in.Versions {
		mark := ""
		if v.Tag == in.Resolved && in.Requested != "" {
			mark = "  ← " + termSafe(in.Requested)
		}
		_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s%s\n", termSafe(v.Tag), formatDate(v.PublishedAt), termSafe(v.Integrity), mark)
	}
	_ = tw.Flush()
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func formatDate(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04Z")
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// termSafe makes text that came from a registry safe to print to a
// terminal: control characters (escape sequences, carriage returns, line
// breaks) are replaced, so a pack's description can't rewrite the screen or
// forge lines of output.
func termSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' || unicode.Is(unicode.Bidi_Control, r) {
			return '?'
		}
		return r
	}, s)
}
