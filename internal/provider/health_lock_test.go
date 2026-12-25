package provider

import (
	"sync"
	"testing"
	"time"
)

// IsHealthyModel is on every dispatch, and its first pass used to read the
// circuit state without the tracker's lock — while other requests recorded
// failures and successes, the half-open probe gate wrote its mark, and the
// fleet sync folded another replica's circuits in, all under that lock. The
// race detector reports an unlocked read only when it runs; without it this
// test still drives every writer against the readers (a map read during a
// write is a fatal error either way), and a lock taken twice is a deadlock.
func TestHealthTracker_IsHealthyModelReadsUnderTheLock(t *testing.T) {
	t.Parallel()
	const name, model = "busy", "busy-model"
	trackers := make([]*HealthTracker, 4)
	for i := range trackers {
		// A cooldown shorter than the test: the circuits are half-open
		// throughout, so every pass of IsHealthyModel runs in full.
		trackers[i] = NewHealthTrackerWithConfig(2, time.Millisecond)
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	live := func() bool {
		select {
		case <-stop:
			return false
		default:
			return true
		}
	}
	for _, h := range trackers {
		h := h
		for r := 0; r < 4; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; live(); i++ {
					h.IsHealthyModel(name, model)
					h.IsHealthy(name)
					h.CircuitState(name, model)
					if i%16 == 0 {
						h.Snapshot()
					}
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; live(); i++ {
				switch i % 7 {
				case 0:
					h.RecordTransientFailure(name, model, 0)
				case 1:
					h.RecordSuccessModel(name, model)
				case 2:
					h.RecordPersistentFailure(name, model, "model", 0)
				case 3:
					h.ApplyRemote(CircuitEvent{Action: CircuitEventOpen, Record: CircuitRecord{Key: name, Kind: "transient", Until: time.Now().Add(time.Millisecond)}})
				case 4:
					h.ApplyRemote(CircuitEvent{Action: CircuitEventClose, Record: CircuitRecord{Key: name}})
				case 5:
					h.ClearProbe(name, model)
				default:
					h.RecordRateLimitFailure(name, model, 0)
					h.RecordCause(name, model, "server", "boom")
				}
			}
		}()
	}
	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()

	// The tracker still answers, and a cleared circuit is healthy.
	for _, h := range trackers {
		h.ClearProbe(name, model)
		h.ForceClear(name, model)
		if !h.IsHealthyModel(name, model) {
			t.Fatal("a cleared circuit must be healthy")
		}
	}
}
