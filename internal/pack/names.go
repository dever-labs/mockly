package pack

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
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

// windowsReservedNames are the device names Windows resolves in every
// directory, with or without an extension ("NUL", "nul.txt", "COM1.tar.gz").
var windowsReservedNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true, "CONIN$": true, "CONOUT$": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"COM¹": true, "COM²": true, "COM³": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
	"LPT¹": true, "LPT²": true, "LPT³": true,
}

// metadataNames are the documents every pack carries at its root.
var metadataNames = []string{manifestFileName, infoFileName, checksumsFileName}

// checkPackPath reports why a cleaned, slash-separated relative path may not
// be the name of a file in a pack, or nil. On top of validPackPath (relative,
// no "..", no backslash) a name must extract to the same file on Linux, macOS
// and Windows — the cache and the registry may be on any of them:
//
//   - valid UTF-8 without control characters, and none of < > : " | ? *
//     (":" alone would name an NTFS alternate data stream);
//   - no path segment ending in a dot or a space (Windows strips them), and
//     none that is a Windows device name (CON, NUL, COM1, ... with or without
//     an extension);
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
	if !utf8.ValidString(name) {
		return errors.New("it is not valid UTF-8")
	}
	if len(name) > maxPackPathBytes {
		return fmt.Errorf("it is %d bytes long, over the %d-byte limit", len(name), maxPackPathBytes)
	}
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f:
			return fmt.Errorf("it contains the control character %U", r)
		case strings.ContainsRune(`<>:"|?*`, r):
			return fmt.Errorf("it contains %q, which is not allowed in file names on Windows", r)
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
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return fmt.Errorf("its segment %q ends in a dot or a space, which Windows strips", seg)
		}
		stem, _, _ := strings.Cut(seg, ".")
		if windowsReservedNames[strings.ToUpper(strings.TrimRight(stem, " "))] {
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

// foldKey maps a name to a key that is equal for names differing only in
// letter case (Unicode simple case folding: each rune is replaced by the
// smallest member of its fold orbit).
func foldKey(name string) string {
	ascii := true
	for i := 0; i < len(name); i++ {
		if name[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		return strings.ToLower(name)
	}
	return strings.Map(func(r rune) rune {
		lowest := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			lowest = min(lowest, f)
		}
		// ASCII letters fold onto themselves in upper case first; keep the
		// result consistent with the ASCII fast path.
		if lowest < utf8.RuneSelf {
			return unicode.ToLower(lowest)
		}
		return lowest
	}, name)
}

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
