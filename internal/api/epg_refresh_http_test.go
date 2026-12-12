package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"dvb-web/internal/tuner"
)

func TestEPGRefreshStartAndStopEndpoints(t *testing.T) {
	server, database, pool, rec, tmpDir := setupTestServer(t)
	defer os.RemoveAll(tmpDir)
	defer database.Close()
	defer rec.Stop()
	defer pool.StopAll()

	mux := http.NewServeMux()
	server.RegisterRoutes(mux, "")

	// 1. Start EPG refresh
	req := httptest.NewRequest(http.MethodPost, "/api/epg/refresh", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d: %s", rr.Code, rr.Body.String())
	}

	var startStatus tuner.EPGRefreshStatus
	if err := json.Unmarshal(rr.Body.Bytes(), &startStatus); err != nil {
		t.Fatalf("failed to decode status: %v", err)
	}
	if !startStatus.Running {
		t.Fatalf("expected Running=true immediately after start")
	}

	// 2. Starting again while running should return 409 Conflict
	req2 := httptest.NewRequest(http.MethodPost, "/api/epg/refresh", nil)
	rr2 := httptest.NewRecorder()
	mux.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when already running, got %d", rr2.Code)
	}

	// 3. Stop EPG refresh
	reqStop := httptest.NewRequest(http.MethodPost, "/api/epg/refresh/stop", nil)
	rrStop := httptest.NewRecorder()
	mux.ServeHTTP(rrStop, reqStop)
	if rrStop.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on stop, got %d", rrStop.Code)
	}

	// 4. Wait briefly and verify status becomes not running
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		reqSt := httptest.NewRequest(http.MethodGet, "/api/epg/refresh/status", nil)
		rrSt := httptest.NewRecorder()
		mux.ServeHTTP(rrSt, reqSt)
		if rrSt.Code != http.StatusOK {
			t.Fatalf("expected 200 OK on status, got %d", rrSt.Code)
		}
		var st tuner.EPGRefreshStatus
		if err := json.Unmarshal(rrSt.Body.Bytes(), &st); err != nil {
			t.Fatalf("decode status: %v", err)
		}
		if !st.Running {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("EPG refresh did not stop within timeout")
}
