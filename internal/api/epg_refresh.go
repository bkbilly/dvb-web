package api

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"dvb-web/internal/tuner"
	"github.com/gorilla/websocket"
)

var (
	errEPGRefreshAlreadyRunning = errors.New("EPG refresh is already in progress")
	errTunersInUse              = errors.New("tuners are currently in use")
)

// BroadcastEPGRefreshProgress sends EPG refresh progress updates to all connected WebSocket clients.
func (s *Server) BroadcastEPGRefreshProgress(st tuner.EPGRefreshStatus) {
	msg, err := json.Marshal(map[string]interface{}{
		"event":  "epg_refresh_progress",
		"status": st,
	})
	if err != nil {
		return
	}

	s.wsMu.RLock()
	defer s.wsMu.RUnlock()
	for client := range s.wsClients {
		_ = client.writeMessage(websocket.TextMessage, msg)
	}
}

// GetEPGRefreshStatus returns a snapshot of the current EPG refresh job.
func (s *Server) GetEPGRefreshStatus() tuner.EPGRefreshStatus {
	s.epgRefreshMu.Lock()
	defer s.epgRefreshMu.Unlock()
	return s.epgRefreshStatus
}

// StartEPGRefresh starts an asynchronous EPG refresh across all enabled channel multiplexes.
func (s *Server) StartEPGRefresh(requireAllIdle bool) error {
	s.epgRefreshMu.Lock()
	if s.epgRefreshStatus.Running {
		s.epgRefreshMu.Unlock()
		return errEPGRefreshAlreadyRunning
	}
	if requireAllIdle && !s.tunerPool.AllTunersIdle() {
		s.epgRefreshMu.Unlock()
		return errTunersInUse
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.epgRefreshCancel = cancel
	s.epgRefreshStatus = tuner.EPGRefreshStatus{
		Running:    true,
		Progress:   0,
		StatusText: "Starting EPG refresh...",
	}
	initial := s.epgRefreshStatus
	s.epgRefreshMu.Unlock()

	s.BroadcastEPGRefreshProgress(initial)
	s.BroadcastTuners(s.tunerPool.GetStatus())

	go func() {
		err := s.tunerPool.RefreshEPG(ctx, func(st tuner.EPGRefreshStatus) {
			s.epgRefreshMu.Lock()
			s.epgRefreshStatus = st
			s.epgRefreshMu.Unlock()
			s.BroadcastEPGRefreshProgress(st)
		})

		s.epgRefreshMu.Lock()
		s.epgRefreshCancel = nil
		final := s.epgRefreshStatus
		final.Running = false
		if err == nil {
			if deleted, pruneErr := s.db.PruneExpiredEPG(time.Now().Add(-48 * time.Hour)); pruneErr == nil && deleted > 0 {
				log.Printf("[EPGRefresh] Pruned %d expired EPG events older than 48h", deleted)
			}
			final.Progress = 100
			final.Error = ""
			final.StatusText = "EPG refresh completed"
		} else if errors.Is(err, context.Canceled) {
			final.Error = ""
			final.StatusText = "EPG refresh stopped"
		} else {
			final.Error = err.Error()
			final.StatusText = "EPG refresh failed: " + err.Error()
		}
		s.epgRefreshStatus = final
		s.epgRefreshMu.Unlock()

		s.BroadcastEPGRefreshProgress(final)
		s.BroadcastTuners(s.tunerPool.GetStatus())
		if err == nil || errors.Is(err, context.Canceled) {
			s.BroadcastEPGUpdate(nil)
		}
	}()

	return nil
}

// StopEPGRefresh cancels an active EPG refresh job if one is running.
func (s *Server) StopEPGRefresh() bool {
	s.epgRefreshMu.Lock()
	defer s.epgRefreshMu.Unlock()
	if s.epgRefreshCancel != nil {
		s.epgRefreshCancel()
		return true
	}
	return false
}

func (s *Server) handleEPGRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if err := s.StartEPGRefresh(false); err != nil {
		if errors.Is(err, errEPGRefreshAlreadyRunning) || errors.Is(err, tuner.ErrAllTunersBusy) {
			jsonError(w, err.Error(), http.StatusConflict)
			return
		}
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jsonResponse(w, http.StatusAccepted, s.GetEPGRefreshStatus())
}

func (s *Server) handleEPGRefreshStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	stopped := s.StopEPGRefresh()
	jsonResponse(w, http.StatusOK, map[string]bool{"stopped": stopped})
}

func (s *Server) handleEPGRefreshStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	jsonResponse(w, http.StatusOK, s.GetEPGRefreshStatus())
}

func (s *Server) startEPGAutoRefreshScheduler() {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()

		for range ticker.C {
			s.checkAutoEPGRefresh(time.Now())
		}
	}()
}

func (s *Server) checkAutoEPGRefresh(now time.Time) {
	mode := s.db.GetSetting("epg_auto_refresh_mode", "disabled")
	if mode == "" || mode == "disabled" {
		return
	}

	timeStr := s.db.GetSetting("epg_auto_refresh_time", "03:00")
	dayStr := s.db.GetSetting("epg_auto_refresh_day", "0")
	lastRunStr := s.db.GetSetting("epg_auto_refresh_last_run", "")

	var lastRun time.Time
	if lastRunStr != "" {
		if parsed, err := time.Parse(time.RFC3339, lastRunStr); err == nil {
			lastRun = parsed.In(now.Location())
		}
	}

	if !shouldRunAutoEPGRefresh(now, mode, timeStr, dayStr, lastRun) {
		return
	}

	if err := s.StartEPGRefresh(true); err != nil {
		if !errors.Is(err, errEPGRefreshAlreadyRunning) {
			log.Printf("[EPG Auto-Refresh] Skipping scheduled refresh: %v", err)
		}
		return
	}

	log.Printf("[EPG Auto-Refresh] Started scheduled EPG refresh (mode=%s, time=%s)", mode, timeStr)
	_ = s.db.SetSetting("epg_auto_refresh_last_run", now.Format(time.RFC3339))
}

func shouldRunAutoEPGRefresh(now time.Time, mode, timeStr, dayStr string, lastRun time.Time) bool {
	if mode == "" || mode == "disabled" {
		return false
	}

	hour, minute := 3, 0
	if parts := strings.Split(strings.TrimSpace(timeStr), ":"); len(parts) == 2 {
		if h, err := strconv.Atoi(parts[0]); err == nil && h >= 0 && h <= 23 {
			hour = h
		}
		if m, err := strconv.Atoi(parts[1]); err == nil && m >= 0 && m <= 59 {
			minute = m
		}
	}

	scheduledToday := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())
	if now.Before(scheduledToday) {
		return false
	}
	if now.Sub(scheduledToday) >= 15*time.Minute {
		return false
	}
	if !lastRun.IsZero() && !lastRun.Before(scheduledToday) {
		return false
	}

	switch mode {
	case "daily":
		return true
	case "every_2_days":
		if lastRun.IsZero() {
			return true
		}
		return calendarDaysBetween(lastRun, now) >= 2
	case "every_3_days":
		if lastRun.IsZero() {
			return true
		}
		return calendarDaysBetween(lastRun, now) >= 3
	case "weekly":
		targetDay, err := strconv.Atoi(strings.TrimSpace(dayStr))
		if err != nil || targetDay < 0 || targetDay > 6 {
			targetDay = 0
		}
		return int(now.Weekday()) == targetDay
	default:
		return false
	}
}

func calendarDaysBetween(from, to time.Time) int {
	fromDay := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, to.Location())
	toDay := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, to.Location())
	return int(toDay.Sub(fromDay) / (24 * time.Hour))
}
