defmodule Mockly.Testcontainers.ClientTest do
  @moduledoc """
  Exercises every `Mockly.Testcontainers.Client` function against the fake
  management API (`Mockly.Testcontainers.Test.FakeApi`), without needing
  Docker or a running `Testcontainers` process. Complements
  `Mockly.Testcontainers.IntegrationTest`, which validates the real
  container wiring end-to-end.
  """

  use ExUnit.Case, async: true

  alias Mockly.Testcontainers.Client
  alias Mockly.Testcontainers.Test.FakeApi

  setup do
    fake = FakeApi.start_link()
    on_exit(fn -> FakeApi.stop(fake) end)
    {:ok, fake: fake, base_url: FakeApi.base_url(fake)}
  end

  test "add_mock sends POST with JSON body", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 201, ~s({"id":"m1"}))

    assert {:ok, %{"id" => "m1"}} = Client.add_mock(base_url, %{"id" => "m1"})

    req = FakeApi.last_request(fake)
    assert req.method == "POST"
    assert req.path == "/api/mocks/http"
    assert req.body == ~s({"id":"m1"})
  end

  test "list_mocks sends GET and decodes a JSON array", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, ~s([{"id":"m1"}]))

    assert {:ok, [%{"id" => "m1"}]} = Client.list_mocks(base_url)
    assert FakeApi.last_request(fake).method == "GET"
    assert FakeApi.last_request(fake).path == "/api/mocks/http"
  end

  test "update_mock sends PUT to the mock's path", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, ~s({"id":"m1"}))
    assert {:ok, _} = Client.update_mock(base_url, "m1", %{"id" => "m1"})

    assert FakeApi.last_request(fake).method == "PUT"
    assert FakeApi.last_request(fake).path == "/api/mocks/http/m1"
  end

  test "patch_mock sends PATCH", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, ~s({"id":"m1"}))
    assert {:ok, _} = Client.patch_mock(base_url, "m1", %{"status" => 503})

    assert FakeApi.last_request(fake).method == "PATCH"
    assert FakeApi.last_request(fake).body == ~s({"status":503})
  end

  test "delete_mock sends DELETE and returns :ok", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 204, "")
    assert :ok = Client.delete_mock(base_url, "m1")

    assert FakeApi.last_request(fake).method == "DELETE"
    assert FakeApi.last_request(fake).path == "/api/mocks/http/m1"
  end

  test "reset sends POST with an empty body (no JSON null)", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, "")
    assert :ok = Client.reset(base_url)

    req = FakeApi.last_request(fake)
    assert req.method == "POST"
    assert req.path == "/api/reset"
    assert req.body == ""
  end

  test "activate_scenario sends POST to the activate path", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, "")
    assert :ok = Client.activate_scenario(base_url, "s1")
    assert FakeApi.last_request(fake).path == "/api/scenarios/s1/activate"
  end

  test "get_logs without a matched_id omits the query string", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, "[]")
    assert {:ok, []} = Client.get_logs(base_url)
    assert FakeApi.last_request(fake).path == "/api/logs"
  end

  test "get_logs_count returns the count", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, ~s({"count":3}))
    assert {:ok, 3} = Client.get_logs_count(base_url, "m1")
    assert FakeApi.last_request(fake).path == "/api/logs/count?matched_id=m1"
    assert {:ok, 3} = Client.get_logs_count(base_url)
    assert FakeApi.last_request(fake).path == "/api/logs/count"
  end

  test "get_logs with a matched_id appends the query string", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, "[]")
    assert {:ok, []} = Client.get_logs(base_url, "m1")
    assert FakeApi.last_request(fake).path == "/api/logs?matched_id=m1"
  end

  test "wait_for_calls encodes count/timeout into the request body", %{
    fake: fake,
    base_url: base_url
  } do
    FakeApi.set_response(fake, 200, ~s({"mock_id":"m1","count":1}))

    assert {:ok, %{"count" => 1}} =
             Client.wait_for_calls(base_url, "m1", count: 1, timeout_seconds: 5)

    req = FakeApi.last_request(fake)
    assert req.path == "/api/calls/http/m1/wait"
    assert req.body == ~s({"count":1,"timeout":"5s"})
  end

  test "non-2xx responses are returned as an error tuple", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 500, ~s({"error":"boom"}))

    assert {:error, {:unexpected_status, 500, %{"error" => "boom"}}} =
             Client.add_mock(base_url, %{"id" => "m1"})
  end

  # --- State ---------------------------------------------------------------

  test "get_state sends GET to /api/state", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, ~s({"foo":"bar"}))

    assert {:ok, %{"foo" => "bar"}} = Client.get_state(base_url)
    assert FakeApi.last_request(fake).method == "GET"
    assert FakeApi.last_request(fake).path == "/api/state"
  end

  test "set_state sends POST with the key/value map", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, ~s({"foo":"bar"}))

    assert {:ok, %{"foo" => "bar"}} = Client.set_state(base_url, %{"foo" => "bar"})

    req = FakeApi.last_request(fake)
    assert req.method == "POST"
    assert req.path == "/api/state"
    assert req.body == ~s({"foo":"bar"})
  end

  test "delete_state sends DELETE to the key's path and returns :ok", %{
    fake: fake,
    base_url: base_url
  } do
    FakeApi.set_response(fake, 204, "")
    assert :ok = Client.delete_state(base_url, "foo")

    req = FakeApi.last_request(fake)
    assert req.method == "DELETE"
    assert req.path == "/api/state/foo"
  end

  # --- Scenarios -------------------------------------------------------------

  test "list_scenarios sends GET and decodes a JSON array", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, ~s([{"id":"s1"}]))

    assert {:ok, [%{"id" => "s1"}]} = Client.list_scenarios(base_url)
    assert FakeApi.last_request(fake).method == "GET"
    assert FakeApi.last_request(fake).path == "/api/scenarios"
  end

  test "create_scenario sends POST with the scenario body", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 201, ~s({"id":"s1"}))

    assert {:ok, %{"id" => "s1"}} = Client.create_scenario(base_url, %{"id" => "s1"})

    req = FakeApi.last_request(fake)
    assert req.method == "POST"
    assert req.path == "/api/scenarios"
    assert req.body == ~s({"id":"s1"})
  end

  test "get_scenario sends GET to the scenario's path", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, ~s({"id":"s1"}))

    assert {:ok, %{"id" => "s1"}} = Client.get_scenario(base_url, "s1")
    assert FakeApi.last_request(fake).path == "/api/scenarios/s1"
  end

  test "update_scenario sends PUT to the scenario's path", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, ~s({"id":"s1","name":"S1"}))

    assert {:ok, %{"name" => "S1"}} =
             Client.update_scenario(base_url, "s1", %{"id" => "s1", "name" => "S1"})

    req = FakeApi.last_request(fake)
    assert req.method == "PUT"
    assert req.path == "/api/scenarios/s1"
    assert req.body == ~s({"id":"s1","name":"S1"})
  end

  test "delete_scenario sends DELETE to the scenario's path and returns :ok", %{
    fake: fake,
    base_url: base_url
  } do
    FakeApi.set_response(fake, 200, ~s({"deleted":"s1"}))
    assert :ok = Client.delete_scenario(base_url, "s1")

    req = FakeApi.last_request(fake)
    assert req.method == "DELETE"
    assert req.path == "/api/scenarios/s1"
  end

  test "deactivate_scenario sends POST to the deactivate path", %{
    fake: fake,
    base_url: base_url
  } do
    FakeApi.set_response(fake, 200, "")
    assert :ok = Client.deactivate_scenario(base_url, "s1")
    assert FakeApi.last_request(fake).path == "/api/scenarios/s1/deactivate"
  end

  test "list_active_scenarios sends GET to /api/scenarios/active", %{
    fake: fake,
    base_url: base_url
  } do
    FakeApi.set_response(fake, 200, ~s({"active":["s1"]}))

    assert {:ok, %{"active" => ["s1"]}} = Client.list_active_scenarios(base_url)
    assert FakeApi.last_request(fake).path == "/api/scenarios/active"
  end

  # --- Fault injection ---------------------------------------------------

  test "set_fault sends POST with the fault config and returns :ok", %{
    fake: fake,
    base_url: base_url
  } do
    FakeApi.set_response(fake, 200, "")
    assert :ok = Client.set_fault(base_url, %{"status" => 500})

    req = FakeApi.last_request(fake)
    assert req.method == "POST"
    assert req.path == "/api/fault/http"
    assert req.body == ~s({"status":500})
  end

  test "clear_fault sends DELETE to /api/fault", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 204, "")
    assert :ok = Client.clear_fault(base_url)
    assert FakeApi.last_request(fake).method == "DELETE"
    assert FakeApi.last_request(fake).path == "/api/fault"
  end

  # --- Logs & calls ----------------------------------------------------------

  test "clear_logs sends DELETE to /api/logs", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 204, "")
    assert :ok = Client.clear_logs(base_url)
    assert FakeApi.last_request(fake).method == "DELETE"
    assert FakeApi.last_request(fake).path == "/api/logs"
  end

  test "get_calls sends GET to the mock's calls path", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, ~s({"count":2}))

    assert {:ok, %{"count" => 2}} = Client.get_calls(base_url, "m1")
    assert FakeApi.last_request(fake).method == "GET"
    assert FakeApi.last_request(fake).path == "/api/calls/http/m1"
  end

  test "clear_calls sends DELETE to the mock's calls path", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 204, "")
    assert :ok = Client.clear_calls(base_url, "m1")

    req = FakeApi.last_request(fake)
    assert req.method == "DELETE"
    assert req.path == "/api/calls/http/m1"
  end

  test "clear_all_calls sends DELETE to /api/calls/http", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, "")
    assert :ok = Client.clear_all_calls(base_url)

    req = FakeApi.last_request(fake)
    assert req.method == "DELETE"
    assert req.path == "/api/calls/http"
  end

  test "ids are encoded as encodeURIComponent does", %{fake: fake, base_url: base_url} do
    FakeApi.set_response(fake, 200, ~s({"id":"x"}))
    id = "a/b?c%d e"
    esc = "a%2Fb%3Fc%25d%20e"

    cases = [
      {fn -> Client.update_mock(base_url, id, %{}) end, "PUT", "/api/mocks/http/" <> esc},
      {fn -> Client.delete_mock(base_url, id) end, "DELETE", "/api/mocks/http/" <> esc},
      {fn -> Client.delete_state(base_url, id) end, "DELETE", "/api/state/" <> esc},
      {fn -> Client.get_scenario(base_url, id) end, "GET", "/api/scenarios/" <> esc},
      {fn -> Client.update_scenario(base_url, id, %{}) end, "PUT", "/api/scenarios/" <> esc},
      {fn -> Client.delete_scenario(base_url, id) end, "DELETE", "/api/scenarios/" <> esc},
      {fn -> Client.activate_scenario(base_url, id) end, "POST",
       "/api/scenarios/" <> esc <> "/activate"},
      {fn -> Client.get_calls(base_url, id) end, "GET", "/api/calls/http/" <> esc},
      {fn -> Client.wait_for_calls(base_url, id) end, "POST",
       "/api/calls/http/" <> esc <> "/wait"}
    ]

    for {call, method, path} <- cases do
      call.()
      req = FakeApi.last_request(fake)
      assert {req.method, req.path} == {method, path}
    end
  end

  describe "pack:" do
    @pack "reg.example.com/acme/pay"
    @pack_q "pack=reg.example.com%2Facme%2Fpay"

    test "is sent only when given", %{fake: fake, base_url: base_url} do
      cases = [
        {~s({"count":0}), &Client.get_calls(base_url, "m1", &1), "/api/calls/http/m1"},
        {"", &Client.clear_calls(base_url, "m1", &1), "/api/calls/http/m1"},
        {~s({"count":1}), &Client.wait_for_calls(base_url, "m1", [count: 1] ++ &1),
         "/api/calls/http/m1/wait"},
        {"[]", &Client.get_logs(base_url, "m1", &1), "/api/logs?matched_id=m1"},
        {"[]", &Client.get_logs(base_url, &1), "/api/logs"},
        {~s({"count":0}), &Client.get_logs_count(base_url, "m1", &1),
         "/api/logs/count?matched_id=m1"},
        {~s({"count":0}), &Client.get_logs_count(base_url, &1), "/api/logs/count"},
        {~s({"id":"s1"}), &Client.get_scenario(base_url, "s1", &1), "/api/scenarios/s1"},
        {"", &Client.activate_scenario(base_url, "s1", &1), "/api/scenarios/s1/activate"},
        {"", &Client.deactivate_scenario(base_url, "s1", &1), "/api/scenarios/s1/deactivate"},
        {"{}", &Client.get_state(base_url, &1), "/api/state"},
        {~s({"k":"v"}), &Client.set_state(base_url, %{"k" => "v"}, &1), "/api/state"},
        {"", &Client.delete_state(base_url, "k", &1), "/api/state/k"}
      ]

      for {body, call, bare} <- cases do
        FakeApi.set_response(fake, 200, body)
        call.(pack: @pack)
        sep = if String.contains?(bare, "?"), do: "&", else: "?"
        assert FakeApi.last_request(fake).path == bare <> sep <> @pack_q
        call.([])
        assert FakeApi.last_request(fake).path == bare
        call.(pack: nil)
        assert FakeApi.last_request(fake).path == bare
      end
    end

    test "get_logs takes the options second, without a matched_id", %{
      fake: fake,
      base_url: base_url
    } do
      FakeApi.set_response(fake, 200, "[]")
      assert {:ok, []} = Client.get_logs(base_url, pack: @pack)
      assert FakeApi.last_request(fake).path == "/api/logs?" <> @pack_q
    end

    test "get_logs passes matched_source through", %{fake: fake, base_url: base_url} do
      FakeApi.set_response(fake, 200, ~s([{"matched_id":"m1","matched_source":"#{@pack}"}]))

      assert {:ok, [%{"matched_source" => @pack}]} = Client.get_logs(base_url, "m1", pack: @pack)
    end
  end

  # A newer server adds fields (effective_path, source, near_misses, ...):
  # they reach the caller as extra map keys and break nothing.
  test "responses with fields this client does not model decode", %{
    fake: fake,
    base_url: base_url
  } do
    FakeApi.set_response(
      fake,
      200,
      ~S([{"effective_path":"/svc/ping","source":"reg.example.com/acme/pay","future":{"id":"nested"},"id":"m1","request":{"method":"GET","path":"/ping","x":1},"response":{"status":201,"y":[1]}}])
    )

    assert {:ok, [%{"id" => "m1", "effective_path" => "/svc/ping"}]} = Client.list_mocks(base_url)

    FakeApi.set_response(
      fake,
      200,
      ~S([{"near_misses":[{"mock_id":"m2","reason":"path"}],"future":true,"id":"c1","timestamp":"t","protocol":"http","path":"/x","duration_ms":1,"matched_id":"m1"}])
    )

    assert {:ok, [%{"id" => "c1", "matched_id" => "m1"}]} = Client.get_logs(base_url)
  end
end
