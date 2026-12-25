package pack_test

import (
	"strings"
	"testing"
	"unicode"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestPackPathCharacterSet pins the characters a file name in a pack may
// use, one by one: every ASCII character is tried, and so is every class of
// character the rule exists to keep out.
func TestPackPathCharacterSet(t *testing.T) {
	const allowed = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-+=,@"
	for c := rune(0); c < 0x80; c++ {
		name := "a" + string(c) + "b"
		err := pack.CheckPackPath(name)
		switch {
		case c == '/': // the separator: "a/b" is a fine path
			if err != nil {
				t.Errorf("%q: %v", name, err)
			}
		case c == '.': // "a.b" is fine too
			if err != nil {
				t.Errorf("%q: %v", name, err)
			}
		case strings.ContainsRune(allowed, c):
			if err != nil {
				t.Errorf("%q (%U) is refused: %v", name, c, err)
			}
		default:
			if err == nil {
				t.Errorf("%q (%U) is accepted", name, c)
			}
		}
	}
	// Each of these was accepted before names were restricted to ASCII.
	for what, c := range map[string]rune{
		"C1 control (NEL)":                0x85,
		"C1 control (first)":              0x80,
		"C1 control (last)":               0x9f,
		"no-break space":                  0xa0,
		"left-to-right embedding":         0x202a,
		"right-to-left override":          0x202e,
		"left-to-right isolate":           0x2066,
		"pop directional isolate":         0x2069,
		"zero width space":                0x200b,
		"right-to-left mark":              0x200f,
		"line separator":                  0x2028,
		"paragraph separator":             0x2029,
		"byte order mark":                 0xfeff,
		"combining acute (NFD of \u00e9)": 0x301,
		"precomposed \u00e9 (NFC)":        0xe9,
		"fullwidth solidus":               0xff0f,
		"superscript one":                 0xb9,
		"CJK":                             0x6587,
		"emoji":                           0x1f600,
		"replacement character":           unicode.ReplacementChar,
	} {
		name := "a" + string(c) + "b.txt"
		if err := pack.CheckPackPath(name); err == nil || !strings.Contains(err.Error(), "may only use the ASCII letters") {
			t.Errorf("%s: %q: err = %v", what, name, err)
		}
	}
	// The same file in the two Unicode normal forms: neither is a pack path.
	for _, name := range []string{"caf\u00e9.json", "cafe\u0301.json"} {
		if pack.CheckPackPath(name) == nil {
			t.Errorf("%q is accepted", name)
		}
	}
}

func TestPackPathLengthBoundaries(t *testing.T) {
	long := func(n int) string { return strings.Repeat("x", n) }
	for name, ok := range map[string]bool{
		long(127) + "/" + long(127):    true,  // 255 bytes
		long(127) + "/" + long(128):    false, // 256 bytes
		long(128):                      true,
		long(129):                      false,
		"a/" + long(128):               true,
		"a/" + long(129):               false,
		strings.Repeat("d/", 31) + "f": true,  // 32 segments
		strings.Repeat("d/", 32) + "f": false, // 33
		"a":                            true,
		"":                             false,
		"a/":                           false,
		"./a":                          false,
		"a//b":                         false,
		"a/./b":                        false,
		"/a":                           false,
		"a/../b":                       false,
		"a..b":                         false,
		`a\b`:                          false,
		"a.":                           false,
		"a./b":                         false,
		".a":                           true,
		"a.b.":                         false,
		"-a":                           true,
		"manifest.json":                true, // the pack's own; Build and the walker treat it specially
		"Manifest.json":                false,
		"info.JSON":                    false,
		"checksums.SHA256":             false,
		"sub/Manifest.json":            true,
	} {
		if err := pack.CheckPackPath(name); (err == nil) != ok {
			t.Errorf("CheckPackPath(%d bytes %.40q) = %v, want accepted: %v", len(name), name, err, ok)
		}
	}
}

// TestWindowsDeviceNames covers every reserved name, in the spellings
// Windows resolves to the device.
func TestWindowsDeviceNames(t *testing.T) {
	names := []string{"CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$"}
	for _, port := range []string{"COM", "LPT"} {
		for _, digit := range []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "\u00b9", "\u00b2", "\u00b3"} {
			names = append(names, port+digit)
		}
	}
	if len(names) != 32 {
		t.Fatalf("%d names", len(names))
	}
	for _, name := range names {
		for _, spelled := range []string{name, strings.ToLower(name), name + ".txt", name + ".tar.gz", name + " ", name + "  .txt", strings.ToLower(name) + " .x"} {
			if !pack.IsWindowsDeviceName(spelled) {
				t.Errorf("%q is not recognised as a device name", spelled)
			}
		}
		// As a pack path (where the name can be spelled at all).
		if err := pack.CheckPackPath("dir/" + strings.ToLower(name) + ".json"); err == nil {
			t.Errorf("dir/%s.json is accepted as a pack path", strings.ToLower(name))
		}
	}
	for _, name := range []string{"COM10", "COM", "LPT", "LPT10", "CONSOLE", "NULL", "AUXILIARY", "COM\u2074", "XCON", "CON1", "a.CON", "x NUL", "", "."} {
		if pack.IsWindowsDeviceName(name) {
			t.Errorf("%q is taken for a device name", name)
		}
	}
	for _, name := range []string{"com0", "LPT0.txt", "fixtures/Com0.json", "lpt0/x"} {
		if err := pack.CheckPackPath(name); err == nil || !strings.Contains(err.Error(), "reserved device name") {
			t.Errorf("CheckPackPath(%q) = %v", name, err)
		}
	}
}
