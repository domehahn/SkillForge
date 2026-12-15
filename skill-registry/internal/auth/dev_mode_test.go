package auth

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func TestUnauthenticatedModeIsLoopbackOnlyAndNotAdministrative(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a, err := NewAuthenticator(false, db)
	if err != nil {
		t.Fatal(err)
	}
	var scopes []string
	h := a.Middleware("write")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scopes = ScopesFromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	call := func(remote string, headers map[string]string) int {
		req := httptest.NewRequest("PUT", "/x", nil)
		req.RemoteAddr = remote
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := call("127.0.0.1:5555", nil); code != http.StatusNoContent {
		t.Fatalf("loopback peer must be served in explicit dev mode, got %d", code)
	}
	if code := call("[::1]:5555", nil); code != http.StatusNoContent {
		t.Fatalf("IPv6 loopback must be served, got %d", code)
	}
	for _, s := range scopes {
		if s == "admin" || s == "delete" || s == "namespace:admin" || s == "token:create" {
			t.Errorf("the anonymous development actor must not hold %q", s)
		}
	}
	for name, c := range map[string]struct {
		remote  string
		headers map[string]string
	}{
		"remote peer":        {"192.0.2.10:4444", nil},
		"proxied request":    {"127.0.0.1:5555", map[string]string{"X-Forwarded-For": "203.0.113.9"}},
		"forwarded header":   {"127.0.0.1:5555", map[string]string{"Forwarded": "for=203.0.113.9"}},
		"x-real-ip":          {"127.0.0.1:5555", map[string]string{"X-Real-Ip": "203.0.113.9"}},
		"unparseable remote": {"not-an-address", nil},
	} {
		if code := call(c.remote, c.headers); code != http.StatusForbidden {
			t.Errorf("%s must be refused in unauthenticated mode, got %d", name, code)
		}
	}
}
