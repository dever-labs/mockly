package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var (
	// helpFlagRe matches a long flag named in help text.
	helpFlagRe = regexp.MustCompile(`--[a-z][a-z0-9-]*[a-z0-9]`)
	// helpInvocationRe matches a quoted or back-quoted mockly invocation
	// ("mockly start --offline"), or an example line starting with one.
	helpInvocationRe = regexp.MustCompile("\"mockly [^\"]*\"|`mockly [^`]*`|(?m)^[ \t]*mockly [^\n]*")
)

// hasFlag reports whether cmd accepts --name.
func hasFlag(cmd *cobra.Command, name string) bool {
	if name == "help" || name == "version" && !cmd.HasParent() {
		return true
	}
	return cmd.Flags().Lookup(name) != nil || cmd.InheritedFlags().Lookup(name) != nil
}

// resolveInvocation finds the command an invocation ("mockly cache verify
// --remove") runs.
func resolveInvocation(root *cobra.Command, invocation string) *cobra.Command {
	words := strings.Fields(strings.Trim(invocation, "\"`"))
	found, _, err := root.Find(words[1:])
	if err != nil {
		return nil
	}
	return found
}

// TestHelpFlagsExist checks that every --flag a command's help names is one
// the command it is named for accepts: a bare --flag in a command's Long or
// flag help is one of that command's own, and one inside a quoted or example
// invocation ("mockly start --frozen-lockfile") is one of that command's.
func TestHelpFlagsExist(t *testing.T) {
	root := newRootCmd()
	var walk func(cmd *cobra.Command)
	walk = func(cmd *cobra.Command) {
		texts := []string{cmd.Long, cmd.Example}
		cmd.LocalFlags().VisitAll(func(f *pflag.Flag) { texts = append(texts, f.Usage) })
		for _, text := range texts {
			for _, inv := range helpInvocationRe.FindAllString(text, -1) {
				target := resolveInvocation(root, inv)
				if target == nil {
					t.Errorf("%s: help names %q, which is not a mockly command", cmd.CommandPath(), inv)
					continue
				}
				for _, flag := range helpFlagRe.FindAllString(inv, -1) {
					if !hasFlag(target, flag[2:]) {
						t.Errorf("%s: help names %q, but %q has no %s flag", cmd.CommandPath(), inv, target.CommandPath(), flag)
					}
				}
			}
			bare := helpInvocationRe.ReplaceAllString(text, "")
			for _, flag := range helpFlagRe.FindAllString(bare, -1) {
				if !hasFlag(cmd, flag[2:]) {
					t.Errorf("%s: help names %s, which it has no flag for", cmd.CommandPath(), flag)
				}
			}
		}
		for _, sub := range cmd.Commands() {
			walk(sub)
		}
	}
	walk(root)
}

// subtreeHasFlag reports whether cmd or one of its subcommands accepts --name.
func subtreeHasFlag(cmd *cobra.Command, name string) bool {
	if hasFlag(cmd, name) {
		return true
	}
	for _, sub := range cmd.Commands() {
		if subtreeHasFlag(sub, name) {
			return true
		}
	}
	return false
}

// TestCLIReferenceMatchesFlags checks docs/reference/cli.md against the real
// commands: each line of its synopsis names only flags its command (or one of
// its subcommands) accepts, and every flag a command has (by its long name or
// its shorthand) is in that command's synopsis line.
func TestCLIReferenceMatchesFlags(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "reference", "cli.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	start := strings.Index(doc, "```\n")
	end := strings.Index(doc[start+4:], "```")
	if start < 0 || end < 0 {
		t.Fatal("cli.md has no synopsis block")
	}
	synopsis := map[string]string{}
	for _, line := range strings.Split(doc[start+4:start+4+end], "\n") {
		words := strings.Fields(line)
		if len(words) < 2 || words[0] != "mockly" {
			continue
		}
		synopsis[words[1]] += " " + line
	}

	root := newRootCmd()
	for _, top := range root.Commands() {
		if top.Hidden || top.Name() == "help" || top.Name() == "completion" {
			continue
		}
		line, ok := synopsis[top.Name()]
		if !ok {
			t.Errorf("cli.md synopsis has no line for mockly %s", top.Name())
			continue
		}
		for _, flag := range helpFlagRe.FindAllString(line, -1) {
			if !subtreeHasFlag(top, flag[2:]) {
				t.Errorf("cli.md synopsis of mockly %s names %s, which it has no flag for", top.Name(), flag)
			}
		}
		var check func(cmd *cobra.Command)
		check = func(cmd *cobra.Command) {
			cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
				if f.Hidden || f.Deprecated != "" {
					return
				}
				named := `--` + regexp.QuoteMeta(f.Name)
				if f.Shorthand != "" {
					named += `|-` + regexp.QuoteMeta(f.Shorthand)
				}
				if !regexp.MustCompile(`(^|[\s\[(|])(` + named + `)\b`).MatchString(line) {
					t.Errorf("cli.md synopsis of mockly %s lacks %s's --%s", top.Name(), cmd.CommandPath(), f.Name)
				}
			})
			for _, sub := range cmd.Commands() {
				check(sub)
			}
		}
		check(top)
	}
}
