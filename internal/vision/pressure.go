package vision

import (
	"github.com/WPUIAI/uiai-engine/internal/events"
	"log"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// C-010-11 — pressure-based recycle thresholds.
// Chrome trees bloat well before screenshot counts trip; recycle on resident
// memory too. Default 1.5 GiB, overridable via UIAI_RECYCLE_RSS_MB.
var (
	RecycleRSSBytes atomic.Int64
	recycleRSSOnce  sync.Once
)

func init() { initRecycleRSS() }

func initRecycleRSS() {
	mb := int64(4096)
	if v := strings.TrimSpace(os.Getenv("UIAI_RECYCLE_RSS_MB")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 64 {
			mb = n
		}
	}
	RecycleRSSBytes.Store(mb * 1024 * 1024)
}

// shouldRecycleByPressure reports whether the browser tree exceeded the RSS budget.
func (p *Pool) shouldRecycleByPressure() bool {
	limit := RecycleRSSBytes.Load()
	p.mu.Lock()
	pid := p.browserPID
	p.mu.Unlock()
	if limit <= 0 || pid <= 0 {
		return false
	}
	rss := treeRSSKB(pid)
	p.mu.Lock()
	if p.browserPID != pid {
		p.mu.Unlock()
		return false
	}
	p.rssSampleKB, p.rssSamplePID, p.rssSampleAt = rss, pid, time.Now().UTC()
	p.mu.Unlock()
	// Compare KiB against the byte budget without overflowing rss*1024.
	return rss > 0 && rss > limit/1024
}

func rssMeasurementSupported() bool {
	return runtime.GOOS == "linux" || runtime.GOOS == "darwin" || runtime.GOOS == "windows"
}

// Caller holds p.mu. Health reads cached observations, never spawning ps.
func (p *Pool) rssPressureSnapshotLocked() map[string]any {
	limit := RecycleRSSBytes.Load()
	if limit < 0 {
		limit = 0
	}
	state := "pending"
	switch {
	case !rssMeasurementSupported():
		state = "unsupported"
	case limit == 0:
		state = "disabled"
	case p.browser == nil || p.browserPID <= 0:
		state = "no_browser"
	case p.rssSampleAt.IsZero() || p.rssSamplePID != p.browserPID:
		state = "pending"
	case p.rssSampleKB <= 0:
		state = "unavailable"
	default:
		state = "sampled"
	}
	out := map[string]any{"measurement": state, "protection_active": state == "sampled", "limit_bytes": limit, "rss_kib": int64(0)}
	if p.rssSamplePID == p.browserPID {
		if p.rssSampleKB > 0 {
			out["rss_kib"] = p.rssSampleKB
		}
		if !p.rssSampleAt.IsZero() {
			out["attempted_at"] = p.rssSampleAt.Format(time.RFC3339Nano)
		}
	}
	return out
}

// procTreeRSSKB sums resident memory of pid and all descendants via procfs.
func procTreeRSSKB(pid int) int64 {
	seen := map[int]bool{}
	var walk func(int) int64
	walk = func(p int) int64 {
		if seen[p] {
			return 0
		}
		seen[p] = true
		var total int64
		if data, err := os.ReadFile("/proc/" + itoa(p) + "/status"); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if strings.HasPrefix(line, "VmRSS:") {
					fields := strings.Fields(line)
					if len(fields) >= 2 {
						if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
							total += kb
						}
					}
					break
				}
			}
		}
		if entries, err := os.ReadDir("/proc/" + itoa(p) + "/task"); err == nil {
			for _, e := range entries {
				ch, err := os.ReadFile("/proc/" + itoa(p) + "/task/" + e.Name() + "/children")
				if err != nil {
					continue
				}
				for _, f := range strings.Fields(string(ch)) {
					if cpid, err := strconv.Atoi(f); err == nil {
						total += walk(cpid)
					}
				}
			}
		}
		return total
	}
	return walk(pid)
}

func itoa(i int) string { return strconv.Itoa(i) }

// StartPressureRecycler ticks and recycles on memory pressure (C-010-11).
func (p *Pool) StartPressureRecycler(every time.Duration) {
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for range t.C {
			p.mu.Lock()
			alive := p.browser != nil && p.browserPID > 0
			p.mu.Unlock()
			if !alive {
				continue
			}
			if p.shouldRecycleByPressure() {
				p.mu.Lock()
				active := p.active
				p.mu.Unlock()
				if active > 0 && p.rssSampleKB < 8*1024*1024 {
					log.Printf("[vision] RSS above budget but %d sessions active — deferring recycle", active)
					continue
				}
				log.Printf("[vision] Pressure recycle triggered (tree RSS above budget)")
				p.scheduleDrainRestart("rss_pressure")
			}
		}
	}()
}

// scheduleDrainRestart waits for active pages to drain, then restarts Chrome.
func (p *Pool) scheduleDrainRestart(reason string) {
	events.Emit("browser.restarted", map[string]any{"reason": reason}, []string{"browser_fleet"}, nil)
	go func() {
		for i := 0; i < 30; i++ {
			p.mu.Lock()
			active := p.active
			p.mu.Unlock()
			if active == 0 {
				break
			}
			time.Sleep(time.Second)
		}
		p.mu.Lock()
		zero := p.active == 0
		p.mu.Unlock()
		// restartBrowser takes p.mu internally; never call it while holding
		// p.mu — sync.Mutex is not reentrant and this deadlocked the pool
		// (2026-09-11 OVH outage: every session open blocked forever after
		// an RSS-pressure recycle with zero active pages).
		if zero {
			log.Printf("[vision] Recycling Chrome (%s)", reason)
			if err := p.restartBrowserSafe(); err != nil {
				log.Printf("[vision] Browser restart after recycle (%s) failed: %v", reason, err)
			}
		}
	}()
}
