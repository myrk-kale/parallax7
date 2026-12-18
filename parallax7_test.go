package parallax7_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/myrk-kale/parallax7"
)

func TestHandlerRejectsUnknownProvider(t *testing.T) {
	w := httptest.NewRecorder()
	parallax7.NewHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/local-check/ping", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unexpected status %d", w.Code)
	}
}
