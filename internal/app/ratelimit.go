package app

import (
	"sort"
	"sync"
	"time"
)

// IPSlot identifies one distinct IP (id=0 = direct host IP; id>0 = a proxy from the proxy pool).
// Each slot independently tracks concurrency plus sliding-window RPM/RPH counts.
//
// Limits come from the cfg.PerIP* fields, defaulting to the empirically measured tolerance of a single Google IP:
//   - instantaneous concurrency: 5 (50 concurrent passes instantly in testing, but triggers sorry over the medium-to-long term)
//   - per minute: 30 (leaves 2x headroom for bursts)
//   - per hour: 80 (the low end of the measured 80-180 range, see below)
//
// There's no single number for how many times one exit can be hit; it's driven mainly by **connection
// strategy and exit quality**, with the only criterion being 302 -> /sorry/: concurrency 10 reusing the
// connection pool got 151/172/177, a new connection per request got 106/109 (both arms started together,
// same batch of exits, 80 seconds throughout, intra-arm spread only 3 and 5); 188 on a static IP.
//
// But **pacing matters more than any of these**: a gentle 10/minute pace ran 800 times straight across
// 110 minutes without once being blocked. Once blocked it's a hard block, recovering automatically in 106-121 minutes.
//
// So the rolling 1-hour hourWin window is a conservative assumption rather than a measured conclusion —
// the real threshold shape is closer to "block when burst-saturated, don't block when paced slowly" than
// to "N times per hour". The default takes the low end of the range, preferring to send less.
// Deployments that explicitly run at a low rate can raise RPH much higher.

type ipSlot struct {
	mu        sync.Mutex
	inflight  int
	minuteWin []int64 // unix timestamp (seconds) of each request in the sliding window
	hourWin   []int64
}

var (
	slotsMu sync.RWMutex
	slots   = map[int64]*ipSlot{} // proxy_id -> slot; 0 = direct
)

func getSlot(proxyID int64) *ipSlot {
	slotsMu.RLock()
	s, ok := slots[proxyID]
	slotsMu.RUnlock()
	if ok {
		return s
	}
	slotsMu.Lock()
	defer slotsMu.Unlock()
	if s, ok := slots[proxyID]; ok {
		return s
	}
	s = &ipSlot{}
	slots[proxyID] = s
	return s
}

// trySlotAcquire tries to take a slot; over the limit it returns false plus a reason code.
// A caller that gets true must call slotRelease() in a deferred call.
//
//	"concurrent" — instantaneous concurrency limit reached
//	"rpm"        — per-minute limit exceeded
//	"rph"        — per-hour limit exceeded
func trySlotAcquire(proxyID int64) (bool, string) {
	s := getSlot(proxyID)
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().Unix()
	// clear expired windows
	cutMin := now - 60
	cutHour := now - 3600
	s.minuteWin = pruneTimestamps(s.minuteWin, cutMin)
	s.hourWin = pruneTimestamps(s.hourWin, cutHour)

	if rtCfg().PerIPConcurrent > 0 && s.inflight >= rtCfg().PerIPConcurrent {
		return false, "concurrent"
	}
	if rtCfg().PerIPRPM > 0 && len(s.minuteWin) >= rtCfg().PerIPRPM {
		return false, "rpm"
	}
	if rtCfg().PerIPRPH > 0 && len(s.hourWin) >= rtCfg().PerIPRPH {
		return false, "rph"
	}

	s.inflight++
	s.minuteWin = append(s.minuteWin, now)
	s.hourWin = append(s.hourWin, now)
	return true, ""
}

// slotRelease releases the concurrency count (window counts expire naturally and aren't cleared here).
func slotRelease(proxyID int64) {
	s := getSlot(proxyID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inflight > 0 {
		s.inflight--
	}
}

// SlotUsage is used by the admin UI to display usage.
type SlotUsage struct {
	ProxyID   int64 `json:"proxy_id"`
	Inflight  int   `json:"inflight"`
	RPM       int   `json:"rpm"`
	RPH       int   `json:"rph"`
	LimitConc int   `json:"limit_concurrent"`
	LimitRPM  int   `json:"limit_rpm"`
	LimitRPH  int   `json:"limit_rph"`
}

func slotUsage(proxyID int64) SlotUsage {
	s := getSlot(proxyID)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	s.minuteWin = pruneTimestamps(s.minuteWin, now-60)
	s.hourWin = pruneTimestamps(s.hourWin, now-3600)
	return SlotUsage{
		ProxyID:   proxyID,
		Inflight:  s.inflight,
		RPM:       len(s.minuteWin),
		RPH:       len(s.hourWin),
		LimitConc: rtCfg().PerIPConcurrent,
		LimitRPM:  rtCfg().PerIPRPM,
		LimitRPH:  rtCfg().PerIPRPH,
	}
}

// allSlotUsage returns a usage snapshot of all slots (direct plus every proxy).
// allSlotUsage lists every IP slot that can currently **be scheduled**, including ones not used even once.
//
// Returning only the slots already in the slots map isn't enough: that map is lazily created on first use,
// so it's empty right after the service restarts and the "distance to the ban line" panel would be entirely
// blank — which is exactly the screen to watch most closely at deploy time. This enumerates by the same rules
// as acquireSlot: if proxies are configured, list only proxies (it won't fall back to direct when proxies
// exist), otherwise list direct.
func allSlotUsage() []SlotUsage {
	seen := map[int64]bool{}
	var ids []int64

	proxyMu.RLock()
	for _, p := range proxyCache {
		if p.Enabled {
			ids = append(ids, p.ID)
			seen[p.ID] = true
		}
	}
	hasProxies := len(ids) > 0
	proxyMu.RUnlock()

	if !hasProxies {
		ids = append(ids, 0)
		seen[0] = true
	}

	// also include slots that have counts but were removed from or disabled in the pool, otherwise their usage would vanish
	slotsMu.RLock()
	for id := range slots {
		if !seen[id] && (hasProxies == (id != 0)) {
			ids = append(ids, id)
		}
	}
	slotsMu.RUnlock()

	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	out := make([]SlotUsage, 0, len(ids))
	for _, id := range ids {
		out = append(out, slotUsage(id))
	}
	return out
}

func pruneTimestamps(ts []int64, cutoff int64) []int64 {
	// ts is appended in increasing time order; find the first position >= cutoff and cut off everything before it
	i := 0
	for i < len(ts) && ts[i] < cutoff {
		i++
	}
	if i == 0 {
		return ts
	}
	return ts[i:]
}
