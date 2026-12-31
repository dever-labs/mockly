defmodule Mockly.Testcontainers.Container do
  @moduledoc """
  A `Testcontainers` module that runs Mockly (`ghcr.io/dever-labs/mockly:latest`)
  in a Docker container, waits for the management API to become ready, and
  exposes the host/port needed to reach both the mocked protocol port and the
  management API.

  Mirrors the `Testcontainers.RedisContainer`/`Testcontainers.MinioContainer`
  pattern from upstream `testcontainers-elixir`: build a config struct with
  `new/0` and `with_*/2` helpers, then pass it to `Testcontainers.start_container/1`.

  ## Example

      {:ok, _} = Testcontainers.start_link()

      config = Mockly.Testcontainers.Container.new()
      {:ok, container} = Testcontainers.start_container(config)

      http_base = Mockly.Testcontainers.Container.http_base_url(container)
      api_base = Mockly.Testcontainers.Container.api_base_url(container)

      Testcontainers.stop_container(container.container_id)
  """

  alias Testcontainers.Container
  alias Testcontainers.ContainerBuilder
  alias Testcontainers.HttpWaitStrategy
  alias Mockly.Testcontainers.Container, as: MocklyContainer
  alias Mockly.Testcontainers.Pack
  alias Mockly.Testcontainers.RegistryTokens

  @default_image "ghcr.io/dever-labs/mockly:latest"
  @http_port 8090
  @api_port 9091
  @default_wait_timeout 60_000
  @config_path "/config/mockly.yaml"
  @lock_path "/config/mockly.lock"
  @cache_dir "/cache"

  @default_config """
  mockly:
    api:
      port: #{@api_port}
  protocols:
    http:
      enabled: true
      port: #{@http_port}
  """

  @type t :: %__MODULE__{}

  @enforce_keys [:image, :wait_timeout]
  # The environment holds registry tokens: keep it out of inspect output.
  @derive {Inspect, except: [:environment]}
  defstruct [
    :image,
    :wait_timeout,
    config_yaml: @default_config,
    check_image: ~r/^ghcr\.io\/dever-labs\/mockly(:.+)?$/,
    reuse: false,
    packs: [],
    lock_file: nil,
    flags: [],
    environment: %{},
    cache_dir: nil,
    exposed_ports: []
  ]

  @doc "Creates a new config struct with Mockly's default image and config."
  def new,
    do: %__MODULE__{
      image: @default_image,
      wait_timeout: @default_wait_timeout
    }

  @doc "Overrides the default Mockly image."
  def with_image(%__MODULE__{} = config, image) when is_binary(image) do
    %{config | image: image}
  end

  @doc """
  Overrides the regular expression used to validate the image before
  starting the container (see `Testcontainers.RedisContainer.with_check_image/2`
  for the same pattern upstream). Useful when pointing at a locally-built or
  differently-tagged Mockly image that wouldn't otherwise match the default.
  """
  def with_check_image(%__MODULE__{} = config, %Regex{} = check_image) do
    %{config | check_image: check_image}
  end

  @doc "Replaces the inline `mockly.yaml` config written into the container."
  def with_inline_config(%__MODULE__{} = config, yaml) when is_binary(yaml) do
    %{config | config_yaml: yaml}
  end

  @doc """
  Declares mock packs (references as in a `packs:` entry's `ref`), appended to
  the config — the default one or `with_inline_config/2`'s — as a top-level
  `packs:` block. Building the container raises when the inline config has a
  `packs:` block of its own: list every pack in one place. A pack's mocks are
  served on the ports the pack declares (plus its port offset): expose them
  with `with_exposed_port/2`.

  An item can also be a pack entry with remaps and capabilities — a keyword
  list or map with `:ref` and any of `:port_offset`, `:path_prefix` and
  `:allow` (see `Mockly.Testcontainers.Pack` and `with_pack/3`). Raises
  `ArgumentError` for an entry mockly would refuse.
  """
  def with_packs(%__MODULE__{} = config, refs) when is_list(refs) do
    # A single entry given as a keyword list (with_packs(config, ref: ..)) is one pack.
    refs = if refs != [] and Keyword.keyword?(refs), do: [refs], else: refs
    %{config | packs: config.packs ++ Enum.map(refs, &Pack.normalize!/1)}
  end

  @doc """
  Declares one mock pack, with `opts` as its remaps and capabilities:
  `:port_offset` (0–65534, added to every port the pack binds),
  `:path_prefix` (such as `"/orders"`) and `:allow` (`"webhooks"`,
  `"snmp-traps"`, `"local-network"`, `"global-faults"`). The pack's ports move
  by its offset, so expose the moved port: a pack on 8080 with
  `port_offset: 100` is served on 8180.

      Container.new()
      |> Container.with_pack("registry.example.com/acme/hooks:^1.0.0",
        port_offset: 100,
        allow: ["webhooks"]
      )
      |> Container.with_exposed_port(8180)

  Raises `ArgumentError` for an entry mockly would refuse.
  """
  def with_pack(%__MODULE__{} = config, ref, opts \\ []) when is_binary(ref) and is_list(opts) do
    with_packs(config, [Keyword.put(opts, :ref, ref)])
  end

  @doc """
  The `"host/namespace/name"` id of a pack reference, for the `pack:` option of
  the client helpers. See `Mockly.Testcontainers.Pack.pack_id/2`.
  """
  defdelegate pack_id(ref), to: Pack
  defdelegate pack_id(ref, default_host), to: Pack

  @doc """
  Copies the project's `mockly.lock` (a host path) to `#{@lock_path}`, next to
  the config, so the versions it pins are used. Building the container raises
  when the file can't be read (e.g. it does not exist).
  """
  def with_lock_file(%__MODULE__{} = config, path) when is_binary(path) do
    %{config | lock_file: path}
  end

  @doc "Passes `--frozen-lockfile` to `mockly start`."
  def with_frozen_lockfile(%__MODULE__{} = config), do: add_flag(config, "--frozen-lockfile")

  @doc "Passes `--offline` to `mockly start`: packs come from the lock and the pack cache only."
  def with_offline(%__MODULE__{} = config), do: add_flag(config, "--offline")

  @doc """
  Passes `--deny-yanked` to `mockly start`: fail instead of warning when a pack
  version in use was yanked. It needs the network, so building the container
  raises when it is combined with `with_offline/1`.
  """
  def with_deny_yanked(%__MODULE__{} = config), do: add_flag(config, "--deny-yanked")

  @doc """
  Sets a registry's bearer token as `MOCKLY_REGISTRY_TOKEN_<HOST>` in the
  container's environment (see `Mockly.Testcontainers.RegistryTokens`).
  Raises `ArgumentError` (naming the host only) for an invalid host.
  """
  def with_registry_token(%__MODULE__{} = config, host, token)
      when is_binary(host) and is_binary(token) do
    case RegistryTokens.env_var_name(host) do
      {:ok, name} -> %{config | environment: Map.put(config.environment, name, token)}
      {:error, message} -> raise ArgumentError, message
    end
  end

  @doc """
  Bind-mounts a host directory as the pack cache (`MOCKLY_CACHE_DIR`), so
  packs are not downloaded on every run. The container runs as UID 65532,
  which must be able to write to it for downloads and `--frozen-lockfile`.
  """
  def with_cache_dir(%__MODULE__{} = config, host_dir) when is_binary(host_dir) do
    %{
      config
      | cache_dir: Path.expand(host_dir),
        environment: Map.put(config.environment, "MOCKLY_CACHE_DIR", @cache_dir)
    }
  end

  @doc """
  Exposes another container port, e.g. one a pack's own server listens on: the
  port the pack declares plus its entry's `:port_offset`.
  """
  def with_exposed_port(%__MODULE__{} = config, port) when is_integer(port) do
    %{config | exposed_ports: config.exposed_ports ++ [port]}
  end

  @doc false
  def rendered_config(%__MODULE__{config_yaml: yaml, packs: []}), do: yaml

  def rendered_config(%__MODULE__{config_yaml: yaml, packs: packs}) do
    if Regex.match?(~r/^packs[ \t]*:/m, yaml) do
      raise ArgumentError,
            "the inline config already has a top-level packs: block; " <>
              "list every pack there or with with_packs/2, not both"
    end

    sep = if yaml == "" or String.ends_with?(yaml, "\n"), do: "", else: "\n"
    yaml <> sep <> "packs:\n" <> Enum.map_join(packs, &Pack.to_yaml/1)
  end

  @doc false
  def start_command(%__MODULE__{flags: flags}) do
    if "--offline" in flags and "--deny-yanked" in flags do
      raise ArgumentError,
            "with_deny_yanked/1 can't be combined with with_offline/1: " <>
              "--deny-yanked reads each pack's yank state from the registry"
    end

    ["start", "-c", @config_path | flags]
  end

  @doc false
  def lock_path, do: @lock_path

  @doc false
  def cache_path, do: @cache_dir

  defp add_flag(config, flag) do
    if flag in config.flags, do: config, else: %{config | flags: config.flags ++ [flag]}
  end

  @doc """
  Overrides the wait timeout (ms) used while waiting for the management API.
  Raises `ArgumentError` unless it is positive.
  """
  def with_wait_timeout(%__MODULE__{} = config, timeout) when is_integer(timeout) do
    if timeout <= 0 do
      raise ArgumentError, "wait timeout must be positive, got #{timeout}"
    end

    %{config | wait_timeout: timeout}
  end

  @doc "Sets the reuse flag to reuse an already-running container."
  def with_reuse(%__MODULE__{} = config, reuse) when is_boolean(reuse) do
    %{config | reuse: reuse}
  end

  @doc "The mocked-protocol port exposed on the host for the running container."
  def http_port(%Container{} = container), do: Testcontainers.get_port(container, @http_port)

  @doc "The management API port exposed on the host for the running container."
  def api_port(%Container{} = container), do: Testcontainers.get_port(container, @api_port)

  @doc false
  def default_http_port, do: @http_port

  @doc false
  def default_api_port, do: @api_port

  @doc "Base URL (`http://host:port`) for the mocked HTTP protocol."
  def http_base_url(%Container{} = container) do
    "http://#{Testcontainers.get_host(container)}:#{MocklyContainer.http_port(container)}"
  end

  @doc "Base URL (`http://host:port`) for the management API."
  def api_base_url(%Container{} = container) do
    "http://#{Testcontainers.get_host(container)}:#{MocklyContainer.api_port(container)}"
  end

  defimpl ContainerBuilder do
    import Container

    @spec build(MocklyContainer.t()) :: Container.t()
    @impl true
    def build(%MocklyContainer{} = config) do
      new(config.image)
      |> with_exposed_ports([
        MocklyContainer.default_http_port(),
        MocklyContainer.default_api_port()
        | config.exposed_ports
      ])
      |> with_copy_to("/config/mockly.yaml", MocklyContainer.rendered_config(config))
      |> copy_lock(config.lock_file)
      |> with_cmd(MocklyContainer.start_command(config))
      |> then(fn c ->
        Enum.reduce(config.environment, c, fn {k, v}, acc -> with_environment(acc, k, v) end)
      end)
      |> mount_cache(config.cache_dir)
      |> with_reuse(config.reuse)
      |> with_check_image(config.check_image)
      |> with_waiting_strategy(
        HttpWaitStrategy.new("/api/protocols", MocklyContainer.default_api_port(),
          status_code: 200
        )
        |> Map.put(:timeout, config.wait_timeout)
      )
      |> valid_image!()
    end

    defp copy_lock(container, nil), do: container

    defp copy_lock(container, path) do
      case File.read(path) do
        {:ok, contents} ->
          with_copy_to(container, MocklyContainer.lock_path(), contents)

        {:error, :enoent} ->
          raise ArgumentError, "lockFile #{path} does not exist"

        {:error, reason} ->
          raise ArgumentError, "lockFile #{path}: #{:file.format_error(reason)}"
      end
    end

    defp mount_cache(container, nil), do: container

    defp mount_cache(container, dir),
      do: with_bind_mount(container, dir, MocklyContainer.cache_path(), "rw")

    @impl true
    def after_start(_config, _container, _conn), do: :ok
  end
end
