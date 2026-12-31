defmodule Mockly.Testcontainers.RegistryTokens do
  @moduledoc """
  The `MOCKLY_REGISTRY_TOKEN_<HOST>` environment variables mockly reads
  registry bearer tokens from.
  """

  @hostname ~r/^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$/

  @doc """
  Returns the environment variable mockly reads `host`'s bearer token from:
  `MOCKLY_REGISTRY_TOKEN_` followed by the host upper-cased, with `.` written
  as `_`, `-` as `__` and the `:` before a port as `___` (a bracketed IPv6
  address becomes `_` and its 32 hex digits). A trailing dot and leading zeros
  of the port are dropped first, as mockly does.

      iex> Mockly.Testcontainers.RegistryTokens.env_var_name("localhost:5000")
      {:ok, "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000"}

  Returns `{:error, message}` (naming the host) for something that is not a
  `host[:port]`.
  """
  @spec env_var_name(String.t()) :: {:ok, String.t()} | {:error, String.t()}
  def env_var_name(host) when is_binary(host) do
    h = String.trim(host)

    with {:ok, name, port} <- split(h),
         {:ok, suffix} <- port_suffix(port) do
      {:ok, "MOCKLY_REGISTRY_TOKEN_" <> name <> suffix}
    else
      :error -> {:error, "invalid registry host #{inspect(host)} (want host[:port])"}
    end
  end

  defp split("[" <> rest) do
    with [addr, after_addr] <- String.split(rest, "]", parts: 2),
         {:ok, ip} <- :inet.parse_ipv6strict_address(String.to_charlist(addr)),
         {:ok, port} <- bracket_port(after_addr) do
      hex =
        ip
        |> Tuple.to_list()
        |> Enum.map_join(fn group ->
          group |> Integer.to_string(16) |> String.pad_leading(4, "0")
        end)

      {:ok, "_" <> String.upcase(hex), port}
    else
      _ -> :error
    end
  end

  defp split(h) do
    {hostname, port} =
      case :binary.matches(h, ":") do
        [] ->
          {h, nil}

        matches ->
          {i, _} = List.last(matches)
          {binary_part(h, 0, i), binary_part(h, i + 1, byte_size(h) - i - 1)}
      end

    hostname = String.replace_suffix(hostname, ".", "")

    if byte_size(hostname) <= 253 and Regex.match?(@hostname, hostname) do
      name = hostname |> String.upcase() |> String.replace("-", "__") |> String.replace(".", "_")
      {:ok, name, port}
    else
      :error
    end
  end

  defp bracket_port(""), do: {:ok, nil}
  defp bracket_port(":" <> port), do: {:ok, port}
  defp bracket_port(_), do: :error

  defp port_suffix(nil), do: {:ok, ""}

  defp port_suffix(port) do
    if Regex.match?(~r/^[0-9]{1,5}$/, port) and String.to_integer(port) in 1..65_535 do
      {:ok, "___" <> Integer.to_string(String.to_integer(port))}
    else
      :error
    end
  end
end
