package testcontainersmockly

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	mocklydriver "github.com/dever-labs/mockly/clients/go"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
)

func renderedConfig(t *testing.T, req *testcontainers.GenericContainerRequest) string {
	t.Helper()
	for _, f := range req.Files {
		if f.ContainerFilePath == ContainerConfigPath {
			data, err := io.ReadAll(f.Reader)
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
	}
	t.Fatal("no config file")
	return ""
}

func TestWithPacks_AppendsPacksToDefaultConfig(t *testing.T) {
	req := defaultContainerRequest()
	WithPacks("localhost:5000/acme/pay:^1.0.0", "team/o'neil")(&req)
	got := renderedConfig(t, &req)
	want := defaultConfig + "packs:\n  - ref: 'localhost:5000/acme/pay:^1.0.0'\n  - ref: 'team/o''neil'\n"
	if got != want {
		t.Errorf("config =\n%s\nwant\n%s", got, want)
	}
}

func TestWithPacks_AndInlineConfigInEitherOrder(t *testing.T) {
	for _, order := range [][]Option{
		{WithPacks("a/b:1.0.0"), WithInlineConfig("protocols: {}")},
		{WithInlineConfig("protocols: {}"), WithPacks("a/b:1.0.0")},
	} {
		req := defaultContainerRequest()
		for _, o := range order {
			o(&req)
		}
		if got := renderedConfig(t, &req); got != "protocols: {}\npacks:\n  - ref: 'a/b:1.0.0'\n" {
			t.Errorf("config = %q", got)
		}
	}
}

func TestWithPacks_AndAnInlineConfigWithPacksFailRun(t *testing.T) {
	for _, order := range [][]Option{
		{WithPacks("a/b:1.0.0"), WithInlineConfig("protocols: {}\npacks:\n  - ref: x/y:1.0.0\n")},
		{WithInlineConfig("packs: [{ref: x/y:1.0.0}]"), WithPacks("a/b:1.0.0")},
	} {
		_, err := Run(context.Background(), order...)
		if err == nil || !strings.Contains(err.Error(), "already has a top-level packs: block") {
			t.Errorf("Run error = %v", err)
		}
	}
	req := defaultContainerRequest()
	WithInlineConfig("packs:\n  - ref: x/y:1.0.0\n")(&req) // alone: kept as is
	if err := checkRequest(&req); err != nil {
		t.Errorf("checkRequest = %v", err)
	}
}

func TestWithLockFile_MissingFailsRun(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "missing.lock")
	_, err := Run(context.Background(), WithLockFile(lock))
	if err == nil || !strings.Contains(err.Error(), "lockFile "+lock+" does not exist") {
		t.Errorf("Run error = %v", err)
	}
}

func TestWithLockFile_CopiesTheLock(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "mockly.lock")
	req := defaultContainerRequest()
	if err := os.WriteFile(lock, []byte("version: 1\nend: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	WithLockFile(lock)(&req)
	WithInlineConfig("x: 1")(&req) // keeps the lock
	var found bool
	for _, f := range req.Files {
		if f.ContainerFilePath == ContainerLockPath {
			found = f.HostFilePath == lock && f.FileMode == 0o644
		}
	}
	if !found {
		t.Errorf("lock file not copied: %+v", req.Files)
	}
}

func TestWithFrozenLockfileAndOffline_AddFlagsOnce(t *testing.T) {
	req := defaultContainerRequest()
	WithFrozenLockfile()(&req)
	WithOffline()(&req)
	WithOffline()(&req)
	want := []string{"start", "-c", ContainerConfigPath, "--frozen-lockfile", "--offline"}
	if !reflect.DeepEqual(req.Cmd, want) {
		t.Errorf("Cmd = %v, want %v", req.Cmd, want)
	}
	req = defaultContainerRequest()
	WithDenyYanked()(&req)
	WithDenyYanked()(&req)
	if want := []string{"start", "-c", ContainerConfigPath, "--deny-yanked"}; !reflect.DeepEqual(req.Cmd, want) {
		t.Errorf("Cmd = %v, want %v", req.Cmd, want)
	}
}

func TestWithDenyYankedAndOffline_FailRun(t *testing.T) {
	_, err := Run(context.Background(), WithOffline(), WithDenyYanked())
	if err == nil || !strings.Contains(err.Error(), "can't be combined with WithOffline") {
		t.Errorf("Run error = %v", err)
	}
}

func TestWithRegistryTokens_SetsEnv(t *testing.T) {
	req := defaultContainerRequest()
	WithRegistryTokens(map[string]string{"localhost:5055": "tok", "mockly-packs.dever.dk": "tok2"})(&req)
	if req.Env["MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"] != "tok" || req.Env["MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK"] != "tok2" {
		t.Errorf("Env = %v", req.Env)
	}
	if strings.Contains(strings.Join(req.Cmd, " ")+renderedConfig(t, &req), "tok") {
		t.Error("token in command or config")
	}
}

func TestWithRegistryTokens_InvalidHostFailsRunWithoutToken(t *testing.T) {
	_, err := Run(context.Background(), WithRegistryTokens(map[string]string{"bad host": "s3cr3t"}))
	if err == nil || strings.Contains(err.Error(), "s3cr3t") || !strings.Contains(err.Error(), "bad host") {
		t.Errorf("Run error = %v", err)
	}
}

func TestWithRegistryTokens_SameRegistryTwiceFailsRun(t *testing.T) {
	for _, opts := range [][]Option{
		{WithRegistryTokens(map[string]string{"localhost:5000": "a", "LocalHost:05000": "s3cr3t"})},
		{WithRegistryTokens(map[string]string{"localhost:5000": "a"}), WithRegistryTokens(map[string]string{"LOCALHOST:5000": "s3cr3t"})},
	} {
		_, err := Run(context.Background(), opts...)
		if err == nil || !strings.Contains(err.Error(), "same registry") || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("Run error = %v", err)
		}
	}
	req := defaultContainerRequest() // the same host again just replaces its token
	WithRegistryTokens(map[string]string{"localhost:5000": "a"})(&req)
	WithRegistryTokens(map[string]string{"localhost:5000": "b"})(&req)
	if err := checkRequest(&req); err != nil || req.Env["MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000"] != "b" {
		t.Errorf("checkRequest = %v, env %v", err, req.Env)
	}
}

func TestWithCacheDir_MountsAndSetsEnv(t *testing.T) {
	req := defaultContainerRequest()
	var prevCalled bool
	req.HostConfigModifier = func(*container.HostConfig) { prevCalled = true }
	WithCacheDir("/host/cache")(&req)
	if req.Env["MOCKLY_CACHE_DIR"] != ContainerCacheDir {
		t.Errorf("Env = %v", req.Env)
	}
	hc := &container.HostConfig{}
	req.HostConfigModifier(hc)
	if !prevCalled || !reflect.DeepEqual(hc.Binds, []string{"/host/cache:" + ContainerCacheDir}) {
		t.Errorf("prev called %v, binds %v", prevCalled, hc.Binds)
	}
}

func TestWithCacheDir_ResolvesARelativeDir(t *testing.T) {
	req := defaultContainerRequest()
	WithCacheDir("cache")(&req)
	hc := &container.HostConfig{}
	req.HostConfigModifier(hc)
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Join(wd, "cache") + ":" + ContainerCacheDir}; !reflect.DeepEqual(hc.Binds, want) {
		t.Errorf("binds %v, want %v", hc.Binds, want)
	}
}

func TestWithExposedPorts(t *testing.T) {
	req := defaultContainerRequest()
	WithExposedPorts("8080/tcp")(&req)
	if !reflect.DeepEqual(req.ExposedPorts, []string{HTTPPort, APIPort, "8080/tcp"}) {
		t.Errorf("ExposedPorts = %v", req.ExposedPorts)
	}
}

func TestWithPackEntries_WritesRemapsAndAllow(t *testing.T) {
	req := defaultContainerRequest()
	WithPacks("a/plain:1.0.0")(&req)
	WithPackEntries(mocklydriver.PackEntry{
		Ref: "localhost:5000/acme/hooks:1.0.0", PortOffset: 100, PathPrefix: "/hooks",
		Allow: []string{mocklydriver.AllowWebhooks, mocklydriver.AllowLocalNetwork},
	}, mocklydriver.PackEntry{Ref: "team/o'neil"})(&req)
	got := renderedConfig(t, &req)
	want := defaultConfig + "packs:\n" +
		"  - ref: 'a/plain:1.0.0'\n" +
		"  - ref: 'localhost:5000/acme/hooks:1.0.0'\n" +
		"    path_prefix: '/hooks'\n" +
		"    port_offset: 100\n" +
		"    allow: ['webhooks', 'local-network']\n" +
		"  - ref: 'team/o''neil'\n"
	if got != want {
		t.Errorf("config =\n%s\nwant\n%s", got, want)
	}
}

func TestWithPackEntries_InvalidEntryFailsRun(t *testing.T) {
	for _, e := range []mocklydriver.PackEntry{
		{Ref: "a/b", PortOffset: 65535},
		{Ref: "a/b", PathPrefix: "/x/"},
		{Ref: "a/b", Allow: []string{"local-network"}},
		{Ref: " "},
	} {
		_, err := Run(context.Background(), WithPackEntries(e))
		if err == nil {
			t.Errorf("Run(%+v) succeeded", e)
		}
	}
}

func TestWithPacks_EmptyRefFailsRun(t *testing.T) {
	if _, err := Run(context.Background(), WithPacks("")); err == nil || !strings.Contains(err.Error(), "ref must not be empty") {
		t.Errorf("Run error = %v", err)
	}
}

func TestPackID_IgnoresTheHostsDefaultRegistryEnv(t *testing.T) {
	t.Setenv("MOCKLY_DEFAULT_REGISTRY_HOST", "packs.acme.internal")
	if got, err := PackID("acme/api:^1.0.0"); err != nil || got != "mockly-packs.dever.dk/acme/api" {
		t.Errorf("PackID = %q, %v", got, err)
	}
	if got, _ := PackID("registry.example.com/acme/api:1.2.0"); got != "registry.example.com/acme/api" {
		t.Errorf("PackID = %q", got)
	}
}
