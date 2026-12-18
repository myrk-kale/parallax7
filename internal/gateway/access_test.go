package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/myrk-kale/parallax7/internal/extension"
)

func TestAccessRecordsOnlyInvokedModules(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) }))
	defer up.Close()
	target, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	runner := extension.RunnerFunc(func(context.Context, extension.Hook, *extension.Input) (*extension.Result, error) {
		return &extension.Result{Op: extension.OpContinue}, nil
	})
	plan, err := extension.NewPlan([]*extension.Extension{
		{ID: "audit", Timeout: time.Second, Runner: runner, Hooks: map[extension.Hook]bool{extension.OnRequest: true, extension.OnResponse: true}},
		{ID: "upgrade", Timeout: time.Second, Runner: runner, Hooks: map[extension.Hook]bool{extension.OnUpgrade: true}},
	}, extension.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	var buf bytes.Buffer
	handler := NewLogged(map[string]*url.URL{"openai": target}, plan, slog.New(slog.NewJSONHandler(&buf, nil)))
	req := httptest.NewRequest("POST", "/openai/secret-path?key=secret", strings.NewReader("secret body"))
	req.Header.Set("Authorization", "Bearer secret")
	handler.ServeHTTP(httptest.NewRecorder(), req)
	var record struct {
		Method, Route, Level string
		Status               int
		Extensions           []string
	}
	if err := json.Unmarshal(buf.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	if record.Status != 403 || record.Route != "openai" || record.Method != "POST" || record.Level != "WARN" || len(record.Extensions) != 1 || record.Extensions[0] != "audit" || strings.Contains(buf.String(), "secret") {
		t.Fatal(buf.String())
	}
}
