package db

import (
	"os"
	"testing"
	"time"
)

func TestPruneExpiredEPG(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "dvb-db-prune-test-*")
	if err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	database, err := Open(tmpDir)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	ch := &Channel{
		Name:           "Test Ch",
		Number:         1,
		Frequency:      506000000,
		DeliverySystem: "DVBT2",
		ServiceID:      101,
		Enabled:        true,
	}
	if err := database.SaveChannel(ch); err != nil {
		t.Fatalf("upsert channel: %v", err)
	}

	now := time.Now().UTC()
	oldEvent := EPGEvent{
		ChannelID: ch.ID,
		EventID:   1,
		StartTime: now.Add(-72 * time.Hour),
		EndTime:   now.Add(-70 * time.Hour),
		Titles:    map[string]string{"eng": "Old Show"},
	}
	recentEvent := EPGEvent{
		ChannelID: ch.ID,
		EventID:   2,
		StartTime: now.Add(-1 * time.Hour),
		EndTime:   now.Add(1 * time.Hour),
		Titles:    map[string]string{"eng": "Current Show"},
	}
	if err := database.SaveEPGEvents([]EPGEvent{oldEvent, recentEvent}); err != nil {
		t.Fatalf("save epg events: %v", err)
	}

	deleted, err := database.PruneExpiredEPG(now.Add(-48 * time.Hour))
	if err != nil {
		t.Fatalf("prune expired epg: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("expected 1 deleted event, got %d", deleted)
	}

	remaining, err := database.GetAllEPG(now.Add(-100*time.Hour), now.Add(24*time.Hour))
	if err != nil {
		t.Fatalf("get all epg: %v", err)
	}
	if len(remaining) != 1 || remaining[0].EventID != 2 {
		t.Fatalf("expected only recent event (ID 2) to remain, got %+v", remaining)
	}
}
