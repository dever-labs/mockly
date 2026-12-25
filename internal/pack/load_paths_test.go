package pack_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/configgen"
	"github.com/dever-labs/mockly/internal/pack"
)

func openAPISpec(route string) string {
	return "openapi: 3.0.0\ninfo: {title: t, version: \"1\"}\npaths:\n  " + route + ":\n    get:\n      operationId: op\n      responses:\n        \"200\": {description: ok}\n"
}

func asyncAPISpec(topic string) string {
	return "asyncapi: 3.0.0\ninfo: {title: t, version: 1.0.0}\nservers:\n  broker: {host: \"k.example:9092\", protocol: kafka}\n" +
		"channels:\n  ch:\n    address: " + topic + "\n    servers:\n      - $ref: '#/servers/broker'\n" +
		"    messages:\n      msg:\n        payload: {type: object, properties: {id: {type: string}}}\n" +
		"operations:\n  send:\n    action: send\n    channel:\n      $ref: '#/channels/ch'\n"
}

func protoSpec(service string) string {
	return "syntax = \"proto3\";\npackage p.v1;\nservice " + service + " {\n  rpc Get (Req) returns (Rep);\n}\nmessage Req { string id = 1; }\nmessage Rep { string id = 1; }\n"
}

// nestedPack writes files as an extracted pack whose entrypoint is
// conf/mockly.yaml.
func nestedPack(t *testing.T, files map[string]string) *pack.CachedPack {
	t.Helper()
	p := cachedPack(t, files)
	p.Manifest.Entrypoint = "conf/mockly.yaml"
	return p
}

// asLocalConfig loads the pack's entrypoint the way `mockly start -c` loads a
// local config: config.Load, then spec references resolved against the
// config file's directory.
func asLocalConfig(t *testing.T, p *pack.CachedPack) *config.Config {
	t.Helper()
	cfg, err := config.Load(p.EntrypointPath())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := configgen.Resolve(cfg, filepath.Dir(p.EntrypointPath())); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// describeConfig renders what a loaded config serves: its protocols, and the
// content of every HTTP body read from a file.
func describeConfig(t *testing.T, cfg *config.Config) string {
	t.Helper()
	out, err := json.MarshalIndent(cfg.Protocols, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if h := cfg.Protocols.HTTP; h != nil {
		for _, m := range h.Mocks {
			body, _, err := m.Response.Body.Resolve()
			if err != nil {
				t.Fatalf("mock %s: %v", m.ID, err)
			}
			s += "\nbody of " + m.ID + ": " + body
		}
	}
	return s
}

// TestPackFileRefsResolveFromTheEntrypointsDirectory: a config must mean the
// same in a pack as it does under `mockly start -c`, wherever in the pack it
// lives. References used to be resolved against the pack root instead, so
// with entrypoint conf/mockly.yaml, "spec.yaml" named <root>/spec.yaml in the
// pack but conf/spec.yaml locally. Each pack here has the right file next to
// the entrypoint and a different one of the same name at the pack root.
func TestPackFileRefsResolveFromTheEntrypointsDirectory(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"openapi": {
			"conf/mockly.yaml": "protocols:\n  http:\n    enabled: true\n    port: 8080\n    openapi: spec.yaml\n",
			"conf/spec.yaml":   openAPISpec("/nested"),
			"spec.yaml":        openAPISpec("/root"),
		},
		"openapi in a subdirectory": {
			"conf/mockly.yaml":    "protocols:\n  http:\n    enabled: true\n    port: 8080\n    openapi: ./api/spec.yaml\n",
			"conf/api/spec.yaml":  openAPISpec("/nested"),
			"api/spec.yaml":       openAPISpec("/root"),
			"conf/api/unused.txt": "x",
		},
		"openapi elsewhere in the pack": {
			"conf/mockly.yaml":      "protocols:\n  http:\n    enabled: true\n    port: 8080\n    openapi: ../shared/spec.yaml\n",
			"shared/spec.yaml":      openAPISpec("/nested"),
			"conf/shared/spec.yaml": openAPISpec("/root"),
		},
		"asyncapi": {
			"conf/mockly.yaml": "protocols:\n  kafka:\n    enabled: true\n    port: 9092\n    asyncapi: events.yaml\n",
			"conf/events.yaml": asyncAPISpec("nested.topic"),
			"events.yaml":      asyncAPISpec("root.topic"),
		},
		"proto": {
			"conf/mockly.yaml": "protocols:\n  grpc:\n    enabled: true\n    port: 50051\n    services:\n      - proto: svc.proto\n",
			"conf/svc.proto":   protoSpec("Nested"),
			"svc.proto":        protoSpec("Root"),
		},
		"http body file": {
			"conf/mockly.yaml": "protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n      - id: f\n        request: {method: GET, path: /f}\n" +
				"        response:\n          status: 200\n          body: {file: fixtures/a.json}\n",
			"conf/fixtures/a.json": `{"from":"nested"}`,
			"fixtures/a.json":      `{"from":"root"}`,
		},
		"http body dir": {
			"conf/mockly.yaml": "protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n      - id: d\n        request: {method: GET, path: /site}\n" +
				"        response:\n          status: 200\n          body: {dir: site}\n",
			"conf/site/nested.html": "nested",
			"site/root.html":        "root",
		},
		"spec named by an included file": {
			"conf/mockly.yaml":     "include: [\"more/*.yaml\"]\nprotocols:\n  http:\n    enabled: true\n    port: 8080\n",
			"conf/more/extra.yaml": "protocols:\n  kafka:\n    enabled: true\n    port: 9092\n    asyncapi: events.yaml\n",
			"conf/events.yaml":     asyncAPISpec("nested.topic"),
			"events.yaml":          asyncAPISpec("root.topic"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := nestedPack(t, files)
			got, _, err := pack.LoadPackConfig(p, "t")
			if err != nil {
				t.Fatalf("LoadPackConfig: %v", err)
			}
			want := asLocalConfig(t, p)
			gotJSON, wantJSON := describeConfig(t, got), describeConfig(t, want)
			if string(gotJSON) != string(wantJSON) {
				t.Fatalf("the pack loads differently from the same config run locally\n in the pack:\n%s\n locally:\n%s", gotJSON, wantJSON)
			}
			if strings.Contains(string(gotJSON), "root") {
				t.Fatalf("the file at the pack root was used:\n%s", gotJSON)
			}
			if !strings.Contains(string(gotJSON), "ested") {
				t.Fatalf("nothing came from the referenced file:\n%s", gotJSON)
			}
		})
	}
}

// TestPackTLSFilesResolveFromTheEntrypointsDirectory: a local config's TLS
// paths are relative to the working directory, which means nothing for a
// pack; they follow the rule of every other reference.
func TestPackTLSFilesResolveFromTheEntrypointsDirectory(t *testing.T) {
	p := nestedPack(t, map[string]string{
		"conf/mockly.yaml": "protocols:\n  http:\n    enabled: true\n    port: 8443\n" +
			"    tls: {enabled: true, cert_file: certs/server.crt, key_file: ../keys/server.key}\n",
		"conf/certs/server.crt": "nested cert",
		"certs/server.crt":      "root cert",
		"keys/server.key":       "key",
	})
	cfg, _, err := pack.LoadPackConfig(p, "t")
	if err != nil {
		t.Fatal(err)
	}
	tls := cfg.Protocols.HTTP.TLS
	if want := filepath.Join(p.Dir, "conf", "certs", "server.crt"); tls.CertFile != want {
		t.Errorf("cert_file = %s, want %s", tls.CertFile, want)
	}
	if want := filepath.Join(p.Dir, "keys", "server.key"); tls.KeyFile != want {
		t.Errorf("key_file = %s, want %s", tls.KeyFile, want)
	}
}

// TestPackFileRefsStayInsideThePack: relative to the entrypoint's directory,
// but never out of the pack root — lexically or through a symlink.
func TestPackFileRefsStayInsideThePack(t *testing.T) {
	outsideDir := t.TempDir()
	writeFile(t, filepath.Join(outsideDir, "spec.yaml"), openAPISpec("/outside"))
	writeFile(t, filepath.Join(outsideDir, "server.crt"), "cert")
	writeFile(t, filepath.Join(outsideDir, "server.key"), "key")

	httpWith := func(setting string) string {
		return "protocols:\n  http:\n    enabled: true\n    port: 8080\n    " + setting + "\n"
	}
	tlsWith := func(cert, key string) string {
		return httpWith("tls: {enabled: true, cert_file: " + cert + ", key_file: " + key + "}")
	}
	type link struct{ name, target string }
	for name, tc := range map[string]struct {
		entry string
		files map[string]string
		links []link
		want  string
	}{
		"openapi climbing out of the pack": {
			entry: httpWith("openapi: ../../spec.yaml"), want: "must be a relative path inside the pack",
		},
		"openapi climbing out and back in": {
			entry: httpWith("openapi: ../../x/conf/spec.yaml"), files: map[string]string{"conf/spec.yaml": openAPISpec("/a")},
			want: "must be a relative path inside the pack",
		},
		"absolute openapi": {
			entry: httpWith("openapi: " + filepath.ToSlash(filepath.Join(outsideDir, "spec.yaml"))), want: "must be a relative path inside the pack",
		},
		"asyncapi climbing out of the pack": {
			entry: "protocols:\n  kafka:\n    enabled: true\n    port: 9092\n    asyncapi: ../../events.yaml\n", want: "must be a relative path inside the pack",
		},
		"proto climbing out of the pack": {
			entry: "protocols:\n  grpc:\n    enabled: true\n    port: 50051\n    services:\n      - proto: ../../svc.proto\n", want: "must be a relative path inside the pack",
		},
		"tls climbing out of the pack": {
			entry: tlsWith("../../server.crt", "../../server.key"), want: "must be a relative path inside the pack",
		},
		"absolute tls": {
			entry: tlsWith(filepath.ToSlash(filepath.Join(outsideDir, "server.crt")), filepath.ToSlash(filepath.Join(outsideDir, "server.key"))),
			want:  "must be a relative path inside the pack",
		},
		"openapi at the pack root, not next to the entrypoint": {
			entry: httpWith("openapi: spec.yaml"), files: map[string]string{"spec.yaml": openAPISpec("/root")},
			want: "no file conf/spec.yaml in it",
		},
		"tls not bundled": {
			entry: tlsWith("server.crt", "server.key"), want: "is not bundled in the pack",
		},
		"openapi that is a symlink out of the pack": {
			entry: httpWith("openapi: spec.yaml"), links: []link{{"conf/spec.yaml", filepath.Join(outsideDir, "spec.yaml")}},
			want: "symbolic link",
		},
		"openapi through a symlinked directory": {
			entry: httpWith("openapi: api/spec.yaml"), links: []link{{"conf/api", outsideDir}},
			want: "symbolic link",
		},
		"tls through a symlinked directory": {
			entry: tlsWith("certs/server.crt", "certs/server.key"), links: []link{{"conf/certs", outsideDir}},
			want: "symbolic link",
		},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{"conf/mockly.yaml": tc.entry}
			for k, v := range tc.files {
				files[k] = v
			}
			p := nestedPack(t, files)
			for _, l := range tc.links {
				if runtime.GOOS == "windows" {
					t.Skip("symlinks need privileges on Windows")
				}
				if err := os.Symlink(l.target, filepath.Join(p.Dir, filepath.FromSlash(l.name))); err != nil {
					t.Fatal(err)
				}
			}
			_, _, err := pack.LoadPackConfig(p, "reg.example/team/a:1.0.0")
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "reg.example/team/a:1.0.0") {
				t.Fatalf("err = %v, want the pack named and %q", err, tc.want)
			}
		})
	}
}

// TestBuildResolvesRefsFromANestedEntrypoint: `mockly pack` describes and
// checks the pack with the same resolution its consumers get.
func TestBuildResolvesRefsFromANestedEntrypoint(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	entry := "protocols:\n  http:\n    enabled: true\n    port: 8080\n    openapi: spec.yaml\n"
	ref := mustRef(t, "reg.example/team/api:1.0.0")

	src := packSource(t, map[string]string{
		"pack.yaml":        "description: d\nentrypoint: conf/mockly.yaml\ninclude: [\"conf/spec.yaml\", \"spec.yaml\"]\n",
		"conf/mockly.yaml": entry,
		"conf/spec.yaml":   openAPISpec("/nested"),
		"spec.yaml":        openAPISpec("/root"),
	})
	res, err := pack.Build(src, ref, pack.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	eps := res.Manifest.Footprint["http"]
	if len(eps) != 1 || len(eps[0].Paths) != 1 || eps[0].Paths[0] != "/nested" {
		t.Fatalf("footprint = %+v, want the paths of conf/spec.yaml", res.Manifest.Footprint)
	}
	if _, err := pack.CheckLoadable(res.TarballPath); err != nil {
		t.Fatalf("CheckLoadable: %v", err)
	}

	// Only the file at the root bundled: what the config names is missing.
	src = packSource(t, map[string]string{
		"pack.yaml":        "description: d\nentrypoint: conf/mockly.yaml\ninclude: [\"spec.yaml\"]\n",
		"conf/mockly.yaml": entry,
		"conf/spec.yaml":   openAPISpec("/nested"),
		"spec.yaml":        openAPISpec("/root"),
	})
	if _, err := pack.Build(src, ref, pack.BuildOptions{}); err == nil || !strings.Contains(err.Error(), "no file conf/spec.yaml in it") {
		t.Fatalf("err = %v, want the unbundled conf/spec.yaml reported", err)
	}
}
