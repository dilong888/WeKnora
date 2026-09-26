package vlm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Run against the actual stdlib-only adapter: go test client.go client_snapshot_test.go.
func TestMaterializeRetainsEmptyExtraction(t *testing.T) {
	var received map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Quote-Materialize-Token") != "test-only" {
			t.Error("missing trusted boundary header")
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	t.Setenv("QUOTE_MATERIALIZE_URL", server.URL)
	t.Setenv("QUOTE_MATERIALIZE_TOKEN", "test-only")
	for _, facts := range []string{
		`{"items":[],"source_manifest":{"extraction":{"image_observations":[{"source_image_index":4}]}}}`,
		`{"items":[{"item_id":"F1","name":"Shelf"}],"source_manifest":{"extraction":{"image_observations":[{"source_image_index":4}]}}}`,
	} {
		if err := MaterializeSnapshot(context.Background(), "observed-attachment", facts); err != nil {
			t.Fatal(err)
		}
		if received["attachment_id"] != "observed-attachment" || received["facts"].(map[string]any)["source_manifest"] == nil {
			t.Fatal("extraction evidence was not forwarded", received)
		}
	}
	for _, bad := range []string{`null`, `{}`, `{"items":null}`, `{"items":"empty"}`} {
		if err := MaterializeSnapshot(context.Background(), "invalid", bad); err == nil {
			t.Fatal("malformed facts accepted", bad)
		}
	}
	t.Setenv("QUOTE_MATERIALIZE_TOKEN", "")
	if err := MaterializeSnapshot(context.Background(), "unauthorized", `{"items":[]}`); err == nil {
		t.Fatal("missing token accepted")
	}
}
