package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestAdminPinLockFlow(t *testing.T) {
	server, database, pool, rec, tmpDir := setupTestServer(t)
	defer os.RemoveAll(tmpDir)
	defer database.Close()
	defer pool.StopAll()
	defer rec.Stop()

	mux := http.NewServeMux()
	server.RegisterRoutes(mux, "")

	// 1. Initial status: PIN disabled, unlocked
	req := httptest.NewRequest(http.MethodGet, "/api/auth/status", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var st map[string]bool
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if st["pin_enabled"] || !st["unlocked"] {
		t.Fatalf("unexpected initial auth status: %+v", st)
	}

	// 2. Reject short PIN
	req = httptest.NewRequest(http.MethodPost, "/api/auth/pin", bytes.NewBufferString(`{"new_pin":"12"}`))
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for short PIN, got %d", w.Code)
	}

	// 3. Set PIN "1234"
	req = httptest.NewRequest(http.MethodPost, "/api/auth/pin", bytes.NewBufferString(`{"new_pin":"1234"}`))
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 setting PIN, got %d: %s", w.Code, w.Body.String())
	}

	// 4. GET /api/settings must not expose pin hash or salt
	req = httptest.NewRequest(http.MethodGet, "/api/settings", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET /api/settings, got %d", w.Code)
	}
	var settings map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &settings)
	if _, exists := settings["admin_pin_hash"]; exists {
		t.Fatalf("admin_pin_hash leaked in /api/settings")
	}
	if _, exists := settings["admin_pin_salt"]; exists {
		t.Fatalf("admin_pin_salt leaked in /api/settings")
	}

	// 5. Locked requests (no cookie) to protected endpoints return 401
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/settings", `{"epg_language":"eng"}`},
		{http.MethodDelete, "/api/recordings/1", ""},
		{http.MethodPost, "/api/recordings/clear-failed", ""},
		{http.MethodPost, "/api/channels/reorder", `[1,2]`},
	} {
		req = httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		w = httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for %s %s while locked, got %d", tc.method, tc.path, w.Code)
		}
	}

	// GET /api/recordings remains accessible while locked
	req = httptest.NewRequest(http.MethodGet, "/api/recordings", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for GET /api/recordings while locked, got %d", w.Code)
	}

	// 6. Wrong PIN unlock fails
	req = httptest.NewRequest(http.MethodPost, "/api/auth/unlock", bytes.NewBufferString(`{"pin":"9999"}`))
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong PIN, got %d", w.Code)
	}

	// 7. Correct PIN unlock succeeds and grants access with cookie
	req = httptest.NewRequest(http.MethodPost, "/api/auth/unlock", bytes.NewBufferString(`{"pin":"1234"}`))
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for correct PIN, got %d", w.Code)
	}
	cookies := w.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("expected session cookie on unlock")
	}

	req = httptest.NewRequest(http.MethodPost, "/api/settings", bytes.NewBufferString(`{"epg_language":"eng"}`))
	for _, c := range cookies {
		req.AddCookie(c)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 on POST /api/settings with session cookie, got %d", w.Code)
	}

	// 8. Lock session invalidates cookie
	req = httptest.NewRequest(http.MethodPost, "/api/auth/lock", nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 on lock, got %d", w.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/recordings/clear-failed", nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after lock, got %d", w.Code)
	}

	// 9. Remove PIN with current_pin
	req = httptest.NewRequest(http.MethodPost, "/api/auth/pin", bytes.NewBufferString(`{"current_pin":"1234","new_pin":""}`))
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 removing PIN, got %d: %s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &st)
	if st["pin_enabled"] {
		t.Fatalf("expected pin_enabled=false after removal, got %+v", st)
	}
}
