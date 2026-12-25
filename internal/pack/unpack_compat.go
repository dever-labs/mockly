package pack

import (
	"bytes"
	"io"
)

// Archive is the validated content of a pack.tar.gz, held in memory.
type Archive struct {
	Manifest *Manifest
	Info     *Info
	// Files maps each bundled source file (slash-separated, relative) to its
	// bytes. It excludes manifest.json, info.json and CHECKSUMS.sha256.
	Files map[string][]byte
	// Checksums is the bundled CHECKSUMS.sha256, already verified against
	// Files.
	Checksums []byte
}

// ReadArchive validates a pack.tar.gz held in memory (see InspectArchive for
// the rules) and returns all of its files, in memory too.
func ReadArchive(tarball []byte) (*Archive, error) {
	return readArchive(tarball, defaultArchiveLimits)
}

func readArchive(tarball []byte, limits archiveLimits) (*Archive, error) {
	files := map[string][]byte{}
	info, err := walkArchive(bytes.NewReader(tarball), limits, func(name string, _ int64, body io.Reader) error {
		if _, isMetadata := metadataLimit(name); isMetadata {
			return nil
		}
		data, err := io.ReadAll(body)
		files[name] = data
		return err
	})
	if err != nil {
		return nil, err
	}
	return &Archive{Manifest: info.Manifest, Info: info.Info, Files: files, Checksums: info.Checksums}, nil
}
