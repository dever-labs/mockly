defmodule Mockly.Testcontainers.Pack do
  @moduledoc """
  Pack entries — a `packs:` item with remaps and capabilities — and pack ids.

  An entry is a reference string, or a keyword list (or map) with `:ref` and
  any of `:port_offset` (0–65534, added to every port the pack binds),
  `:path_prefix` (such as `"/orders"`) and `:allow` (capabilities:
  `"webhooks"`, `"snmp-traps"`, `"local-network"`, `"global-faults"`):

      [ref: "registry.example.com/acme/hooks:^1.0.0", port_offset: 100, allow: ["webhooks"]]
  """

  @default_registry_host "mockly-packs.dever.dk"
  @capabilities ["webhooks", "local-network", "global-faults", "snmp-traps"]
  @known_keys [:ref, :port_offset, :path_prefix, :allow]

  @type entry :: String.t() | keyword() | map()

  @doc "The registry a pack reference without a host resolves against."
  def default_registry_host, do: @default_registry_host

  @doc "The capabilities a pack can be granted with `:allow`."
  def capabilities, do: @capabilities

  @doc """
  Normalizes `entry` to a map with `:ref`, `:port_offset`, `:path_prefix` and
  `:allow`, and checks it with mockly's own rules. Raises `ArgumentError` for
  an unknown key, an empty ref, a port offset outside 0–65534, a malformed path
  prefix, an unknown capability, or `"local-network"` without `"webhooks"` or
  `"snmp-traps"`.
  """
  @spec normalize!(entry()) :: map()
  def normalize!(ref) when is_binary(ref), do: normalize!(ref: ref)

  def normalize!(entry) when is_list(entry) or is_map(entry) do
    fields = Map.new(entry)

    case Map.keys(fields) -- @known_keys do
      [] ->
        :ok

      unknown ->
        raise ArgumentError,
              "unknown key(s) #{inspect(unknown)} in a pack entry (known: :ref, :port_offset, :path_prefix, :allow)"
    end

    e = %{
      ref: Map.get(fields, :ref),
      port_offset: Map.get(fields, :port_offset, 0),
      path_prefix: Map.get(fields, :path_prefix),
      allow: Map.get(fields, :allow, [])
    }

    validate!(e)
    e
  end

  def normalize!(other) do
    raise ArgumentError,
          "a pack entry is a reference string, or a keyword list or map with :ref, got: #{inspect(other)}"
  end

  defp validate!(%{ref: ref} = e) do
    unless is_binary(ref) and String.trim(ref) != "" do
      raise ArgumentError, "pack entry: ref must not be empty"
    end

    unless is_integer(e.port_offset) and e.port_offset in 0..65534 do
      raise ArgumentError,
            "pack #{ref}: port_offset #{inspect(e.port_offset)} is out of range: it is added to " <>
              "every port the pack binds, so it must be between 0 and 65534"
    end

    if e.path_prefix not in [nil, ""] and not path_prefix?(e.path_prefix) do
      raise ArgumentError,
            "pack #{ref}: path_prefix #{inspect(e.path_prefix)}: it must be one or more literal path " <>
              ~s{segments such as "/payments" or "/api/v2" (letters, digits, "-", "_", "." and "~" only)}
    end

    unless is_list(e.allow) do
      raise ArgumentError, "pack #{ref}: allow must be a list of capabilities"
    end

    for a <- e.allow, a not in @capabilities do
      raise ArgumentError,
            "pack #{ref}: allow: unknown capability #{inspect(a)} (known: #{Enum.join(@capabilities, ", ")})"
    end

    if "local-network" in e.allow and "webhooks" not in e.allow and "snmp-traps" not in e.allow do
      raise ArgumentError,
            ~s(pack #{ref}: allow: "local-network" only widens what the pack's webhooks and SNMP ) <>
              ~s(traps may reach, so it needs "webhooks" or "snmp-traps" as well)
    end

    :ok
  end

  defp path_prefix?(prefix) when is_binary(prefix) do
    String.starts_with?(prefix, "/") and not String.ends_with?(prefix, "/") and
      prefix
      |> String.slice(1..-1//1)
      |> String.split("/")
      |> Enum.all?(&(&1 not in [".", ".."] and Regex.match?(~r/\A[A-Za-z0-9._~-]+\z/, &1)))
  end

  defp path_prefix?(_), do: false

  @doc """
  The entry (normalized with `normalize!/1`) as an item of a `packs:` list,
  every string quoted.
  """
  @spec to_yaml(map()) :: String.t()
  def to_yaml(%{ref: ref} = e) do
    # A JSON string is a valid YAML double-quoted scalar.
    prefix =
      if e.path_prefix in [nil, ""],
        do: "",
        else: "    path_prefix: #{Jason.encode!(e.path_prefix)}\n"

    offset = if e.port_offset == 0, do: "", else: "    port_offset: #{e.port_offset}\n"

    allow =
      if e.allow == [],
        do: "",
        else: "    allow: [#{Enum.map_join(e.allow, ", ", &Jason.encode!/1)}]\n"

    "  - ref: #{Jason.encode!(ref)}\n" <> prefix <> offset <> allow
  end

  @doc """
  The `"host/namespace/name"` id of a pack reference — what the `pack:` option
  of the call, scenario and state helpers (`?pack=`) takes — read as mockly
  reads it: a first segment is the registry host only if it contains a `.` or
  `:` or is `localhost`; otherwise `default_host`, which is
  `"mockly-packs.dever.dk"` unless given: the container does not see this
  process's `MOCKLY_DEFAULT_REGISTRY_HOST`. The tag is dropped.

      iex> Mockly.Testcontainers.Pack.pack_id("acme/api:^1.0.0")
      {:ok, "mockly-packs.dever.dk/acme/api"}
      iex> Mockly.Testcontainers.Pack.pack_id("registry.example.com/acme/api:1.2.0")
      {:ok, "registry.example.com/acme/api"}
  """
  @spec pack_id(String.t(), String.t()) :: {:ok, String.t()} | {:error, String.t()}
  def pack_id(ref, default_host \\ @default_registry_host) when is_binary(ref) do
    raw = ref |> String.trim() |> String.split("#", parts: 2) |> hd()
    [first | rest] = segs = String.split(raw, "/")

    {host, segs} =
      if String.contains?(first, [".", ":"]) or first == "localhost",
        do: {first, rest},
        else: {default_host, segs}

    with [namespace, name_tag] <- segs,
         {:ok, name} <- strip_tag(name_tag, ref),
         :ok <- check_segment(namespace, ref),
         :ok <- check_segment(name, ref) do
      {:ok, "#{host}/#{namespace}/#{name}"}
    else
      {:error, _} = err -> err
      _ -> {:error, "pack reference #{inspect(ref)} must be [host/]namespace/name[:tag]"}
    end
  end

  @doc "`pack_id/2`, raising `ArgumentError` for an invalid reference."
  @spec pack_id!(String.t(), String.t()) :: String.t()
  def pack_id!(ref, default_host \\ @default_registry_host) do
    case pack_id(ref, default_host) do
      {:ok, id} -> id
      {:error, message} -> raise ArgumentError, message
    end
  end

  defp strip_tag(name_tag, ref) do
    case String.split(name_tag, ":") do
      [name] ->
        {:ok, name}

      parts ->
        case List.last(parts) do
          "" -> {:error, "pack reference #{inspect(ref)} has an empty tag"}
          _ -> {:ok, parts |> Enum.drop(-1) |> Enum.join(":")}
        end
    end
  end

  defp check_segment(seg, ref) do
    if byte_size(seg) <= 128 and Regex.match?(~r/\A[a-z0-9]+(?:[._-][a-z0-9]+)*\z/, seg),
      do: :ok,
      else: {:error, "pack reference #{inspect(ref)}: invalid namespace or name #{inspect(seg)}"}
  end
end
