package jobcontroller

// Tests for reconnect-catchup-resilience: remote parked-stream recovery,
// hasActiveStream remote-state handling, drain progress lifecycle, and stable
// catch-up episode totals.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/LannCo/remoteterm/pkg/panichandler"
	"github.com/LannCo/remoteterm/pkg/remote"
	"github.com/LannCo/remoteterm/pkg/remote/conncontroller"
	"github.com/LannCo/remoteterm/pkg/remotetermobj"
	"github.com/LannCo/remoteterm/pkg/rtstore"
	"github.com/LannCo/remoteterm/pkg/streamclient"
	"github.com/LannCo/remoteterm/pkg/wshrpc"
	"github.com/LannCo/remoteterm/pkg/wshutil"
	"github.com/google/uuid"
)

func cleanupCatchupState(t *testing.T, jobId string) {
	t.Helper()
	t.Cleanup(func() {
		jobDrainProgress.Delete(jobId)
		jobDrainEpisode.Delete(jobId)
		jobStreamHealth.Delete(jobId)
		jobStreamIds.Delete(jobId)
		lastStreamRecoveryAttempt.Delete(jobId)
		lastAutoReconnectAttempt.Delete(jobId)
	})
}

func seedDrainProgress(jobId string, total, remaining int64) {
	jobDrainProgress.Set(jobId, drainProgressInfo{
		active:         true,
		totalBytes:     total,
		remainingBytes: remaining,
		lastEventAt:    time.Now(),
	})
	jobDrainEpisode.Set(jobId, drainEpisodeInfo{
		totalBytes:         total,
		lastRemainingBytes: remaining,
	})
}

func lastBlockJobStatusData(blockId string) *wshrpc.BlockJobStatusData {
	statusRecorder.lock.Lock()
	defer statusRecorder.lock.Unlock()
	var last *wshrpc.BlockJobStatusData
	for _, ev := range statusRecorder.events {
		if ev.BlockId == blockId {
			last = ev
		}
	}
	return last
}

func insertTestJob(t *testing.T, job *remotetermobj.Job) {
	t.Helper()
	if job.Meta == nil {
		job.Meta = remotetermobj.MetaMapType{}
	}
	if err := rtstore.DBInsert(context.Background(), job); err != nil {
		t.Fatalf("insert job: %v", err)
	}
}

func TestHandleStreamStatusReportTriggersRestartOnDiskBuffer(t *testing.T) {
	initStoreFixture(t)
	jobId, _ := makeRunningLocalJob(t)
	cleanupCatchupState(t, jobId)
	fake := &fakeJobManager{jobId: jobId}
	registerFakeJobManager(t, fake)
	SetJobConnStatus(jobId, JobConnStatus_Connected)
	jobStreamIds.Set(jobId, "stream-1")
	jobStreamHealth.Set(jobId, streamHealthInfo{active: true, streamId: "stream-1"})
	lastStreamRecoveryAttempt.Delete(jobId)

	HandleStreamStatusReport(wshrpc.CommandStreamStatusData{
		JobId:    jobId,
		StreamId: "stream-1",
		State:    wshrpc.StreamStateDiskBuffer,
	})

	restarted := waitForCondition(t, 3*time.Second, func() bool {
		st := fake.stats()
		health, healthOk := jobStreamHealth.GetEx(jobId)
		return st.prepareCount == 1 && st.startCount == 1 && hasActiveStream(health, healthOk) && health.streamId != "stream-1"
	})
	if !restarted {
		health, healthOk := jobStreamHealth.GetEx(jobId)
		t.Fatalf("expected one restart after diskbuffer report, stats=%+v health=%+v ok=%v", fake.stats(), health, healthOk)
	}
	if got := GetJobConnStatus(jobId); got != JobConnStatus_Connected {
		t.Fatalf("expected job to stay Connected, got %q", got)
	}
}

func TestHandleStreamStatusReportCooldown(t *testing.T) {
	initStoreFixture(t)
	jobId, _ := makeRunningLocalJob(t)
	cleanupCatchupState(t, jobId)
	fake := &fakeJobManager{jobId: jobId}
	registerFakeJobManager(t, fake)
	SetJobConnStatus(jobId, JobConnStatus_Connected)
	jobStreamIds.Set(jobId, "stream-1")
	jobStreamHealth.Set(jobId, streamHealthInfo{active: true, streamId: "stream-1"})
	lastStreamRecoveryAttempt.Delete(jobId)

	report := wshrpc.CommandStreamStatusData{
		JobId:    jobId,
		StreamId: "stream-1",
		State:    wshrpc.StreamStateDiskBuffer,
	}
	HandleStreamStatusReport(report)
	HandleStreamStatusReport(report)

	started := waitForCondition(t, 3*time.Second, func() bool {
		st := fake.stats()
		return st.prepareCount == 1 && st.startCount == 1
	})
	if !started {
		t.Fatalf("expected one restart after first report, stats=%+v", fake.stats())
	}
	time.Sleep(200 * time.Millisecond)
	st := fake.stats()
	if st.prepareCount != 1 || st.startCount != 1 {
		t.Fatalf("expected cooldown to suppress second recovery, stats=%+v", st)
	}
}

func TestHandleStreamStatusReportIgnoresStaleStream(t *testing.T) {
	initStoreFixture(t)
	jobId, _ := makeRunningLocalJob(t)
	cleanupCatchupState(t, jobId)
	fake := &fakeJobManager{jobId: jobId}
	registerFakeJobManager(t, fake)
	SetJobConnStatus(jobId, JobConnStatus_Connected)
	jobStreamIds.Set(jobId, "stream-2")
	jobStreamHealth.Set(jobId, streamHealthInfo{
		active:      true,
		streamId:    "stream-2",
		remoteState: wshrpc.StreamStateConnected,
	})
	lastStreamRecoveryAttempt.Delete(jobId)

	HandleStreamStatusReport(wshrpc.CommandStreamStatusData{
		JobId:    jobId,
		StreamId: "stream-1",
		State:    wshrpc.StreamStateDiskBuffer,
	})

	health, ok := jobStreamHealth.GetEx(jobId)
	if !ok {
		t.Fatal("jobStreamHealth entry missing")
	}
	if health.remoteState != wshrpc.StreamStateConnected {
		t.Fatalf("stale report updated remoteState to %q, want %q", health.remoteState, wshrpc.StreamStateConnected)
	}
	if health.streamId != "stream-2" {
		t.Fatalf("stale report changed streamId to %q, want stream-2", health.streamId)
	}
	if _, exists := lastStreamRecoveryAttempt.GetEx(jobId); exists {
		t.Fatal("stale report set lastStreamRecoveryAttempt")
	}
	if waitForCondition(t, 200*time.Millisecond, func() bool { return fake.stats().prepareCount > 0 }) {
		t.Fatalf("stale report triggered restart: stats=%+v", fake.stats())
	}
}

func TestHandleStreamStatusReportSkipsWhenConnDown(t *testing.T) {
	initStoreFixture(t)
	jobId := uuid.New().String()
	cleanupCatchupState(t, jobId)
	insertTestJob(t, &remotetermobj.Job{
		OID:              jobId,
		Connection:       "fakehost",
		JobKind:          JobKind_Shell,
		Cmd:              "bash",
		JobManagerStatus: JobManagerStatus_Running,
	})
	lastStreamRecoveryAttempt.Delete(jobId)

	HandleStreamStatusReport(wshrpc.CommandStreamStatusData{
		JobId:    jobId,
		StreamId: "stream-1",
		State:    wshrpc.StreamStateDiskBuffer,
	})

	if _, exists := lastStreamRecoveryAttempt.GetEx(jobId); exists {
		t.Fatal("recovery attempt recorded for disconnected connection")
	}
}

func TestHandleStreamStatusReportSkipsDoneJob(t *testing.T) {
	initStoreFixture(t)
	jobId := uuid.New().String()
	cleanupCatchupState(t, jobId)
	insertTestJob(t, &remotetermobj.Job{
		OID:              jobId,
		Connection:       "local",
		JobKind:          JobKind_Shell,
		Cmd:              "bash",
		JobManagerStatus: JobManagerStatus_Done,
	})
	lastStreamRecoveryAttempt.Delete(jobId)

	HandleStreamStatusReport(wshrpc.CommandStreamStatusData{
		JobId:    jobId,
		StreamId: "stream-1",
		State:    wshrpc.StreamStateDiskBuffer,
	})

	if _, exists := lastStreamRecoveryAttempt.GetEx(jobId); exists {
		t.Fatal("recovery attempt recorded for done job")
	}
}

func TestHasActiveStreamTreatsRemoteDiskBufferInactive(t *testing.T) {
	health := streamHealthInfo{active: true, remoteState: wshrpc.StreamStateDiskBuffer}
	if hasActiveStream(health, true) {
		t.Fatal("expected remote disconnected-diskbuffer stream to be inactive")
	}
}

func TestHasActiveStreamTreatsConnectedRemoteActive(t *testing.T) {
	health := streamHealthInfo{active: true, remoteState: wshrpc.StreamStateConnected}
	if !hasActiveStream(health, true) {
		t.Fatal("expected remote connected stream to be active")
	}
}

func TestDoReconnectJobRestartsWhenRemoteDiskBuffer(t *testing.T) {
	initStoreFixture(t)
	ctx := context.Background()
	jobId, _ := makeRunningLocalJob(t)
	cleanupCatchupState(t, jobId)
	fake := &fakeJobManager{jobId: jobId}
	registerFakeJobManager(t, fake)
	SetJobConnStatus(jobId, JobConnStatus_Connected)
	jobStreamIds.Set(jobId, "stream-old")
	jobStreamHealth.Set(jobId, streamHealthInfo{
		active:      true,
		streamId:    "stream-old",
		remoteState: wshrpc.StreamStateDiskBuffer,
	})

	if err := doReconnectJob(ctx, jobId, nil); err != nil {
		t.Fatalf("doReconnectJob: %v", err)
	}
	st := fake.stats()
	if st.prepareCount != 1 || st.startCount != 1 {
		t.Fatalf("expected restart despite active health entry with remote diskbuffer, stats=%+v", st)
	}
}

type fakeTerminateConnServer struct{}

func (f *fakeTerminateConnServer) WshServerImpl() {}

func (f *fakeTerminateConnServer) RemoteTerminateJobManagerCommand(ctx context.Context, data wshrpc.CommandRemoteTerminateJobManagerData) error {
	return nil
}

func TestRouteDownClearsDrainProgress(t *testing.T) {
	initStoreFixture(t)
	jobId, blockId := makeRunningLocalJob(t)
	cleanupCatchupState(t, jobId)
	seedDrainProgress(jobId, 4096, 2048)
	// Inside the cooldown so route-down does not spawn attemptAutoReconnect.
	lastAutoReconnectAttempt.Set(jobId, time.Now().Unix())

	handleRouteEvent(routeEventForJob(jobId), JobConnStatus_Disconnected)

	if _, ok := jobDrainProgress.GetEx(jobId); ok {
		t.Fatal("expected jobDrainProgress cleared on route-down")
	}
	if _, ok := jobDrainEpisode.GetEx(jobId); !ok {
		t.Fatal("expected jobDrainEpisode retained on route-down")
	}
	last := lastBlockJobStatusData(blockId)
	if last == nil {
		t.Fatal("expected a BlockJobStatus event for the block")
	}
	if last.DrainActive {
		t.Fatal("expected published BlockJobStatusData DrainActive false after route-down")
	}
}

func TestConnDownClearsDrainProgress(t *testing.T) {
	initStoreFixture(t)
	jobId, _ := makeRunningLocalJob(t)
	cleanupCatchupState(t, jobId)
	seedDrainProgress(jobId, 4096, 2048)

	onConnectionDown("local")

	if _, ok := jobDrainProgress.GetEx(jobId); ok {
		t.Fatal("expected jobDrainProgress cleared on connection-down")
	}
	if _, ok := jobDrainEpisode.GetEx(jobId); !ok {
		t.Fatal("expected jobDrainEpisode retained on connection-down")
	}
}

func TestRunOutputLoopExitClearsDrainProgress(t *testing.T) {
	initStoreFixture(t)
	jobId, _ := makeRunningLocalJob(t)
	cleanupCatchupState(t, jobId)
	seedDrainProgress(jobId, 4096, 2048)

	oldStreamId := "old-stream-drain"
	newStreamId := "new-stream-drain"
	broker := streamclient.NewBroker(&mockStreamRpc{})
	reader, _ := broker.CreateStreamReader("reader-drain-route", "writer-drain-route", 4096)
	jobStreamIds.Set(jobId, oldStreamId)
	jobReaders.Set(jobId, reader)

	loopDone := make(chan struct{})
	go func() {
		defer func() {
			panichandler.PanicHandler("test:runOutputLoopDrain", recover())
			close(loopDone)
		}()
		runOutputLoop(context.Background(), jobId, oldStreamId, reader)
	}()

	if !waitForCondition(t, 2*time.Second, func() bool {
		health, ok := jobStreamHealth.GetEx(jobId)
		return ok && health.active && health.streamId == oldStreamId
	}) {
		t.Fatal("runOutputLoop did not start")
	}

	jobStreamIds.Set(jobId, newStreamId)
	reader.Close()

	select {
	case <-loopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("runOutputLoop did not exit after reader.Close()")
	}

	if _, ok := jobDrainProgress.GetEx(jobId); ok {
		t.Fatal("expected jobDrainProgress cleared after supersession exit")
	}
	if _, ok := jobDrainEpisode.GetEx(jobId); !ok {
		t.Fatal("expected jobDrainEpisode retained after supersession exit")
	}
}

func TestFailedReconnectClearsDrainProgress(t *testing.T) {
	initStoreFixture(t)
	ctx := context.Background()
	jobId, blockId := makeRunningLocalJob(t)
	cleanupCatchupState(t, jobId)
	seedDrainProgress(jobId, 4096, 2048)
	fake := &fakeJobManager{jobId: jobId, prepareErr: fmt.Errorf("fake prepare failure")}
	registerFakeJobManager(t, fake)
	SetJobConnStatus(jobId, JobConnStatus_Connected)

	if err := ReconnectJob(ctx, jobId, nil); err == nil {
		t.Fatal("expected ReconnectJob to fail")
	}
	if _, ok := jobDrainProgress.GetEx(jobId); ok {
		t.Fatal("expected jobDrainProgress cleared after failed reconnect")
	}
	if _, ok := jobDrainEpisode.GetEx(jobId); !ok {
		t.Fatal("expected jobDrainEpisode retained after failed reconnect")
	}
	if got := lastStatusForBlock(blockId); got != JobConnStatus_Disconnected {
		t.Fatalf("expected published status disconnected, got %q", got)
	}
}

func TestJobDoneClearsDrainEpisode(t *testing.T) {
	initStoreFixture(t)
	ctx := context.Background()
	jobId, _ := makeRunningLocalJob(t)
	cleanupCatchupState(t, jobId)
	seedDrainProgress(jobId, 4096, 2048)
	registerFakeRoute(t, &fakeTerminateConnServer{}, wshutil.MakeConnectionRouteId("local"))

	job, err := rtstore.DBMustGet[*remotetermobj.Job](ctx, jobId)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if err := remoteTerminateJobManager(ctx, job); err != nil {
		t.Fatalf("remoteTerminateJobManager: %v", err)
	}

	if _, ok := jobDrainProgress.GetEx(jobId); ok {
		t.Fatal("expected jobDrainProgress deleted after job done")
	}
	if _, ok := jobDrainEpisode.GetEx(jobId); ok {
		t.Fatal("expected jobDrainEpisode deleted after job done")
	}
}

func TestDrainTotalStableAcrossReconnectInterruption(t *testing.T) {
	ctx := context.Background()
	jobId := uuid.New().String()
	cleanupCatchupState(t, jobId)

	setJobDrainProgress(ctx, jobId, true, 20480, 20480)
	drain, ok := jobDrainProgress.GetEx(jobId)
	if !ok || drain.totalBytes != 20480 || drain.remainingBytes != 20480 {
		t.Fatalf("after first seed: progress=%+v ok=%v, want total=20480 remaining=20480", drain, ok)
	}

	noteDrainBytesReceived(ctx, jobId, 5120)
	drain, ok = jobDrainProgress.GetEx(jobId)
	if !ok || drain.totalBytes != 20480 || drain.remainingBytes != 15360 {
		t.Fatalf("after decrement: progress=%+v ok=%v, want total=20480 remaining=15360", drain, ok)
	}

	clearJobDrainProgress(ctx, jobId, false)
	if _, ok := jobDrainProgress.GetEx(jobId); ok {
		t.Fatal("expected no progress entry after clear")
	}
	if _, ok := jobDrainEpisode.GetEx(jobId); !ok {
		t.Fatal("expected episode present after clear")
	}

	setJobDrainProgress(ctx, jobId, true, 15360, 15360)
	drain, ok = jobDrainProgress.GetEx(jobId)
	if !ok || drain.totalBytes != 20480 || drain.remainingBytes != 15360 {
		t.Fatalf("after second seed: progress=%+v ok=%v, want total=20480 remaining=15360", drain, ok)
	}
}

func TestDrainTotalGrowsWithNewOutput(t *testing.T) {
	ctx := context.Background()
	jobId := uuid.New().String()
	cleanupCatchupState(t, jobId)

	setJobDrainProgress(ctx, jobId, true, 20480, 20480)
	noteDrainBytesReceived(ctx, jobId, 5120)
	clearJobDrainProgress(ctx, jobId, false)
	setJobDrainProgress(ctx, jobId, true, 15360, 15360)
	setJobDrainProgress(ctx, jobId, true, 20480, 20480)

	drain, ok := jobDrainProgress.GetEx(jobId)
	if !ok || drain.totalBytes != 25600 || drain.remainingBytes != 20480 {
		t.Fatalf("after new output seed: progress=%+v ok=%v, want total=25600 remaining=20480", drain, ok)
	}
}

func TestDrainEpisodeResetsOnCompletion(t *testing.T) {
	ctx := context.Background()
	jobId := uuid.New().String()
	cleanupCatchupState(t, jobId)

	setJobDrainProgress(ctx, jobId, true, 4096, 4096)
	noteDrainBytesReceived(ctx, jobId, 4096)
	if _, ok := jobDrainProgress.GetEx(jobId); ok {
		t.Fatal("expected jobDrainProgress deleted on completion")
	}
	if _, ok := jobDrainEpisode.GetEx(jobId); ok {
		t.Fatal("expected jobDrainEpisode deleted on completion")
	}

	setJobDrainProgress(ctx, jobId, true, 1024, 1024)
	drain, ok := jobDrainProgress.GetEx(jobId)
	if !ok || drain.totalBytes != 1024 || drain.remainingBytes != 1024 {
		t.Fatalf("after new seed: progress=%+v ok=%v, want total=1024 remaining=1024", drain, ok)
	}
}

func TestDrainEpisodeResetsWhenReconnectHasNoDrain(t *testing.T) {
	ctx := context.Background()
	jobId := uuid.New().String()
	cleanupCatchupState(t, jobId)

	setJobDrainProgress(ctx, jobId, true, 4096, 4096)
	setJobDrainProgress(ctx, jobId, false, 0, 0)
	if _, ok := jobDrainProgress.GetEx(jobId); ok {
		t.Fatal("expected jobDrainProgress deleted when reconnect has no drain")
	}
	if _, ok := jobDrainEpisode.GetEx(jobId); ok {
		t.Fatal("expected jobDrainEpisode deleted when reconnect has no drain")
	}

	setJobDrainProgress(ctx, jobId, true, 1024, 1024)
	drain, ok := jobDrainProgress.GetEx(jobId)
	if !ok || drain.totalBytes != 1024 || drain.remainingBytes != 1024 {
		t.Fatalf("after new seed: progress=%+v ok=%v, want total=1024 remaining=1024", drain, ok)
	}
}

// TestOnConnectionUpRetryDoesNotSkipRemoteDiskBuffer: the Phase 2E retry loop's
// stream-health-aware skip must treat a remote disconnected-diskbuffer stream as
// inactive, matching hasActiveStream, so a retry still restarts the stream.
func TestOnConnectionUpRetryDoesNotSkipRemoteDiskBuffer(t *testing.T) {
	initStoreFixture(t)

	origReconnect := reconnectJobTestHook
	origAllJobs := getAllJobsForConnTestHook
	origGetJob := getJobTestHook
	origIsConnected := isConnectedTestHook
	origBackoffs := retryBackoffs
	defer func() {
		reconnectJobTestHook = origReconnect
		getAllJobsForConnTestHook = origAllJobs
		getJobTestHook = origGetJob
		isConnectedTestHook = origIsConnected
		retryBackoffs = origBackoffs
	}()
	retryBackoffs = []time.Duration{10 * time.Millisecond}

	jobId := uuid.New().String()
	cleanupCatchupState(t, jobId)
	job := &remotetermobj.Job{OID: jobId, Connection: "local", JobManagerStatus: JobManagerStatus_Running}
	getAllJobsForConnTestHook = func(string) ([]*remotetermobj.Job, error) { return []*remotetermobj.Job{job}, nil }
	isConnectedTestHook = func(string) (bool, error) { return true, nil }
	getJobTestHook = func(string) (*remotetermobj.Job, error) { return job, nil }
	SetJobConnStatus(jobId, JobConnStatus_Connected)
	t.Cleanup(func() { SetJobConnStatus(jobId, JobConnStatus_Disconnected) })
	jobStreamHealth.Set(jobId, streamHealthInfo{
		active:      true,
		streamId:    "stream-old",
		remoteState: wshrpc.StreamStateDiskBuffer,
	})

	calls := 0
	reconnectJobTestHook = func(ctx context.Context, id string) error {
		calls++
		if calls == 1 {
			return fmt.Errorf("first pass fails")
		}
		return nil
	}

	onConnectionUp("local")

	if calls != 2 {
		t.Fatalf("expected retry to restart the remote diskbuffer stream (2 calls), got %d", calls)
	}
}

// TestHandleStreamStatusReportSkipsSuppressedConnection: UX-0.1/UX-0.5 sticky
// suppress must also stop automatic parked-stream recovery.
func TestHandleStreamStatusReportSkipsSuppressedConnection(t *testing.T) {
	initStoreFixture(t)

	testOpts := &remote.SSHOpts{SSHHost: "suppress-catchup-host", SSHUser: "u", SSHPort: "2222"}
	conn := conncontroller.GetConn(testOpts)
	conn.Status = conncontroller.Status_Connected
	conn.SetSuppressAutoReconnect(true)
	t.Cleanup(func() {
		conn.SetSuppressAutoReconnect(false)
		conn.Status = conncontroller.Status_Disconnected
	})
	connName := conn.GetName()
	if !conncontroller.IsSuppressAutoReconnectByName(connName) {
		t.Fatalf("precondition: IsSuppressAutoReconnectByName(%q) should be true", connName)
	}

	jobId := uuid.New().String()
	cleanupCatchupState(t, jobId)
	insertTestJob(t, &remotetermobj.Job{
		OID:              jobId,
		Connection:       connName,
		JobKind:          JobKind_Shell,
		Cmd:              "bash",
		JobManagerStatus: JobManagerStatus_Running,
	})

	HandleStreamStatusReport(wshrpc.CommandStreamStatusData{
		JobId:    jobId,
		StreamId: "stream-1",
		State:    wshrpc.StreamStateDiskBuffer,
	})

	if _, exists := lastStreamRecoveryAttempt.GetEx(jobId); exists {
		t.Fatal("suppressed connection must not trigger stream recovery")
	}
}
