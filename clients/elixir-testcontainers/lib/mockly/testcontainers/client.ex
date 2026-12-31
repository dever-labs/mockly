defmodule Mockly.Testcontainers.Client do
  @moduledoc """
  A thin HTTP client for Mockly's management API.

  Every function takes the management API's base URL (e.g.
  `Mockly.Testcontainers.Container.api_base_url(container)` for a container
  started via `Testcontainers.start_container/1`) as its first argument,
  rather than the `%Testcontainers.Container{}` struct itself — this keeps
  the client fully decoupled from `Testcontainers`' live registry/GenServer,
  so it can be unit-tested against a plain HTTP stub without Docker or a
  running `Testcontainers` process.

  Request/response bodies are plain maps mirroring Mockly's JSON wire format
  (see `docs/openapi.yaml` in the main repo) rather than dedicated structs —
  this keeps the spike's surface area small; see README.md for scope notes.
  """

  @type base_url :: String.t()

  # --- Mocks -----------------------------------------------------------

  @spec add_mock(base_url(), map()) :: {:ok, map()} | {:error, term()}
  def add_mock(base_url, mock), do: post(base_url, "/api/mocks/http", mock)

  @spec list_mocks(base_url()) :: {:ok, [map()]} | {:error, term()}
  def list_mocks(base_url), do: get(base_url, "/api/mocks/http")

  @spec update_mock(base_url(), String.t(), map()) :: {:ok, map()} | {:error, term()}
  def update_mock(base_url, mock_id, mock),
    do: put(base_url, "/api/mocks/http/#{segment(mock_id)}", mock)

  @spec patch_mock(base_url(), String.t(), map()) :: {:ok, map()} | {:error, term()}
  def patch_mock(base_url, mock_id, patch),
    do: patch(base_url, "/api/mocks/http/#{segment(mock_id)}", patch)

  @spec delete_mock(base_url(), String.t()) :: :ok | {:error, term()}
  def delete_mock(base_url, mock_id),
    do: delete(base_url, "/api/mocks/http/#{segment(mock_id)}") |> as_ok()

  # --- State -------------------------------------------------------------

  @typedoc """
  Options for a function that addresses a mock, a scenario or the state.
  `:pack` names the mock pack (`"host/namespace/name"`, without a version)
  whose mock or scenario the id is — or, for the state functions, whose own
  state namespace is meant — sent as the management API's `?pack=`; left
  out (or `nil`), the local config's.
  """
  @type pack_opts :: [pack: String.t() | nil]

  @doc "Returns the local state, or with `pack:` that mock pack's own state namespace."
  @spec get_state(base_url(), pack_opts()) :: {:ok, map()} | {:error, term()}
  def get_state(base_url, opts \\ []),
    do: get(base_url, with_query("/api/state", pack: opts[:pack]))

  @doc "Writes keys to the local state, or with `pack:` to that mock pack's namespace."
  @spec set_state(base_url(), map(), pack_opts()) :: {:ok, map()} | {:error, term()}
  def set_state(base_url, kv_map, opts \\ []),
    do: post(base_url, with_query("/api/state", pack: opts[:pack]), kv_map)

  @doc "Deletes a key from the local state, or with `pack:` from that mock pack's namespace."
  @spec delete_state(base_url(), String.t(), pack_opts()) :: :ok | {:error, term()}
  def delete_state(base_url, key, opts \\ []),
    do: delete(base_url, with_query("/api/state/#{segment(key)}", pack: opts[:pack])) |> as_ok()

  @spec reset(base_url()) :: :ok | {:error, term()}
  def reset(base_url), do: post(base_url, "/api/reset", nil) |> as_ok()

  # --- Scenarios -----------------------------------------------------------

  @spec list_scenarios(base_url()) :: {:ok, [map()]} | {:error, term()}
  def list_scenarios(base_url), do: get(base_url, "/api/scenarios")

  @spec create_scenario(base_url(), map()) :: {:ok, map()} | {:error, term()}
  def create_scenario(base_url, scenario), do: post(base_url, "/api/scenarios", scenario)

  @doc "Returns the local scenario `scenario_id`, or with `pack:` that mock pack's."
  @spec get_scenario(base_url(), String.t(), pack_opts()) :: {:ok, map()} | {:error, term()}
  def get_scenario(base_url, scenario_id, opts \\ []),
    do: get(base_url, with_query("/api/scenarios/#{segment(scenario_id)}", pack: opts[:pack]))

  @spec update_scenario(base_url(), String.t(), map()) :: {:ok, map()} | {:error, term()}
  def update_scenario(base_url, scenario_id, scenario),
    do: put(base_url, "/api/scenarios/#{segment(scenario_id)}", scenario)

  @spec delete_scenario(base_url(), String.t()) :: :ok | {:error, term()}
  def delete_scenario(base_url, scenario_id),
    do: delete(base_url, "/api/scenarios/#{segment(scenario_id)}") |> as_ok()

  @doc "Activates the local scenario `scenario_id`, or with `pack:` that mock pack's."
  @spec activate_scenario(base_url(), String.t(), pack_opts()) :: :ok | {:error, term()}
  def activate_scenario(base_url, scenario_id, opts \\ []),
    do:
      post(
        base_url,
        with_query("/api/scenarios/#{segment(scenario_id)}/activate", pack: opts[:pack]),
        nil
      )
      |> as_ok()

  @doc "Deactivates the local scenario `scenario_id`, or with `pack:` that mock pack's."
  @spec deactivate_scenario(base_url(), String.t(), pack_opts()) :: :ok | {:error, term()}
  def deactivate_scenario(base_url, scenario_id, opts \\ []),
    do:
      post(
        base_url,
        with_query("/api/scenarios/#{segment(scenario_id)}/deactivate", pack: opts[:pack]),
        nil
      )
      |> as_ok()

  @spec list_active_scenarios(base_url()) :: {:ok, map()} | {:error, term()}
  def list_active_scenarios(base_url), do: get(base_url, "/api/scenarios/active")

  # --- Fault injection -----------------------------------------------------

  @spec set_fault(base_url(), map()) :: :ok | {:error, term()}
  def set_fault(base_url, config), do: post(base_url, "/api/fault/http", config) |> as_ok()

  @spec clear_fault(base_url()) :: :ok | {:error, term()}
  def clear_fault(base_url), do: delete(base_url, "/api/fault") |> as_ok()

  # --- Logs & calls --------------------------------------------------------

  @doc """
  Returns the request log, optionally only the entries that matched the mock
  `matched_id` (with `pack: "host/namespace/name"`, that mock pack's mock).
  Each entry is a map of the wire format; `"matched_source"` is the pack the
  matched mock came from, absent for a local mock.

  The options may come second, without a `matched_id`:
  `get_logs(base_url, pack: pack)` is `get_logs(base_url, nil, pack: pack)`.
  """
  @spec get_logs(base_url(), String.t() | pack_opts() | nil, pack_opts()) ::
          {:ok, [map()]} | {:error, term()}
  def get_logs(base_url, matched_id \\ nil, opts \\ [])

  def get_logs(base_url, opts, []) when is_list(opts), do: get_logs(base_url, nil, opts)

  def get_logs(base_url, matched_id, opts),
    do: get(base_url, with_query("/api/logs", matched_id: matched_id, pack: opts[:pack]))

  @doc """
  Returns how many request-log entries there are, optionally only those that
  matched the mock `matched_id` (with `pack:`, that mock pack's mock). Takes
  its arguments as `get_logs/3` does.
  """
  @spec get_logs_count(base_url(), String.t() | pack_opts() | nil, pack_opts()) ::
          {:ok, non_neg_integer()} | {:error, term()}
  def get_logs_count(base_url, matched_id \\ nil, opts \\ [])

  def get_logs_count(base_url, opts, []) when is_list(opts),
    do: get_logs_count(base_url, nil, opts)

  def get_logs_count(base_url, matched_id, opts) do
    case get(base_url, with_query("/api/logs/count", matched_id: matched_id, pack: opts[:pack])) do
      {:ok, %{"count" => count}} -> {:ok, count}
      {:ok, other} -> {:error, {:unexpected_body, other}}
      error -> error
    end
  end

  @spec clear_logs(base_url()) :: :ok | {:error, term()}
  def clear_logs(base_url), do: delete(base_url, "/api/logs") |> as_ok()

  @doc "Returns the recorded calls of the mock `mock_id` (with `pack:`, that mock pack's mock)."
  @spec get_calls(base_url(), String.t(), pack_opts()) :: {:ok, map()} | {:error, term()}
  def get_calls(base_url, mock_id, opts \\ []),
    do: get(base_url, with_query("/api/calls/http/#{segment(mock_id)}", pack: opts[:pack]))

  @doc "Clears the recorded calls of the mock `mock_id` (with `pack:`, that mock pack's mock)."
  @spec clear_calls(base_url(), String.t(), pack_opts()) :: :ok | {:error, term()}
  def clear_calls(base_url, mock_id, opts \\ []),
    do:
      delete(base_url, with_query("/api/calls/http/#{segment(mock_id)}", pack: opts[:pack]))
      |> as_ok()

  @doc "Clears the recorded calls of every mock."
  @spec clear_all_calls(base_url()) :: :ok | {:error, term()}
  def clear_all_calls(base_url), do: delete(base_url, "/api/calls/http") |> as_ok()

  @doc """
  Waits until the mock `mock_id` (with `pack:`, that mock pack's mock) has
  been called at least `count:` times, or `timeout_seconds:` pass.
  """
  @spec wait_for_calls(base_url(), String.t(),
          count: integer(),
          timeout_seconds: integer(),
          pack: String.t() | nil
        ) ::
          {:ok, map()} | {:error, term()}
  def wait_for_calls(base_url, mock_id, opts \\ []) do
    body = %{
      "count" => Keyword.get(opts, :count, 1),
      "timeout" => "#{Keyword.get(opts, :timeout_seconds, 10)}s"
    }

    post(
      base_url,
      with_query("/api/calls/http/#{segment(mock_id)}/wait", pack: opts[:pack]),
      body
    )
  end

  # --- Internal request helpers --------------------------------------------

  defp get(base_url, path), do: request(base_url, :get, path, nil)
  defp post(base_url, path, body), do: request(base_url, :post, path, body)
  defp put(base_url, path, body), do: request(base_url, :put, path, body)
  defp patch(base_url, path, body), do: request(base_url, :patch, path, body)
  defp delete(base_url, path), do: request(base_url, :delete, path, nil)

  # Uses the built-in `:httpc`/`Jason` rather than pulling in an HTTP client
  # library, keeping this spike's dependency footprint to just
  # `testcontainers` + `jason`.
  # Methods that carry a request body always need `:httpc`'s 4-tuple request
  # form (`{url, headers, content_type, body}`), even with an empty body —
  # passing the 2-tuple form (valid for GET/DELETE) for these returns
  # `{:error, :invalid_request}`.
  @body_methods [:post, :put, :patch]

  defp request(base_url, method, path, body) do
    url = String.to_charlist(base_url <> path)
    content_type = ~c"application/json"

    http_request =
      if method in @body_methods do
        encoded_body = if body, do: Jason.encode!(body), else: ""
        {url, [], content_type, encoded_body}
      else
        {url, []}
      end

    case :httpc.request(method, http_request, [], body_format: :binary) do
      {:ok, {{_http_version, status, _reason}, _headers, resp_body}} when status in 200..299 ->
        {:ok, decode_body(resp_body)}

      {:ok, {{_http_version, status, _reason}, _headers, resp_body}} ->
        {:error, {:unexpected_status, status, decode_body(resp_body)}}

      {:error, reason} ->
        {:error, reason}
    end
  end

  defp decode_body(""), do: nil

  defp decode_body(raw) do
    case Jason.decode(raw) do
      {:ok, decoded} -> decoded
      {:error, _} -> raw
    end
  end

  defp as_ok({:ok, _body}), do: :ok
  defp as_ok({:error, _} = error), do: error

  # Percent-encodes one path segment as JavaScript's encodeURIComponent does
  # (URI.encode/1 leaves "/" and "?" alone), so that an id stays one segment.
  defp segment(value), do: URI.encode(value, &URI.char_unreserved?/1)

  # Appends the set (non-nil, non-empty) params to path, URL-encoded.
  defp with_query(path, params) do
    case Enum.reject(params, fn {_name, value} -> value in [nil, ""] end) do
      [] -> path
      set -> path <> "?" <> URI.encode_query(set, :rfc3986)
    end
  end
end
