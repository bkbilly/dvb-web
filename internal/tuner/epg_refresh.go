package tuner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"time"

	"dvb-web/internal/db"
	"dvb-web/internal/epg"
)

const (
	epgMuxMinDwell   = 4 * time.Second
	epgMuxMaxDwell   = 18 * time.Second
	epgMuxIdleSettle = 2 * time.Second
)

// EPGRefreshStatus describes the live progress of an EPG refresh job.
type EPGRefreshStatus struct {
	Running      bool     `json:"running"`
	Progress     int      `json:"progress"`
	CurrentFreq  int64    `json:"current_freq"`
	CurrentIndex int      `json:"current_index"`
	TotalFreqs   int      `json:"total_freqs"`
	Channels     []string `json:"channels"`
	StatusText   string   `json:"status_text"`
	Error        string   `json:"error,omitempty"`
}

type epgMultiplex struct {
	freq         int64
	bw           int
	deliverySys  string
	channels     []db.Channel
	names        []string
	missingCount int
	totalEvents  int
}

// AllTunersIdle returns true if at least one enabled tuner exists and no tuner
// is currently streaming to viewers, recording, scanning, or refreshing EPG.
func (p *Pool) AllTunersIdle() bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	hasEnabled := false
	for _, t := range p.tuners {
		t.mu.Lock()
		if t.Enabled {
			hasEnabled = true
		}
		busy := len(t.viewers) > 0 || t.activeRecording != nil || t.status == "scanning" || t.status == "epg_refresh"
		t.mu.Unlock()
		if busy {
			return false
		}
	}
	return hasEnabled
}

func (p *Pool) preemptEPGRefreshIfActive() bool {
	p.epgRefreshMu.Lock()
	cancel := p.epgRefreshCancel
	done := p.epgRefreshDone
	p.epgRefreshMu.Unlock()

	if cancel == nil {
		return false
	}

	log.Printf("[TunerPool] Preempting active EPG refresh for live stream or recording")
	cancel()
	if done != nil {
		<-done
	}
	return true
}

// RefreshEPG tunes an idle tuner across every unique multiplex frequency of enabled
// channels and collects EIT EPG data until complete or cancelled via ctx.
func (p *Pool) RefreshEPG(ctx context.Context, onProgress func(EPGRefreshStatus)) error {
	channels, err := p.db.ListChannels()
	if err != nil {
		return fmt.Errorf("failed to list channels: %w", err)
	}
	if len(channels) == 0 {
		return errors.New("no channels configured to refresh")
	}

	muxMap := make(map[int64]*epgMultiplex)
	channelMap := make(map[int]int64)
	for _, c := range channels {
		channelMap[c.ServiceID] = c.ID
		if c.ServiceID >= 3100 && c.ServiceID <= 3700 {
			channelMap[c.ServiceID-2000] = c.ID
		} else if c.ServiceID >= 1100 && c.ServiceID <= 1700 {
			channelMap[c.ServiceID+2000] = c.ID
		}

		if !c.Enabled || c.Frequency <= 0 {
			continue
		}
		m, ok := muxMap[c.Frequency]
		if !ok {
			bw := c.Bandwidth
			if bw <= 0 {
				bw = 8000000
			}
			deliv := c.DeliverySystem
			if deliv == "" {
				deliv = "DVBT2"
			}
			m = &epgMultiplex{
				freq:        c.Frequency,
				bw:          bw,
				deliverySys: deliv,
			}
			muxMap[c.Frequency] = m
		}
		m.channels = append(m.channels, c)
		m.names = append(m.names, c.Name)
	}

	if len(muxMap) == 0 {
		return errors.New("no enabled channels with valid frequencies to refresh")
	}

	multiplexes := make([]*epgMultiplex, 0, len(muxMap))
	for _, m := range muxMap {
		multiplexes = append(multiplexes, m)
	}

	// Prioritize multiplexes that have channels missing upcoming EPG data
	now := time.Now()
	upcomingEvents, _ := p.db.GetAllEPG(now, now.Add(7*24*time.Hour))
	eventCounts := make(map[int64]int)
	for _, ev := range upcomingEvents {
		eventCounts[ev.ChannelID]++
	}
	sortMultiplexesByMissingEPG(multiplexes, eventCounts)

	// Acquire an idle enabled tuner
	p.mu.Lock()
	var target *Tuner
	for _, t := range p.tuners {
		t.mu.Lock()
		if t.Enabled && (t.status == "idle" || (t.status == "active" && len(t.viewers) == 0 && t.activeRecording == nil)) {
			if t.idleTimer != nil {
				t.idleTimer.Stop()
				t.idleTimer = nil
			}
			if t.status == "active" {
				t.stopHardwareLocked()
			}
			t.status = "epg_refresh"
			t.currentChannel = "EPG Refresh"
			t.currentFrequency = 0
			target = t
			t.mu.Unlock()
			break
		}
		t.mu.Unlock()
	}
	p.mu.Unlock()

	if target == nil {
		return ErrAllTunersBusy
	}

	innerCtx, innerCancel := context.WithCancel(ctx)
	done := make(chan struct{})
	p.epgRefreshMu.Lock()
	p.epgRefreshCancel = innerCancel
	p.epgRefreshDone = done
	p.epgRefreshMu.Unlock()

	defer func() {
		innerCancel()
		target.mu.Lock()
		if target.demuxFD > 0 {
			StopDemuxWildcard(target.demuxFD)
			target.demuxFD = 0
		}
		if target.dvrFD > 0 {
			_ = closeDeviceFD(target.dvrFD)
			target.dvrFD = 0
		}
		target.status = "idle"
		target.currentChannel = ""
		target.currentFrequency = 0
		target.mu.Unlock()

		p.epgRefreshMu.Lock()
		p.epgRefreshCancel = nil
		p.epgRefreshDone = nil
		p.epgRefreshMu.Unlock()
		close(done)
	}()

	total := len(multiplexes)
	var retryMuxes []*epgMultiplex

	for idx, mux := range multiplexes {
		if err := innerCtx.Err(); err != nil {
			return err
		}

		pct := int(float64(idx) / float64(total) * 100)
		if onProgress != nil {
			onProgress(EPGRefreshStatus{
				Running:      true,
				Progress:     pct,
				CurrentFreq:  mux.freq,
				CurrentIndex: idx + 1,
				TotalFreqs:   total,
				Channels:     mux.names,
				StatusText:   fmt.Sprintf("Collecting EPG on %.1f MHz (%d/%d)...", float64(mux.freq)/1e6, idx+1, total),
			})
		}

		eventsParsed, err := p.refreshSingleMultiplex(innerCtx, target, mux, channelMap)
		if err != nil {
			return err
		}
		if eventsParsed == 0 {
			retryMuxes = append(retryMuxes, mux)
		}

		if onProgress != nil {
			donePct := int(float64(idx+1) / float64(total) * 100)
			if len(retryMuxes) > 0 && donePct >= 95 {
				donePct = 95
			}
			onProgress(EPGRefreshStatus{
				Running:      true,
				Progress:     donePct,
				CurrentFreq:  mux.freq,
				CurrentIndex: idx + 1,
				TotalFreqs:   total,
				Channels:     mux.names,
				StatusText:   fmt.Sprintf("Completed %.1f MHz (%d/%d)", float64(mux.freq)/1e6, idx+1, total),
			})
		}
	}

	// Single retry pass for multiplexes that yielded 0 events on the first pass
	for rIdx, mux := range retryMuxes {
		if err := innerCtx.Err(); err != nil {
			return err
		}
		if onProgress != nil {
			onProgress(EPGRefreshStatus{
				Running:      true,
				Progress:     95 + int(float64(rIdx)/float64(len(retryMuxes))*4),
				CurrentFreq:  mux.freq,
				CurrentIndex: rIdx + 1,
				TotalFreqs:   len(retryMuxes),
				Channels:     mux.names,
				StatusText:   fmt.Sprintf("Retrying %.1f MHz (%d/%d)...", float64(mux.freq)/1e6, rIdx+1, len(retryMuxes)),
			})
		}

		eventsParsed, err := p.refreshSingleMultiplex(innerCtx, target, mux, channelMap)
		if err != nil {
			return err
		}
		if eventsParsed == 0 {
			log.Printf("[EPGRefresh] %.2f MHz still yielded 0 events after retry (channels: %v)", float64(mux.freq)/1e6, mux.names)
		}
	}

	return nil
}

func (p *Pool) refreshSingleMultiplex(ctx context.Context, target *Tuner, mux *epgMultiplex, baseChannelMap map[int]int64) (int, error) {
	target.mu.Lock()
	target.currentFrequency = mux.freq
	target.mu.Unlock()

	if p.epgParser != nil {
		p.epgParser.ResetSectionTracker()
	}

	// Prioritize channels belonging to the currently tuned multiplex in case of ServiceID collisions
	muxChannelMap := make(map[int]int64, len(baseChannelMap))
	for k, v := range baseChannelMap {
		muxChannelMap[k] = v
	}
	for _, c := range mux.channels {
		muxChannelMap[c.ServiceID] = c.ID
		if c.ServiceID >= 3100 && c.ServiceID <= 3700 {
			muxChannelMap[c.ServiceID-2000] = c.ID
		} else if c.ServiceID >= 1100 && c.ServiceID <= 1700 {
			muxChannelMap[c.ServiceID+2000] = c.ID
		}
	}

	if target.IsMock {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(400 * time.Millisecond):
		}
		epg.SeedMockEPG(p.db, mux.channels)
		return len(mux.channels), nil
	}

	if target.IsBDA {
		if err := p.collectEPGBDA(ctx, target, mux, muxChannelMap); err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			log.Printf("[EPGRefresh] BDA warning on %.2f MHz: %v", float64(mux.freq)/1e6, err)
		}
	} else {
		if err := p.collectEPGLinux(ctx, target, mux, muxChannelMap); err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			log.Printf("[EPGRefresh] DVB warning on %.2f MHz: %v", float64(mux.freq)/1e6, err)
		}
	}

	if p.epgParser != nil {
		_, eventsParsed, _ := p.epgParser.SectionStats()
		return eventsParsed, nil
	}
	return 0, nil
}

func (p *Pool) collectEPGLinux(ctx context.Context, t *Tuner, mux *epgMultiplex, channelMap map[int]int64) error {
	t.mu.Lock()
	if t.demuxFD > 0 {
		StopDemuxWildcard(t.demuxFD)
		t.demuxFD = 0
	}
	if t.dvrFD > 0 {
		_ = closeDeviceFD(t.dvrFD)
		t.dvrFD = 0
	}
	if t.frontendFD <= 0 {
		feFD, err := openFrontendDevice(t.FrontendPath)
		if err != nil {
			t.mu.Unlock()
			return fmt.Errorf("open frontend %s: %w", t.FrontendPath, err)
		}
		t.frontendFD = feFD
	}
	feFD := t.frontendFD
	t.mu.Unlock()

	locked, activeSys := TuneFrontendWithFallback(feFD, uint32(mux.freq), uint32(mux.bw), mux.deliverySys)
	if !locked {
		return fmt.Errorf("no signal lock on %.2f MHz (tried DVBT & DVBT2)", float64(mux.freq)/1e6)
	}
	if activeSys != mux.deliverySys {
		log.Printf("[EPGRefresh] %.2f MHz locked using fallback delivery system %s (stored: %s)", float64(mux.freq)/1e6, activeSys, mux.deliverySys)
	}

	dmxFD, err := StartDemuxWildcard(t.DemuxPath)
	if err != nil {
		return fmt.Errorf("start demux %s: %w", t.DemuxPath, err)
	}
	defer func() {
		StopDemuxWildcard(dmxFD)
		t.mu.Lock()
		if t.demuxFD == dmxFD {
			t.demuxFD = 0
		}
		t.mu.Unlock()
	}()

	dvrFD, err := openDVRDevice(t.DVRPath)
	if err != nil {
		return fmt.Errorf("open dvr %s: %w", t.DVRPath, err)
	}
	defer func() {
		_ = closeDeviceFD(dvrFD)
		t.mu.Lock()
		if t.dvrFD == dvrFD {
			t.dvrFD = 0
		}
		t.mu.Unlock()
	}()

	t.mu.Lock()
	t.demuxFD = dmxFD
	t.dvrFD = dvrFD
	t.mu.Unlock()

	// Drain stale packets from kernel buffer
	drainBuf := make([]byte, 64*1024)
	for {
		n, _ := drainDVRDevice(dvrFD, drainBuf)
		if n <= 0 {
			break
		}
	}

	buf := make([]byte, 188*256)
	var leftover []byte
	startTime := time.Now()
	deadline := startTime.Add(epgMuxMaxDwell)
	lastCheck := startTime

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, err := pollAndReadDVR(ctx, dvrFD, buf)
		if err != nil {
			return err
		}
		if n > 0 && p.epgParser != nil {
			cleanData, newLeftover := SanitizeAndSyncTS(buf[:n], leftover)
			leftover = newLeftover
			if len(cleanData) > 0 {
				p.epgParser.FeedTSChunk(cleanData, channelMap)
			}
		}

		if p.epgParser != nil && time.Since(lastCheck) >= 250*time.Millisecond {
			lastCheck = time.Now()
			if time.Since(startTime) >= epgMuxMinDwell {
				uniqueSections, eventsParsed, lastNewAt := p.epgParser.SectionStats()
				if uniqueSections > 0 && !lastNewAt.IsZero() && time.Since(lastNewAt) >= epgMuxIdleSettle {
					log.Printf("[EPGRefresh] %.2f MHz carousel settled (%d sections, %d events in %v)",
						float64(mux.freq)/1e6, uniqueSections, eventsParsed, time.Since(startTime).Round(100*time.Millisecond))
					break
				}
			}
		}
	}
	return nil
}

func (p *Pool) collectEPGBDA(ctx context.Context, t *Tuner, mux *epgMultiplex, channelMap map[int]int64) error {
	muxCtx, cancel := context.WithTimeout(ctx, epgMuxMaxDwell)
	defer cancel()

	tsQueue := make(chan []byte, 512)
	parseQueue := make(chan []byte, 256)

	go func() {
		for range tsQueue {
		}
	}()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for chunk := range parseQueue {
			if p.epgParser != nil {
				p.epgParser.FeedTSChunk(chunk, channelMap)
			}
		}
	}()

	if err := startBDATSPump(muxCtx, t, mux.freq, mux.bw, tsQueue, parseQueue); err != nil {
		close(tsQueue)
		close(parseQueue)
		<-done
		return err
	}

	<-muxCtx.Done()
	<-done
	return ctx.Err()
}

func sortMultiplexesByMissingEPG(multiplexes []*epgMultiplex, eventCounts map[int64]int) {
	for _, m := range multiplexes {
		m.missingCount = 0
		m.totalEvents = 0
		for _, ch := range m.channels {
			cnt := eventCounts[ch.ID]
			if cnt == 0 {
				m.missingCount++
			}
			m.totalEvents += cnt
		}
	}

	sort.Slice(multiplexes, func(i, j int) bool {
		if multiplexes[i].missingCount != multiplexes[j].missingCount {
			return multiplexes[i].missingCount > multiplexes[j].missingCount
		}
		if multiplexes[i].totalEvents != multiplexes[j].totalEvents {
			return multiplexes[i].totalEvents < multiplexes[j].totalEvents
		}
		return multiplexes[i].freq < multiplexes[j].freq
	})
}
