package main

import (
	"sync"
	"time"
)

const (
	shareMasterRateBuckets    = 6
	shareMasterRateWindowSec  = 5
	shareMasterRateMaxIdleSec = 8
	shareEdgeRateMaxIdle      = 18 * time.Second
	shareEdgeRateMinInterval  = time.Second
	shareEdgeRateMaxInterval  = 30 * time.Second
)

type shareRateBucket struct {
	sec   int64
	bytes int64
}

// shareSessionRateTracker tracks per-session real-time outbound throughput in
// bytes/sec across both master-proxied responses and edge-node heartbeat
// reports without contending on shareUserRuntime.mu during stream writes.
type shareSessionRateTracker struct {
	mu              sync.Mutex
	masterBuckets   [shareMasterRateBuckets]shareRateBucket
	masterFirstSec  int64
	masterLastSec   int64
	edgeLastAt      time.Time
	edgeBytesPerSec int64
}

func (t *shareSessionRateTracker) addMasterBytes(n int64, now time.Time) {
	if t == nil || n <= 0 {
		return
	}
	sec := now.Unix()
	slot := int(((sec % shareMasterRateBuckets) + shareMasterRateBuckets) % shareMasterRateBuckets)
	t.mu.Lock()
	if t.masterLastSec == 0 || sec-t.masterLastSec > shareMasterRateMaxIdleSec {
		t.masterBuckets = [shareMasterRateBuckets]shareRateBucket{}
		t.masterFirstSec = sec
	}
	if t.masterBuckets[slot].sec != sec {
		t.masterBuckets[slot] = shareRateBucket{sec: sec, bytes: n}
	} else {
		t.masterBuckets[slot].bytes += n
	}
	if sec > t.masterLastSec {
		t.masterLastSec = sec
	}
	t.mu.Unlock()
}

func (t *shareSessionRateTracker) recordEdgeBytes(bytesOut int64, now time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if bytesOut <= 0 {
		if !t.edgeLastAt.IsZero() && now.Sub(t.edgeLastAt) > shareEdgeRateMaxIdle {
			t.edgeBytesPerSec = 0
		}
		return
	}
	dt := edgeAgentHeartbeatInterval
	if !t.edgeLastAt.IsZero() {
		elapsed := now.Sub(t.edgeLastAt)
		if elapsed >= shareEdgeRateMinInterval && elapsed <= shareEdgeRateMaxInterval {
			dt = elapsed
		} else if elapsed < shareEdgeRateMinInterval {
			dt = shareEdgeRateMinInterval
		}
	}
	t.edgeBytesPerSec = int64(float64(bytesOut) / dt.Seconds())
	t.edgeLastAt = now
}

func (t *shareSessionRateTracker) bytesPerSec(now time.Time) int64 {
	if t == nil {
		return 0
	}
	sec := now.Unix()
	t.mu.Lock()
	defer t.mu.Unlock()

	var masterRate int64
	if t.masterLastSec > 0 && sec-t.masterLastSec <= shareMasterRateMaxIdleSec {
		cutoff := sec - shareMasterRateWindowSec + 1
		var total int64
		for _, b := range t.masterBuckets {
			if b.sec >= cutoff && b.sec <= sec {
				total += b.bytes
			}
		}
		if total > 0 {
			span := sec - t.masterFirstSec + 1
			if span < 1 {
				span = 1
			}
			if span > shareMasterRateWindowSec {
				span = shareMasterRateWindowSec
			}
			masterRate = total / span
		}
	}

	var edgeRate int64
	if !t.edgeLastAt.IsZero() && now.Sub(t.edgeLastAt) <= shareEdgeRateMaxIdle && t.edgeBytesPerSec > 0 {
		edgeRate = t.edgeBytesPerSec
	}

	return masterRate + edgeRate
}

func (t *shareSessionRateTracker) reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.masterBuckets = [shareMasterRateBuckets]shareRateBucket{}
	t.masterFirstSec = 0
	t.masterLastSec = 0
	t.edgeLastAt = time.Time{}
	t.edgeBytesPerSec = 0
	t.mu.Unlock()
}

func (rt *shareUserRuntime) ensureSessionActivity(tokenHash string) *shareSessionActivity {
	if rt == nil || tokenHash == "" {
		return nil
	}
	rt.mu.RLock()
	act := rt.activity[tokenHash]
	rt.mu.RUnlock()
	if act != nil {
		return act
	}
	rt.mu.Lock()
	act = rt.activity[tokenHash]
	if act == nil {
		act = &shareSessionActivity{}
		rt.activity[tokenHash] = act
	}
	rt.mu.Unlock()
	return act
}

func (rt *shareUserRuntime) recordExternalSessionRate(tokenHash string, bytesOut int64, nodeID int64, now time.Time) {
	if rt == nil || tokenHash == "" || bytesOut < 0 {
		return
	}
	rt.mu.Lock()
	act := rt.activity[tokenHash]
	if entry, exists := rt.sessions[tokenHash]; exists && entry.egressNodeID != 0 &&
		(entry.balanceOrderRevision != 0 && entry.egressNodeID != nodeID || act != nil && act.edgeFullStopped) {
		rt.mu.Unlock()
		return
	}
	if act == nil {
		if bytesOut == 0 {
			rt.mu.Unlock()
			return
		}
		act = &shareSessionActivity{}
		rt.activity[tokenHash] = act
	}
	rt.mu.Unlock()
	act.rate.recordEdgeBytes(bytesOut, now)
}
