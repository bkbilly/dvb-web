package tuner

import (
	"context"
	"os"
	"testing"
	"time"

	"dvb-web/internal/db"
	"dvb-web/internal/epg"
	"dvb-web/internal/transcoder"
)

func TestSortMultiplexesByMissingEPG(t *testing.T) {
	muxFull := &epgMultiplex{
		freq: 474000000,
		channels: []db.Channel{
			{ID: 1, Name: "Ch1"},
			{ID: 2, Name: "Ch2"},
		},
	}
	muxPartialMissing := &epgMultiplex{
		freq: 506000000,
		channels: []db.Channel{
			{ID: 3, Name: "Ch3"},
			{ID: 4, Name: "Ch4"},
		},
	}
	muxAllMissing := &epgMultiplex{
		freq: 538000000,
		channels: []db.Channel{
			{ID: 5, Name: "Ch5"},
			{ID: 6, Name: "Ch6"},
		},
	}

	eventCounts := map[int64]int{
		1: 20,
		2: 15,
		3: 10,
		// 4, 5, 6 have 0 events
	}

	muxes := []*epgMultiplex{muxFull, muxPartialMissing, muxAllMissing}
	sortMultiplexesByMissingEPG(muxes, eventCounts)

	if muxes[0].freq != 538000000 {
		t.Fatalf("expected 538 MHz (2 missing) first, got %d", muxes[0].freq)
	}
	if muxes[1].freq != 506000000 {
		t.Fatalf("expected 506 MHz (1 missing) second, got %d", muxes[1].freq)
	}
	if muxes[2].freq != 474000000 {
		t.Fatalf("expected 474 MHz (0 missing) last, got %d", muxes[2].freq)
	}
}

func TestEPGRefreshPreemptionByRecording(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "dvb-tuner-preempt-test-*")
	if err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	database, err := db.Open(tmpDir)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	ch1 := &db.Channel{Name: "Ch1", Number: 1, Frequency: 506000000, DeliverySystem: "DVBT2", ServiceID: 101, Enabled: true}
	ch2 := &db.Channel{Name: "Ch2", Number: 2, Frequency: 538000000, DeliverySystem: "DVBT2", ServiceID: 201, Enabled: true}
	ch3 := &db.Channel{Name: "Ch3", Number: 3, Frequency: 570000000, DeliverySystem: "DVBT2", ServiceID: 301, Enabled: true}
	for _, ch := range []*db.Channel{ch1, ch2, ch3} {
		if err := database.SaveChannel(ch); err != nil {
			t.Fatalf("upsert channel: %v", err)
		}
	}

	epgP := epg.NewParser(database, nil)
	defer epgP.Stop()
	pool := NewPool(database, transcoder.NewDetector(), epgP, true)
	defer pool.StopAll()

	started := make(chan struct{})
	refreshErr := make(chan error, 1)
	go func() {
		var signaled bool
		refreshErr <- pool.RefreshEPG(context.Background(), func(st EPGRefreshStatus) {
			if !signaled && st.Running {
				signaled = true
				close(started)
			}
		})
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("RefreshEPG did not start in time")
	}

	// Recording should preempt the active EPG refresh and acquire the tuner
	recTuner, err := pool.AllocateRecording(ch1, &ActiveRecordingInfo{
		RecordingID: 1,
		ChannelID:   ch1.ID,
		ChannelName: ch1.Name,
		Title:       "Test Rec",
	})
	if err != nil {
		t.Fatalf("expected AllocateRecording to preempt EPG refresh, got err: %v", err)
	}
	pool.ReleaseRecording(recTuner.ID, ch1.ID, 1)

	select {
	case err := <-refreshErr:
		if err != context.Canceled {
			t.Fatalf("expected RefreshEPG to exit with context.Canceled after preemption, got: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RefreshEPG did not finish after preemption")
	}
}
