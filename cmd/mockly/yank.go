package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/pack"
)

// exactRefArg parses a <ref>:<tag> argument, which must name one version.
func exactRefArg(cmd *cobra.Command, arg string) (pack.Reference, error) {
	ref, err := pack.ParseReference(arg)
	if err != nil {
		return pack.Reference{}, asUsageError(cmd, err)
	}
	if !ref.IsExact() {
		return pack.Reference{}, usageErrorf(cmd, "%s does not name one version: give an exact tag (namespace/name:1.2.3)", arg)
	}
	return ref, nil
}

// packRefArg parses a <ref> argument naming a whole pack.
func packRefArg(cmd *cobra.Command, arg string) (pack.Reference, error) {
	ref, err := pack.ParseReference(arg)
	if err != nil {
		return pack.Reference{}, asUsageError(cmd, err)
	}
	if ref.Tag != "" && !ref.IsLatest() {
		return pack.Reference{}, usageErrorf(cmd, "%s names a version; deprecation is for the whole pack — leave the tag out", arg)
	}
	return ref, nil
}

func yankCmd() *cobra.Command {
	var reason string
	var undo bool
	cmd := &cobra.Command{
		Use:   "yank <ref>:<tag>",
		Short: "Mark a published version yanked (or, with --undo, not any more)",
		Long: `Mark a published pack version yanked: version ranges and "latest" stop
resolving to it, so nobody picks it up anew. It is not deleted — an exact pin
and a mockly.lock entry still get it (with a warning), so nothing that works
today breaks. Clients older than yank support ignore the mark and still
resolve to it.

It needs a token that may publish to the pack's namespace. Yanking again with
another reason replaces the reason; --undo takes the mark off.

Examples:
  mockly yank acme.internal/payments-team/payments-api:2.3.0 --reason "wrong refund status codes; use 2.3.1"
  mockly yank acme.internal/payments-team/payments-api:2.3.0 --undo`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := exactRefArg(cmd, args[0])
			if err != nil {
				return err
			}
			if undo && reason != "" {
				return usageErrorf(cmd, "--reason has no effect with --undo")
			}
			c := pack.NewClient()
			var res *pack.PackAction
			if undo {
				res, err = c.Unyank(commandContext(cmd), ref)
			} else {
				res, err = c.Yank(commandContext(cmd), ref, reason)
			}
			if err != nil {
				return err
			}
			printPackAction(cmd, ref.String(), res, map[bool]string{false: "is now yanked", true: "is no longer yanked"}[undo])
			return nil
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "Why, shown to everyone who still uses the version (one line, at most 200 bytes)")
	cmd.Flags().BoolVar(&undo, "undo", false, "Take the yank off")
	return cmd
}

func deprecateCmd() *cobra.Command {
	var message string
	var undo bool
	cmd := &cobra.Command{
		Use:   "deprecate <ref>",
		Short: "Mark a whole pack deprecated (or, with --undo, not any more)",
		Long: `Mark a pack deprecated: every version still resolves and installs as before,
but each resolve warns with the message — say what to use instead. It needs a
token that may publish to the pack's namespace. Deprecating again replaces
the message; --undo takes it off.

Examples:
  mockly deprecate acme.internal/payments-team/payments-api --message "use payments-team/payments-v2"
  mockly deprecate acme.internal/payments-team/payments-api --undo`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := packRefArg(cmd, args[0])
			if err != nil {
				return err
			}
			if undo == (message != "") {
				return usageErrorf(cmd, "give exactly one of --message and --undo")
			}
			c := pack.NewClient()
			var res *pack.PackAction
			if undo {
				res, err = c.Undeprecate(commandContext(cmd), ref)
			} else {
				res, err = c.Deprecate(commandContext(cmd), ref, message)
			}
			if err != nil {
				return err
			}
			printPackAction(cmd, ref.RepositoryRef(), res, map[bool]string{false: "is now deprecated", true: "is no longer deprecated"}[undo])
			return nil
		},
	}
	cmd.Flags().StringVar(&message, "message", "", "What to use instead (one line, at most 1024 bytes)")
	cmd.Flags().BoolVar(&undo, "undo", false, "Take the deprecation off")
	return cmd
}

func registryRemoveCmd() *cobra.Command {
	var reason string
	cmd := &cobra.Command{
		Use:   "remove <ref>:<tag> --reason <why>",
		Short: "Delete a published version's files for good (admin token)",
		Long: `Delete a published version from a registry — for content that must not be
served at all (a leaked secret, a licence problem). Prefer "mockly yank",
which breaks nobody.

The version's files are deleted. Its index entry stays as a tombstone, marked
removed and yanked: the tag can never be published again, downloading it
answers 410 with the reason, and installs that need it fail with that reason
(a copy already in someone's local cache keeps working for them). It needs an
admin token (admin: true in the registry's tokens). It can't be undone.

Example:
  mockly registry remove acme.internal/payments-team/payments-api:2.3.0 --reason "contained a production API key"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := exactRefArg(cmd, args[0])
			if err != nil {
				return err
			}
			if strings.TrimSpace(reason) == "" {
				return usageErrorf(cmd, "--reason is required: it is what everyone who still asks for the version is told")
			}
			res, err := pack.NewClient().RemoveVersion(commandContext(cmd), ref, reason)
			if err != nil {
				return err
			}
			printPackAction(cmd, ref.String(), res, "was removed")
			return nil
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "Why (required; one line, at most 200 bytes)")
	return cmd
}

func printPackAction(cmd *cobra.Command, what string, res *pack.PackAction, done string) {
	out := cmd.OutOrStdout()
	if res.Changed {
		_, _ = fmt.Fprintf(out, "%s %s\n", what, done)
	} else {
		_, _ = fmt.Fprintf(out, "%s: nothing to do, it already was so\n", what)
	}
}
