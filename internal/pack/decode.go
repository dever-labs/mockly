package pack

import (
	"fmt"
	"math"
	"time"
)

// Limits on what manifest.json, info.json and index.json may contain, on top
// of their encoded size caps (maxManifestBytes, maxInfoBytes, maxIndexBytes).
// They are enforced while the document is read (see strictjson.go), so a
// document can never decode to much more memory than its own size. Build
// applies the same limits, so an author meets them when packing.
//
// The numbers come from what an honest pack can need:
//
//   - a pack has at most maxArchiveEntries (10,000) files, and it is the
//     manifest's 256 KiB that bounds how many mocks it can route: every
//     distinct path costs at least 16 bytes there as written by Build
//     (indentation, quotes, comma, newline and a two-byte path), so 16,384
//     paths and services in total is the most a manifest can hold;
//   - info.json lists one summary per mock; 10,000 of them, written by Build
//     with typical ids and surfaces (32 and 64 bytes), come to about 1.7 MiB,
//     hence the 2 MiB cap;
//   - an index.json entry is 160 bytes plus its tag, so 10,000 versions with
//     the longest possible tags are 2.9 MiB, inside the 4 MiB cap.
const (
	maxNameBytes    = 2*maxSegmentLen + 1 // "namespace/name"
	maxVersionBytes = maxTagLen
	maxDigestBytes  = 64 // sha256, hex

	// manifest.json
	maxFootprintProtocols = maxJSONObjectKeys
	maxFootprintEndpoints = 4096  // across all protocols
	maxFootprintSurfaces  = 16384 // paths and services, across all endpoints
	maxSurfaceBytes       = 4096  // one path, path regex or gRPC method
	maxProtocolBytes      = 64

	// info.json
	maxInfoMocks       = 10000
	maxInfoTags        = 64
	maxInfoTagBytes    = 128
	maxDescriptionSize = 16 << 10
	maxInfoFieldBytes  = 256 // license, owner
	maxMockIDBytes     = 1024
	maxMockSurfaceSize = 2 * maxSurfaceBytes // "<method> <path>"

	// index.json
	maxIndexVersions = 10000
)

// docError words a failure to read one of the JSON documents.
func docError(doc string, err error) error {
	return fmt.Errorf("pack: parsing %s: %w", doc, err)
}

// schemaVersion reads a schema_version value.
func (r *jsonReader) schemaVersion() (int, error) {
	n, err := r.integer("schema_version")
	if err != nil {
		return 0, err
	}
	if n < math.MinInt32 || n > math.MaxInt32 {
		return 0, fmt.Errorf("schema_version %d is out of range", n)
	}
	return int(n), nil
}

// stringList reads an array of strings into a slice that is nil when the
// array is null or absent (what encoding/json produced).
func (r *jsonReader) stringList(what string, maxEntries, maxBytes int, total *int, totalLimit int) ([]string, error) {
	if r.null() {
		return nil, nil
	}
	out := []string{}
	err := r.array(what, maxEntries, func() error {
		if total != nil {
			if *total >= totalLimit {
				return fmt.Errorf("the footprint lists more than %d paths and services", totalLimit)
			}
			*total++
		}
		s, err := r.str("an entry of "+what, maxBytes)
		if err != nil {
			return err
		}
		out = append(out, s)
		return nil
	})
	return out, err
}

var indexKeys = []string{"schema_version", "name", "latest", "deprecated", "versions"}
var indexVersionKeys = []string{"tag", "published_at", "sha256", "yanked", "yanked_reason", "removed"}
var deprecationKeys = []string{"message", "at"}

// Limits on the yank and deprecation texts an index may carry. A registry
// refuses longer ones, so an index of maxIndexVersions entries all yanked
// with the longest reason stays within what clients read.
const (
	MaxYankReasonBytes         = 200
	MaxDeprecationMessageBytes = 1024
)

// parseIndex reads an index.json: at most maxIndexVersions versions, decoded
// strictly (see strictjson.go). Entries are not otherwise validated here —
// tags that are not versions are ignored by ResolveTag.
func parseIndex(data []byte) (*Index, error) {
	ix, err := decodeIndex(data)
	if err != nil {
		return nil, docError(IndexFileName, err)
	}
	if ix.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("pack: %s has unsupported schema_version %d (expected %d)", IndexFileName, ix.SchemaVersion, SchemaVersion)
	}
	return ix, nil
}

func decodeIndex(data []byte) (*Index, error) {
	r := &jsonReader{data: data}
	ix := &Index{}
	err := r.object(IndexFileName, indexKeys, func(key string) (err error) {
		if r.null() {
			return nil
		}
		switch key {
		case "schema_version":
			ix.SchemaVersion, err = r.schemaVersion()
		case "name":
			ix.Name, err = r.str("name", maxNameBytes)
		case "latest":
			ix.Latest, err = r.str("latest", maxVersionBytes)
		case "deprecated":
			d := &Deprecation{}
			err = r.object("deprecated", deprecationKeys, func(key string) (err error) {
				if r.null() {
					return nil
				}
				switch key {
				case "message":
					d.Message, err = r.str("deprecated.message", MaxDeprecationMessageBytes)
				case "at":
					var s string
					if s, err = r.str("deprecated.at", 64); err == nil {
						if d.At, err = time.Parse(time.RFC3339Nano, s); err != nil {
							err = fmt.Errorf("deprecated.at %q is not an RFC 3339 time", s)
						}
					}
				default:
					err = r.skip()
				}
				return err
			})
			ix.Deprecated = d
		case "versions":
			ix.Versions = []IndexVersion{}
			err = r.array("versions", maxIndexVersions, func() error {
				var v IndexVersion
				err := r.object("a version", indexVersionKeys, func(key string) (err error) {
					if r.null() {
						return nil
					}
					switch key {
					case "tag":
						v.Tag, err = r.str("tag", maxVersionBytes)
					case "published_at":
						var s string
						if s, err = r.str("published_at", 64); err == nil {
							if v.PublishedAt, err = time.Parse(time.RFC3339Nano, s); err != nil {
								err = fmt.Errorf("published_at %q is not an RFC 3339 time", s)
							}
						}
					case "sha256":
						v.SHA256, err = r.str("sha256", maxDigestBytes)
					case "yanked":
						v.Yanked, err = r.boolean("yanked")
					case "yanked_reason":
						v.YankedReason, err = r.str("yanked_reason", MaxYankReasonBytes)
					case "removed":
						v.Removed, err = r.boolean("removed")
					default:
						err = r.skip()
					}
					return err
				})
				ix.Versions = append(ix.Versions, v)
				return err
			})
		default:
			err = r.skip()
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return ix, r.end()
}

var infoKeys = []string{"schema_version", "name", "tag", "description", "license", "owner", "tags", "mocks"}
var mockKeys = []string{"id", "protocol", "surface"}

// parseInfo reads an info.json: at most maxInfoMocks mock summaries and
// maxInfoTags tags, decoded strictly (see strictjson.go).
func parseInfo(data []byte) (*Info, error) {
	in, err := decodeInfo(data)
	if err != nil {
		return nil, docError(infoFileName, err)
	}
	if in.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("pack: %s has unsupported schema_version %d (expected %d)", infoFileName, in.SchemaVersion, SchemaVersion)
	}
	return in, nil
}

func decodeInfo(data []byte) (*Info, error) {
	r := &jsonReader{data: data}
	in := &Info{}
	err := r.object(infoFileName, infoKeys, func(key string) (err error) {
		if r.null() {
			return nil
		}
		switch key {
		case "schema_version":
			in.SchemaVersion, err = r.schemaVersion()
		case "name":
			in.Name, err = r.str("name", maxNameBytes)
		case "tag":
			in.Tag, err = r.str("tag", maxVersionBytes)
		case "description":
			in.Description, err = r.str("description", maxDescriptionSize)
		case "license":
			in.License, err = r.str("license", maxInfoFieldBytes)
		case "owner":
			in.Owner, err = r.str("owner", maxInfoFieldBytes)
		case "tags":
			in.Tags, err = r.stringList("tags", maxInfoTags, maxInfoTagBytes, nil, 0)
		case "mocks":
			in.Mocks = []MockSummary{}
			err = r.array("mocks", maxInfoMocks, func() error {
				var m MockSummary
				err := r.object("a mock", mockKeys, func(key string) (err error) {
					if r.null() {
						return nil
					}
					switch key {
					case "id":
						m.ID, err = r.str("a mock's id", maxMockIDBytes)
					case "protocol":
						m.Protocol, err = r.str("a mock's protocol", maxProtocolBytes)
					case "surface":
						m.Surface, err = r.str("a mock's surface", maxMockSurfaceSize)
					default:
						err = r.skip()
					}
					return err
				})
				in.Mocks = append(in.Mocks, m)
				return err
			})
		default:
			err = r.skip()
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return in, r.end()
}

var manifestKeys = []string{"schema_version", "name", "tag", "entrypoint", "mockly_min_version", "footprint", "tarball"}
var endpointKeys = []string{"port", "paths", "services", "passive_ports"}
var portRangeKeys = []string{"from", "to"}
var tarballKeys = []string{"sha256", "size_bytes"}

// parseManifest reads a manifest.json: a footprint of at most
// maxFootprintProtocols protocols, maxFootprintEndpoints endpoints and
// maxFootprintSurfaces paths and services, decoded strictly (see
// strictjson.go).
func parseManifest(data []byte) (*Manifest, error) {
	m, err := decodeManifest(data)
	if err != nil {
		return nil, docError(manifestFileName, err)
	}
	if m.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("pack: %s has unsupported schema_version %d (expected %d)", manifestFileName, m.SchemaVersion, SchemaVersion)
	}
	return m, nil
}

func decodeManifest(data []byte) (*Manifest, error) {
	r := &jsonReader{data: data}
	m := &Manifest{}
	err := r.object(manifestFileName, manifestKeys, func(key string) (err error) {
		if r.null() {
			return nil
		}
		switch key {
		case "schema_version":
			m.SchemaVersion, err = r.schemaVersion()
		case "name":
			m.Name, err = r.str("name", maxNameBytes)
		case "tag":
			m.Tag, err = r.str("tag", maxVersionBytes)
		case "entrypoint":
			m.Entrypoint, err = r.str("entrypoint", maxPackPathBytes)
		case "mockly_min_version":
			m.MocklyMinVersion, err = r.str("mockly_min_version", maxVersionBytes)
		case "footprint":
			m.Footprint, err = r.footprint()
		case "tarball":
			t := &TarballInfo{}
			m.Tarball = t
			err = r.object("tarball", tarballKeys, func(key string) (err error) {
				if r.null() {
					return nil
				}
				switch key {
				case "sha256":
					t.SHA256, err = r.str("the tarball's sha256", maxDigestBytes)
				case "size_bytes":
					t.SizeBytes, err = r.integer("the tarball's size_bytes")
				default:
					err = r.skip()
				}
				return err
			})
		default:
			err = r.skip()
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return m, r.end()
}

// footprint reads a manifest's footprint object. Protocol names are data,
// not field names: any is accepted, but (as for every object) not twice, and
// not in two letter cases.
func (r *jsonReader) footprint() (Footprint, error) {
	fp := Footprint{}
	endpoints, surfaces := 0, 0
	err := r.object("footprint", nil, func(protocol string) error {
		if len(protocol) > maxProtocolBytes {
			return fmt.Errorf("the footprint names a protocol longer than %d bytes", maxProtocolBytes)
		}
		if r.null() {
			fp[protocol] = nil
			return nil
		}
		eps := []Endpoint{}
		err := r.array("the footprint of "+protocol, maxFootprintEndpoints, func() error {
			if endpoints >= maxFootprintEndpoints {
				return fmt.Errorf("the footprint has more than %d endpoints", maxFootprintEndpoints)
			}
			endpoints++
			var ep Endpoint
			err := r.object("an endpoint", endpointKeys, func(key string) (err error) {
				if r.null() {
					return nil
				}
				switch key {
				case "port":
					n, err := r.integer("a port")
					if err != nil {
						return err
					}
					if n < math.MinInt32 || n > math.MaxInt32 {
						return fmt.Errorf("the port %d is out of range", n)
					}
					ep.Port = int(n) // within int32: checked above
				case "passive_ports":
					ep.PassivePorts, err = r.portRange()
				case "paths":
					ep.Paths, err = r.stringList("paths", maxFootprintSurfaces, maxSurfaceBytes, &surfaces, maxFootprintSurfaces)
				case "services":
					ep.Services, err = r.stringList("services", maxFootprintSurfaces, maxSurfaceBytes, &surfaces, maxFootprintSurfaces)
				default:
					err = r.skip()
				}
				return err
			})
			eps = append(eps, ep)
			return err
		})
		fp[protocol] = eps
		return err
	})
	return fp, err
}

// portRange reads an endpoint's passive_ports: {"from": <port>, "to": <port>},
// both required, within the port space and in order.
func (r *jsonReader) portRange() (*PortRange, error) {
	var pr PortRange
	seen := 0
	err := r.object("passive_ports", portRangeKeys, func(key string) (err error) {
		switch key {
		case "from", "to":
			seen++
			n, err := r.integer("a passive port")
			if err != nil {
				return err
			}
			if n < 1 || n > maxPort {
				return fmt.Errorf("the passive port %d is out of range (1-%d)", n, maxPort)
			}
			port := int(n) // within 1-maxPort: checked above
			if key == "from" {
				pr.From = port
			} else {
				pr.To = port
			}
		default:
			err = r.skip()
		}
		return err
	})
	switch {
	case err != nil:
		return nil, err
	case seen != 2:
		return nil, fmt.Errorf("passive_ports needs both \"from\" and \"to\"")
	case pr.From > pr.To:
		return nil, fmt.Errorf("passive_ports runs from %d down to %d", pr.From, pr.To)
	}
	return &pr, nil
}

// marshalBounded is marshalJSON for a document rebuilt from parsed content,
// refusing — before anything is rendered — one whose strings alone would
// make it larger than limit. encoding/json escapes "<", ">" and "&" to six
// bytes each, so without this a document inside its cap as received could
// be several times the cap once re-serialised.
func marshalBounded(doc string, v any, limit int, stringBytes int) ([]byte, error) {
	if stringBytes > limit {
		return nil, fmt.Errorf("%w: %s would be more than %d bytes, over the %d-byte limit", ErrInvalidPack, doc, stringBytes, limit)
	}
	return marshalJSON(v)
}

// escapedSize is the number of bytes the strings of m take in manifest.json.
func (m *Manifest) escapedSize() int {
	n := jsonEscapedLen(m.Name) + jsonEscapedLen(m.Tag) + jsonEscapedLen(m.Entrypoint) + jsonEscapedLen(m.MocklyMinVersion)
	for protocol, eps := range m.Footprint {
		n += jsonEscapedLen(protocol)
		for _, ep := range eps {
			for _, s := range ep.Paths {
				n += jsonEscapedLen(s)
			}
			for _, s := range ep.Services {
				n += jsonEscapedLen(s)
			}
		}
	}
	return n
}

// escapedSize is the number of bytes the strings of in take in info.json.
func (in *Info) escapedSize() int {
	n := jsonEscapedLen(in.Name) + jsonEscapedLen(in.Tag) + jsonEscapedLen(in.Description) + jsonEscapedLen(in.License) + jsonEscapedLen(in.Owner)
	for _, s := range in.Tags {
		n += jsonEscapedLen(s)
	}
	for _, m := range in.Mocks {
		n += jsonEscapedLen(m.ID) + jsonEscapedLen(m.Protocol) + jsonEscapedLen(m.Surface)
	}
	return n
}
