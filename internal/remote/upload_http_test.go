package remote

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/usuario/sessions/internal/model"
	"github.com/usuario/sessions/internal/store"
)

func TestUploadHTTPSendsTokenAndBatches(t *testing.T) {
	var calls int
	var auth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		auth = r.Header.Get("authorization")
		if r.URL.Path != "/api/v1/sessions/upload" {
			t.Errorf("path = %s", r.URL.Path)
		}
		var payload struct {
			Sessions []uploadItem `json:"sessions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Sessions) == 0 || payload.Sessions[0].ID == "" {
			t.Error("empty upload")
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"uploaded":1}`))
	}))
	defer server.Close()

	rows := []store.ExportRow{{Source: "codex", ID: "chat-1", Title: "T", Turns: []model.Turn{{Role: "user", Text: "hi"}}}}
	stats, err := UploadHTTP(context.Background(), rows, server.URL, "bmt_test", "machine-a")
	if err != nil {
		t.Fatal(err)
	}
	if stats.Uploaded != 1 || calls != 1 || auth != "Bearer bmt_test" {
		t.Fatalf("stats=%+v calls=%d auth=%q", stats, calls, auth)
	}
}
