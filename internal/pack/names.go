package pack

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Bounds on the path of a file inside a pack. They keep every pack
// extractable on the filesystems Mockly runs on (a path segment may be at
// most 255 bytes on ext4/APFS and 255 UTF-16 units on NTFS, with room left
// for the cache directory in front) and bound the bookkeeping per entry.
const (
	maxPackPathBytes    = 255
	maxPackSegmentBytes = 128
	maxPackPathDepth    = 32
)

// windowsDeviceNames are the device names Windows resolves in every
// directory, with or without an extension ("NUL", "nul.txt", "COM1.tar.gz").
// COM0 and LPT0 are reserved though no such device exists, and the digits of
// COM1-9 / LPT1-9 may also be written as the superscripts ¹ ² ³.
var windowsDeviceNames = func() map[string]bool {
	names := map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true, "CONIN$": true, "CONOUT$": true}
	for _, port := range []string{"COM", "LPT"} {
		for _, digit := range []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "\u00b9", "\u00b2", "\u00b3"} {
			names[port+digit] = true
		}
	}
	return names
}()

// isWindowsDeviceName reports whether a path segment names a Windows device:
// its stem — everything before the first dot, less trailing spaces, in any
// letter case — is one of windowsDeviceNames. (The characters a pack path
// may use rule out "$", superscripts and spaces by themselves; the list is
// complete regardless, so this function is right whatever calls it.)
func isWindowsDeviceName(segment string) bool {
	stem, _, _ := strings.Cut(segment, ".")
	return windowsDeviceNames[strings.ToUpper(strings.TrimRight(stem, " "))]
}

// metadataNames are the documents every pack carries at its root.
var metadataNames = []string{manifestFileName, infoFileName, checksumsFileName}

// packPathChars are the characters a path segment in a pack may consist of.
const packPathChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-+=,@"

// checkPackPath reports why a cleaned, slash-separated relative path may not
// be the name of a file in a pack, or nil. On top of validPackPath (relative,
// no "..", no backslash) a name must be the same file, spelled the same way,
// on Linux, macOS and Windows — the cache and the registry may be on any of
// them:
//
//   - only the ASCII letters and digits and . _ - + = , @ in its segments.
//     That one rule is what makes every other question about a name go
//     away: no control characters (C0, DEL or C1), no bidirectional or
//     zero-width format characters that make a name display as another, no
//     Unicode normalisation (a file named in NFC and one in NFD are one
//     file on macOS and two on Linux), no case folding beyond A-Z, none of
//     the characters Windows forbids (< > : " | ? * and space-terminated
//     names), and nothing a shell or a URL needs quoted. "~" is left out
//     because Windows aliases long names as 8.3 short names ("MOCKLY~1.YAM")
//     and a file so named could shadow another;
//   - no path segment ending in a dot (Windows strips it), and none that is
//     a Windows device name (CON, NUL, COM1, ... with or without an
//     extension);
//   - at most maxPackPathBytes long, maxPackPathDepth segments deep, each
//     segment at most maxPackSegmentBytes;
//   - not a letter-case variant of manifest.json, info.json or
//     CHECKSUMS.sha256 at the pack root, which would be (or shadow) the
//     pack's own metadata on a case-insensitive filesystem.
//
// Build applies the same rules, so an author finds out when packing rather
// than when publishing.
func checkPackPath(name string) error {
	if !validPackPath(name) {
		return errors.New(`it must be a relative path without ".." or backslashes`)
	}
	if len(name) > maxPackPathBytes {
		return fmt.Errorf("it is %d bytes long, over the %d-byte limit", len(name), maxPackPathBytes)
	}
	for _, r := range name {
		if r != '/' && (r >= utf8.RuneSelf || !strings.ContainsRune(packPathChars, r)) {
			return fmt.Errorf("it contains %q (%U); file names in a pack may only use the ASCII letters and digits and . _ - + = , @", r, r)
		}
	}
	depth := 0
	for rest, more := name, true; more; {
		var seg string
		seg, rest, more = strings.Cut(rest, "/")
		if depth++; depth > maxPackPathDepth {
			return fmt.Errorf("it is nested more than %d levels deep", maxPackPathDepth)
		}
		if seg == "" || seg == "." {
			return errors.New("it is not a clean path")
		}
		if len(seg) > maxPackSegmentBytes {
			return fmt.Errorf("its segment %q is %d bytes long, over the %d-byte limit", seg, len(seg), maxPackSegmentBytes)
		}
		if strings.HasSuffix(seg, ".") {
			return fmt.Errorf("its segment %q ends in a dot, which Windows strips", seg)
		}
		if isWindowsDeviceName(seg) {
			return fmt.Errorf("its segment %q is a reserved device name on Windows", seg)
		}
	}
	for _, meta := range metadataNames {
		if name != meta && foldKey(name) == foldKey(meta) {
			return fmt.Errorf("it differs from the pack's own %s only in letter case", meta)
		}
	}
	return nil
}

// foldKey maps a (validated, so ASCII) name to a key that is equal for names
// differing only in letter case.
func foldKey(name string) string { return strings.ToLower(name) }

// nameSet collects the file names of one pack and refuses a name that can't
// coexist with those already in it on some filesystem: a duplicate, a name
// differing from another only in letter case, a name that is both a file and
// a directory, or a directory spelled in two letter cases.
type nameSet struct {
	files   map[string]string // fold key -> the file name
	dirs    map[string]string // fold key -> the directory path, as first spelled
	maxDirs int
}

// newNameSet returns a set that accepts at most maxDirs distinct directories
// (the number of files is the caller's to bound), so a few deeply nested
// names can't make it hold more than a pack's worth of paths.
func newNameSet(maxDirs int) *nameSet {
	return &nameSet{files: map[string]string{}, dirs: map[string]string{}, maxDirs: maxDirs}
}

// add records the cleaned file name, or returns an error phrased to follow
// "the pack has " / "tarball has ".
func (s *nameSet) add(name string) error {
	key := foldKey(name)
	if prev, ok := s.files[key]; ok {
		if prev == name {
			return fmt.Errorf("duplicate entry %q", name)
		}
		return fmt.Errorf("entries %q and %q, which differ only in letter case (they are one file on Windows and macOS)", prev, name)
	}
	if dir, ok := s.dirs[key]; ok {
		return fmt.Errorf("%q as both a file and a directory", dir)
	}
	for i := 0; i < len(name); i++ {
		if name[i] != '/' {
			continue
		}
		dir := name[:i]
		dirKey := foldKey(dir)
		if file, ok := s.files[dirKey]; ok {
			return fmt.Errorf("%q as both a file and a directory (of %q)", file, name)
		}
		prev, ok := s.dirs[dirKey]
		switch {
		case !ok:
			if len(s.dirs) >= s.maxDirs {
				return fmt.Errorf("more than %d directories", s.maxDirs)
			}
			s.dirs[dirKey] = dir
		case prev != dir:
			return fmt.Errorf("directories %q and %q, which differ only in letter case", prev, dir)
		}
	}
	s.files[key] = name
	return nil
}
