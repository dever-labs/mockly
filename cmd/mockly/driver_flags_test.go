package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// driverFlagSources are the SDK files that spell out `mockly start`'s flags:
// the fake mockly the drivers' unit tests run instead of the binary, and the
// drivers that build the command line. A flag they use that `mockly start`
// lacks would pass the unit tests and fail against the real binary.
var driverFlagSources = []string{
	"clients/fake-mockly/main.go",
	"clients/go/packs_options_test.go",
	"clients/go/mocklydriver.go",
	"clients/node/src/server.ts",
	"clients/python/src/mockly_driver/_server.py",
	"clients/rust/src/server.rs",
	"clients/php/src/MocklyServer.php",
}

// quotedFlag matches a flag at the start of a string literal: "--api-port",
// '--config', `--api-port=${port}`, "-c".
var quotedFlag = regexp.MustCompile("[\"'`](--?[a-z][a-z-]*)[\"'`=]")

func TestDriverFlagsExistOnMocklyStart(t *testing.T) {
	root := newRootCmd()
	start, _, err := root.Find([]string{"start"})
	if err != nil || start.Name() != "start" {
		t.Fatalf("no start command: %v", err)
	}
	for _, rel := range driverFlagSources {
		data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		matches := quotedFlag.FindAllSubmatch(data, -1)
		if len(matches) == 0 {
			t.Errorf("%s: no flags found; update driverFlagSources or quotedFlag", rel)
		}
		for _, m := range matches {
			flag := string(m[1])
			var found bool
			if name, long := strings.CutPrefix(flag, "--"); long {
				found = start.Flags().Lookup(name) != nil || start.InheritedFlags().Lookup(name) != nil
			} else {
				short := flag[1:]
				found = len(short) == 1 && (start.Flags().ShorthandLookup(short) != nil || start.InheritedFlags().ShorthandLookup(short) != nil)
			}
			if !found {
				t.Errorf("%s uses %s, which `mockly start` does not have", rel, flag)
			}
		}
	}
}
