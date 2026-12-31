defmodule Mockly.Testcontainers.PacksTest do
  @moduledoc """
  The pack options' effect on the `%Testcontainers.Container{}` that
  `ContainerBuilder.build/1` produces — without starting Docker.
  """

  use ExUnit.Case, async: true

  alias Mockly.Testcontainers.Container
  alias Mockly.Testcontainers.RegistryTokens
  alias Testcontainers.ContainerBuilder

  defp config_contents(built) do
    Enum.find_value(built.copy_to, fn
      %{"target" => "/config/mockly.yaml", "contents" => c} -> c
      _ -> nil
    end)
  end

  test "packs are appended to the default config" do
    built =
      Container.new()
      |> Container.with_packs(["localhost:5000/acme/pay:^1.0.0", ~s(team/o"neil)])
      |> ContainerBuilder.build()

    assert config_contents(built) ==
             Container.new().config_yaml <>
               ~s(packs:\n  - ref: "localhost:5000/acme/pay:^1.0.0"\n  - ref: "team/o\\"neil"\n)

    assert built.cmd == ["start", "-c", "/config/mockly.yaml"]
    assert built.environment == %{}
  end

  test "packs are appended to an inline config in either order" do
    want = ~s(protocols: {}\npacks:\n  - ref: "a/b:1.0.0"\n)

    for config <- [
          Container.new()
          |> Container.with_packs(["a/b:1.0.0"])
          |> Container.with_inline_config("protocols: {}"),
          Container.new()
          |> Container.with_inline_config("protocols: {}")
          |> Container.with_packs(["a/b:1.0.0"])
        ] do
      assert config |> ContainerBuilder.build() |> config_contents() == want
    end
  end

  test "an existing lock file is copied next to the config, a missing one raises" do
    path = Path.join(System.tmp_dir!(), "mockly-ex-#{System.unique_integer([:positive])}.lock")
    File.write!(path, "version: 1\nend: true\n")
    on_exit(fn -> File.rm(path) end)

    built = Container.new() |> Container.with_lock_file(path) |> ContainerBuilder.build()

    assert %{"target" => "/config/mockly.lock", "contents" => "version: 1\nend: true\n"} in built.copy_to

    missing = path <> ".nope"
    config = Container.new() |> Container.with_lock_file(missing)
    error = assert_raise ArgumentError, fn -> ContainerBuilder.build(config) end
    assert error.message == "lockFile #{missing} does not exist"
  end

  test "packs with an inline config that has its own packs: block raise when building" do
    config =
      Container.new()
      |> Container.with_inline_config("protocols: {}\npacks:\n  - ref: x/y:1.0.0\n")
      |> Container.with_packs(["a/b:1.0.0"])

    error = assert_raise ArgumentError, fn -> ContainerBuilder.build(config) end
    assert error.message =~ "already has a top-level packs: block"

    yaml = "packs:\n  - ref: x/y:1.0.0\n"

    assert Container.new()
           |> Container.with_inline_config(yaml)
           |> ContainerBuilder.build()
           |> config_contents() == yaml
  end

  test "flags, tokens, the cache dir and extra ports reach the container" do
    config =
      Container.new()
      |> Container.with_frozen_lockfile()
      |> Container.with_offline()
      |> Container.with_offline()
      |> Container.with_registry_token("localhost:5055", "tok")
      |> Container.with_cache_dir("/host/cache")
      |> Container.with_exposed_port(8080)

    built = ContainerBuilder.build(config)

    assert built.cmd == [
             "start",
             "-c",
             "/config/mockly.yaml",
             "--frozen-lockfile",
             "--offline"
           ]

    assert built.environment["MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"] == "tok"
    assert built.environment["MOCKLY_CACHE_DIR"] == "/cache"

    assert %{host_src: "/host/cache", container_dest: "/cache", options: "rw"} in built.bind_mounts

    assert {8080, nil} in built.exposed_ports
    refute inspect(config) =~ "tok"
  end

  test "deny-yanked adds its flag" do
    built = Container.new() |> Container.with_deny_yanked() |> ContainerBuilder.build()
    assert built.cmd == ["start", "-c", "/config/mockly.yaml", "--deny-yanked"]
  end

  test "deny-yanked with offline raises when building" do
    config = Container.new() |> Container.with_offline() |> Container.with_deny_yanked()

    error = assert_raise ArgumentError, fn -> ContainerBuilder.build(config) end
    assert error.message =~ "can't be combined with with_offline/1"
  end

  test "an invalid registry host raises, naming the host and not the token" do
    error =
      assert_raise ArgumentError, fn ->
        Container.new() |> Container.with_registry_token("bad host", "s3cr3t")
      end

    assert error.message =~ "bad host"
    refute error.message =~ "s3cr3t"
  end

  test "env_var_name/1 matches mockly" do
    for {host, want} <- [
          {"mockly-packs.dever.dk", "MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK"},
          {"mockly-registry.acme.internal:5000",
           "MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL___5000"},
          {"localhost:5055", "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"},
          {"LocalHost.:05055", "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"},
          {"packs-acme.com", "MOCKLY_REGISTRY_TOKEN_PACKS__ACME_COM"},
          {"127.0.0.1:5000", "MOCKLY_REGISTRY_TOKEN_127_0_0_1___5000"},
          {"[::1]:5000", "MOCKLY_REGISTRY_TOKEN__00000000000000000000000000000001___5000"},
          {"[::ffff:1.2.3.4]", "MOCKLY_REGISTRY_TOKEN__00000000000000000000FFFF01020304"}
        ] do
      assert RegistryTokens.env_var_name(host) == {:ok, want}, host
    end

    for bad <- [
          "",
          "bad host",
          "-x.com",
          "x.com:",
          "x.com:0",
          "x.com:70000",
          "[::1",
          "[1.2.3.4]",
          "a_b.com"
        ] do
      assert {:error, _} = RegistryTokens.env_var_name(bad), bad
    end
  end

  test "pack entries are written with their remaps and allow list" do
    built =
      Container.new()
      |> Container.with_inline_config("protocols: {}")
      |> Container.with_packs(["a/plain:1.0.0", [ref: "team/o'neil:1.0.0", port_offset: 5]])
      |> Container.with_pack("localhost:5000/acme/hooks:1.0.0",
        port_offset: 100,
        path_prefix: "/hooks",
        allow: ["webhooks", "local-network"]
      )
      |> ContainerBuilder.build()

    assert config_contents(built) ==
             "protocols: {}\npacks:\n" <>
               ~s(  - ref: "a/plain:1.0.0"\n) <>
               ~s(  - ref: "team/o'neil:1.0.0"\n    port_offset: 5\n) <>
               ~s(  - ref: "localhost:5000/acme/hooks:1.0.0"\n    path_prefix: "/hooks"\n) <>
               ~s(    port_offset: 100\n    allow: ["webhooks", "local-network"]\n)
  end

  test "with_packs takes a single entry as a keyword list" do
    built =
      Container.new()
      |> Container.with_inline_config("protocols: {}")
      |> Container.with_packs(ref: "a/b", port_offset: 1)
      |> ContainerBuilder.build()

    assert config_contents(built) ==
             ~s(protocols: {}\npacks:\n  - ref: "a/b"\n    port_offset: 1\n)

    assert_raise ArgumentError, ~r/a pack entry is a reference string/, fn ->
      Container.with_packs(Container.new(), [42])
    end
  end

  test "an entry mockly would refuse raises" do
    for {opts, want} <- [
          {[port_offset: -1], "port_offset -1 is out of range"},
          {[port_offset: 65535], "port_offset 65535 is out of range"},
          {[path_prefix: "orders"], "path_prefix"},
          {[path_prefix: "/orders/"], "path_prefix"},
          {[path_prefix: "/a//b"], "path_prefix"},
          {[path_prefix: "/a/.."], "path_prefix"},
          {[path_prefix: "/{id}"], "path_prefix"},
          {[path_prefix: "/orders\n"], "path_prefix"},
          {[allow: ["webhook"]], ~s(unknown capability "webhook")},
          {[allow: ["local-network"]], "needs"},
          {[prefix: "/x"], "unknown key"}
        ] do
      error =
        assert_raise ArgumentError, fn -> Container.with_pack(Container.new(), "a/b", opts) end

      assert error.message =~ want
    end

    assert_raise ArgumentError, ~r/ref must not be empty/, fn ->
      Container.with_packs(Container.new(), [" "])
    end

    Container.with_pack(Container.new(), "a/b",
      port_offset: 65534,
      path_prefix: "/api/v2.1~x_y-z",
      allow: ["snmp-traps", "local-network", "global-faults"]
    )

    # Duplicates are fine, as in mockly.
    Container.with_pack(Container.new(), "a/b", allow: ["webhooks", "webhooks"])
  end

  # The cases of mockly's own reference tests (internal/pack/ref_test.go) that decide the id.
  test "pack_id mirrors mockly" do
    for {ref, want} <- [
          {"payments-team/payments-api", "mockly-packs.dever.dk/payments-team/payments-api"},
          {"payments-team/payments-api:2.3.0",
           "mockly-packs.dever.dk/payments-team/payments-api"},
          {"mockly-registry.acme.internal/payments-team/payments-api:^2.3.0",
           "mockly-registry.acme.internal/payments-team/payments-api"},
          {"localhost:5000/ns/name:1.0.0", "localhost:5000/ns/name"},
          {"localhost/ns/name", "localhost/ns/name"},
          {"acme.example/a/b:~1.4.0", "acme.example/a/b"},
          {"a.io/ns/name:latest", "a.io/ns/name"},
          {"a.io/ns/name:1.2.3-rc.1", "a.io/ns/name"},
          {"a.io/my.ns/my-name_v2", "a.io/my.ns/my-name_v2"},
          {"[::1]:5000/ns/name:1.0.0", "[::1]:5000/ns/name"},
          {"  acme/api:^1.0.0  ", "mockly-packs.dever.dk/acme/api"},
          {"[::1]/ns/n", "[::1]/ns/n"},
          {"a/b#frag", "mockly-packs.dever.dk/a/b"},
          {"A.Example.COM/ns/name:1.0.0", "A.Example.COM/ns/name"}
        ] do
      assert Container.pack_id(ref) == {:ok, want}, ref
    end

    for ref <- [
          "",
          "   ",
          "just-a-name",
          "a.io/too/many/segments",
          "a.io/ns/name:",
          "a.io/UPPER/name",
          "a.io/ns/Name",
          "a.io/ns/-bad",
          "a.io/ns/bad-",
          "acme/api\n:1.0.0"
        ] do
      assert {:error, _} = Container.pack_id(ref), inspect(ref)
    end

    assert Container.pack_id("team/api", "packs.acme.internal") ==
             {:ok, "packs.acme.internal/team/api"}

    assert Mockly.Testcontainers.Pack.pack_id!("acme/api") == "mockly-packs.dever.dk/acme/api"
  end
end
