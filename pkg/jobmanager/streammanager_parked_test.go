package jobmanager

// Tests for Change 1 of reconnect-catchup-resilience: a parked
// disconnected-diskbuffer stream repeats its status report while disconnected,
// stops reporting after reconnect, and clears stale drain progress on
// ClientDisconnected.

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LannCo/remoteterm/pkg/wshrpc"
)

func countDiskBufferReports(reports []wshrpc.CommandStreamStatusData) int {
	count := 0
	for _, r := range reports {
		if r.State == wshrpc.StreamStateDiskBuffer {
			count++
		}
	}
	return count
}

func TestParkedDiskBufferReportRepeats(t *testing.T) {
	oldInterval := stallWatchdogInterval
	stallWatchdogInterval = 10 * time.Millisecond
	t.Cleanup(func() { stallWatchdogInterval = oldInterval })
	withShortRetryThresholds(t, 2, time.Minute)

	sm := MakeStreamManager()
	sm.SetJobId("job-parked-repeat")
	defer sm.Close()

	var mu sync.Mutex
	var reports []wshrpc.CommandStreamStatusData
	sm.SetStatusFn(func(data wshrpc.CommandStreamStatusData) {
		mu.Lock()
		reports = append(reports, data)
		mu.Unlock()
	})

	sm.AttachReader(strings.NewReader(strings.Repeat("x", 1024)))
	time.Sleep(50 * time.Millisecond)
	if _, err := sm.ClientConnected("stream-parked", &alwaysFailSender{}, CwndSize, 0); err != nil {
		t.Fatalf("ClientConnected: %v", err)
	}

	waitCond(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return countDiskBufferReports(reports) >= 2
	})

	mu.Lock()
	diskReports := countDiskBufferReports(reports)
	for _, r := range reports {
		if r.State == wshrpc.StreamStateDiskBuffer {
			if r.JobId != "job-parked-repeat" {
				t.Errorf("report JobId=%q, want job-parked-repeat", r.JobId)
			}
			if r.StreamId != "stream-parked" {
				t.Errorf("report StreamId=%q, want stream-parked", r.StreamId)
			}
		}
	}
	mu.Unlock()
	if diskReports < 2 {
		t.Fatalf("expected at least 2 disconnected-diskbuffer reports, got %d", diskReports)
	}

	sm.lock.Lock()
	parked := sm.parkedOnDiskBuffer
	sm.lock.Unlock()
	if !parked {
		t.Fatal("expected parkedOnDiskBuffer true while parked")
	}
}

func TestParkedReportStopsAfterReconnect(t *testing.T) {
	oldInterval := stallWatchdogInterval
	stallWatchdogInterval = 10 * time.Millisecond
	t.Cleanup(func() { stallWatchdogInterval = oldInterval })
	withShortRetryThresholds(t, 2, time.Minute)

	sm := MakeStreamManager()
	sm.SetJobId("job-parked-reconnect")
	defer sm.Close()

	var mu sync.Mutex
	var reports []wshrpc.CommandStreamStatusData
	sm.SetStatusFn(func(data wshrpc.CommandStreamStatusData) {
		mu.Lock()
		reports = append(reports, data)
		mu.Unlock()
	})

	sm.AttachReader(strings.NewReader(strings.Repeat("x", 1024)))
	time.Sleep(50 * time.Millisecond)
	if _, err := sm.ClientConnected("stream-parked", &alwaysFailSender{}, CwndSize, 0); err != nil {
		t.Fatalf("ClientConnected: %v", err)
	}

	waitCond(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return countDiskBufferReports(reports) >= 2
	})

	// Let any report emitted by a tick that raced the reconnect land before
	// taking the baseline.
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	before := countDiskBufferReports(reports)
	mu.Unlock()

	if _, err := sm.ClientConnected("stream-parked-2", &failThenSucceedSender{}, CwndSize, 0); err != nil {
		t.Fatalf("ClientConnected after reconnect: %v", err)
	}

	sm.lock.Lock()
	parked := sm.parkedOnDiskBuffer
	sm.lock.Unlock()
	if parked {
		t.Fatal("expected parkedOnDiskBuffer false after reconnect")
	}

	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	after := countDiskBufferReports(reports)
	mu.Unlock()
	if after != before {
		t.Fatalf("expected no further disconnected-diskbuffer reports after reconnect, before=%d after=%d", before, after)
	}
}

func TestClientDisconnectedClearsDrainProgress(t *testing.T) {
	sm := MakeStreamManager()
	sm.SetJobId(t.Name())
	defer sm.Close()

	if _, err := sm.ClientConnected("stream-drain-clear", &failThenSucceedSender{}, CwndSize, 0); err != nil {
		t.Fatalf("ClientConnected: %v", err)
	}

	sm.lock.Lock()
	sm.DrainActive = true
	sm.DrainTotalBytes = 100
	sm.DrainRemainingBytes = 50
	sm.lock.Unlock()

	sm.ClientDisconnected()

	active, total, remaining := sm.GetDrainProgress()
	if active || total != 0 || remaining != 0 {
		t.Fatalf("GetDrainProgress after disconnect = (%v, %d, %d), want (false, 0, 0)", active, total, remaining)
	}
}
