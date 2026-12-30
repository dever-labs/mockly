package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
)

// The UI addresses ids with encodeURIComponent. An id with a "/" then
// arrives as "%2F", which chi matches on the escaped path; the handlers must
// still see the decoded id. Ids with "?", "%" or a space must work too.
func TestAPI_EncodedIDs(t *testing.T) {
	for _, id := range []string{"a/b", "a?b", "100%", "a b", "x%2Fy"} {
		t.Run(id, func(t *testing.T) {
			base, httpStub, _, _, _ := startAPI(t)
			mock := map[string]interface{}{
				"id":       id,
				"request":  map[string]interface{}{"method": "GET", "path": "/t"},
				"response": map[string]interface{}{"status": 200},
			}
			body, _ := json.Marshal(mock)
			resp, err := http.Post(base+"/api/mocks/http", "application/json", bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()

			mock["response"] = map[string]interface{}{"status": 418}
			body, _ = json.Marshal(mock)
			req, _ := http.NewRequest(http.MethodPut, base+"/api/mocks/http/"+url.PathEscape(id), bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp, err = http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("PUT %q: want 200, got %d", id, resp.StatusCode)
			}
			if m := httpStub.GetMocks(); len(m) != 1 || m[0].ID != id || m[0].Response.Status != 418 {
				t.Fatalf("PUT %q updated the wrong mock: %+v", id, m)
			}

			req, _ = http.NewRequest(http.MethodDelete, base+"/api/mocks/http/"+url.PathEscape(id), nil)
			resp, err = http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || len(httpStub.GetMocks()) != 0 {
				t.Fatalf("DELETE %q: status %d, mocks left %d", id, resp.StatusCode, len(httpStub.GetMocks()))
			}
		})
	}
}
