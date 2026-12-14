package main

import (
	"sync"
	"testing"
	"time"
)

func TestMotionTracker_AllTagsAndCooldownByEPCAntenna(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	mt := NewMotionTracker(2 * time.Second)
	mt.nowFn = func() time.Time { return now }

	// 1. Arbitrary EPCs (not just TargetEPCHex) must be emitted immediately on first sight.
	epcA := "e28011700000020a1b2c3d4e"
	epcB := "3034257bf4603a4000000001"

	emit, hits := mt.ShouldEmit(RawTagItem{EPCHex: epcA, AntennaID: 1, PeakRSSI: -45})
	if !emit || hits != 1 {
		t.Fatalf("expected epcA first read to emit (emit=%v, hits=%d)", emit, hits)
	}

	emit, hits = mt.ShouldEmit(RawTagItem{EPCHex: epcB, AntennaID: 1, PeakRSSI: -60})
	if !emit || hits != 2 {
		t.Fatalf("expected epcB first read to emit (emit=%v, hits=%d)", emit, hits)
	}

	// 2. Repeated reads of epcA on antenna 1 within cooldown must be suppressed, even with RSSI jitter.
	now = now.Add(50 * time.Millisecond)
	emit, _ = mt.ShouldEmit(RawTagItem{EPCHex: epcA, AntennaID: 1, PeakRSSI: -42})
	if emit {
		t.Fatalf("expected epcA on antenna 1 within cooldown to be suppressed")
	}

	now = now.Add(500 * time.Millisecond)
	emit, _ = mt.ShouldEmit(RawTagItem{EPCHex: epcA, AntennaID: 1, PeakRSSI: -49})
	if emit {
		t.Fatalf("expected epcA on antenna 1 still within cooldown to be suppressed")
	}

	// 3. Antenna change for epcA must emit immediately even within cooldown.
	now = now.Add(100 * time.Millisecond)
	emit, _ = mt.ShouldEmit(RawTagItem{EPCHex: epcA, AntennaID: 2, PeakRSSI: -52})
	if !emit {
		t.Fatalf("expected epcA antenna change (1 -> 2) to emit immediately")
	}

	// 4. Same antenna 2 immediately after must be suppressed.
	now = now.Add(100 * time.Millisecond)
	emit, _ = mt.ShouldEmit(RawTagItem{EPCHex: epcA, AntennaID: 2, PeakRSSI: -53})
	if emit {
		t.Fatalf("expected epcA on antenna 2 within cooldown to be suppressed")
	}

	// 5. After cooldown elapses, epcA on antenna 1 emits again.
	now = now.Add(2 * time.Second)
	emit, _ = mt.ShouldEmit(RawTagItem{EPCHex: epcA, AntennaID: 1, PeakRSSI: -46})
	if !emit {
		t.Fatalf("expected epcA on antenna 1 to emit after cooldown")
	}
}

func TestAgent_HandleTagItem_NoFilterAndSpacedEmissions(t *testing.T) {
	spacing := 25 * time.Millisecond

	var mu sync.Mutex
	var emitted []RawTagItem
	var emitTimes []time.Time
	done := make(chan struct{})

	agent := &Agent{
		macAddr:     "00:50:F9:D1:0A:2B",
		nodeID:      CanonicalNodeID,
		powerDbm:    18,
		tracker:     NewMotionTracker(2 * time.Second),
		emitQueue:   make(chan RawTagItem, 32),
		emitSpacing: spacing,
		stopChan:    make(chan struct{}),
		emitFn: func(item RawTagItem) {
			mu.Lock()
			emitted = append(emitted, item)
			emitTimes = append(emitTimes, time.Now())
			count := len(emitted)
			mu.Unlock()
			if count == 4 {
				close(done)
			}
		},
	}
	defer agent.stop()

	// Simulate a burst of 4 distinct EPCs + 8 duplicate reads arriving in one RO_ACCESS_REPORT.
	epcs := []string{
		"e28011700000020a00000001",
		"e28011700000020a00000002",
		"e28011700000020a00000003",
		"e28011700000020a00000004",
	}
	for round := 0; round < 3; round++ {
		for _, epc := range epcs {
			agent.handleTagItem(RawTagItem{
				Timestamp: time.Now().UTC(),
				AntennaID: 1,
				PeakRSSI:  -50 - float64(round),
				Channel:   1,
				EPCHex:    epc,
			})
		}
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		mu.Lock()
		got := len(emitted)
		mu.Unlock()
		t.Fatalf("timed out waiting for 4 spaced emissions, got %d", got)
	}

	// Give a brief moment to ensure no extra duplicate emissions sneak through.
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()

	if len(emitted) != 4 {
		t.Fatalf("expected exactly 4 deduplicated emissions, got %d", len(emitted))
	}

	for i := 1; i < len(emitTimes); i++ {
		gap := emitTimes[i].Sub(emitTimes[i-1])
		// Allow slight timer jitter on loaded hosts, but verify spacing is enforced.
		if gap < spacing-5*time.Millisecond {
			t.Fatalf("expected emission %d to be spaced by >= %v, got %v", i, spacing, gap)
		}
	}
}
