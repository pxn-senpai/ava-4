package client

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGuardRequiresTokenAndMethod(t *testing.T) {
	b := NewWebBridge(nil, nil)
	h := b.guard(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	cases := []struct {
		name, method, token string
		want                int
	}{
		{"no token", http.MethodPost, "", http.StatusUnauthorized},
		{"wrong token", http.MethodPost, "nope", http.StatusUnauthorized},
		{"wrong method", http.MethodGet, b.token, http.StatusMethodNotAllowed},
		{"ok", http.MethodPost, b.token, http.StatusNoContent},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, "/api/test", nil)
		if c.token != "" {
			req.Header.Set("X-TSOPEN-Token", c.token)
		}
		rec := httptest.NewRecorder()
		h(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s: got %d, want %d", c.name, rec.Code, c.want)
		}
	}
}

func TestGuardAcceptsQueryToken(t *testing.T) {
	b := NewWebBridge(nil, nil)
	h := b.guard(http.MethodGet, func(w http.ResponseWriter, r *http.Request) {})
	req := httptest.NewRequest(http.MethodGet, "/api/test?token="+b.token, nil)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("query token rejected: %d", rec.Code)
	}
}

func TestReadJSONRequiresJSONContentType(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1}`))
	if _, ok := readJSON[map[string]int](httptest.NewRecorder(), req); ok {
		t.Fatal("accepted a body without application/json")
	}
	req.Header.Set("Content-Type", "application/json")
	if _, ok := readJSON[map[string]int](httptest.NewRecorder(), req); !ok {
		t.Fatal("rejected a JSON body")
	}
}

func TestUIHandlerInjectsToken(t *testing.T) {
	rec := httptest.NewRecorder()
	uiHandler("sekret").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "sekret") {
		t.Fatal("token missing from served page")
	}
	if strings.Contains(body, "__TSOPEN_TOKEN__") {
		t.Fatal("placeholder left in served page")
	}
}
