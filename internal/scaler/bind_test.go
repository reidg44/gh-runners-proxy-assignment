package scaler

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/reidg44/gh-runners-proxy-assignment/internal/classifier"
	"github.com/reidg44/gh-runners-proxy-assignment/internal/metrics"
	"github.com/reidg44/gh-runners-proxy-assignment/internal/state"
)

// newGatedScaler builds a Scaler with the gate on and no session (tests call
// the handlers directly).
func newGatedScaler(prov *mockProvisioner, store *state.Store, gate *GateOptions) *Scaler {
	cfg := testConfig()
	return New(Options{
		JITGenerator: &mockJITGenerator{},
		Provisioner:  prov,
		Classifier:   classifier.New(cfg.OrderedProfiles, cfg.DefaultProfile),
		Store:        store,
		Config:       cfg,
		ProxyURL:     "http://proxy:8080",
		Gate:         gate,
		Logger:       slog.Default(),
	})
}

func defaultGate() *GateOptions {
	return &GateOptions{URL: "http://gw:8081", WaitTimeout: 5 * time.Second}
}

func addLowRunner(store *state.Store, name, jobID, jobName string) {
	store.AddRunner(&state.RunnerInfo{
		RunnerName: name, ContainerID: "container-" + name,
		Profile: "low-cpu", JobID: jobID, JobName: jobName,
		ProvisionedFor: jobID, ProvisionedProfile: "low-cpu",
		GateToken: "tok", AllocatedCPUs: "1", AllocatedMemory: "2g",
	})
}

func jobStarted(runnerName, jobID, displayName string) *scaleset.JobStarted {
	return &scaleset.JobStarted{
		RunnerName:     runnerName,
		JobMessageBase: scaleset.JobMessageBase{JobID: jobID, JobDisplayName: displayName},
	}
}

func waitBound(t *testing.T, store *state.Store, name string) state.BindResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, err := store.WaitBound(ctx, name)
	if err != nil {
		t.Fatalf("WaitBound(%s): %v", name, err)
	}
	return res
}

func TestProvisionWithGatePassesHookParams(t *testing.T) {
	prov := &mockProvisioner{}
	store := state.NewStore()
	s := newGatedScaler(prov, store, defaultGate())

	if err := s.provisionRunner(context.Background(), "high-cpu-1", "H", "high-cpu", testConfig().Profiles["high-cpu"]); err != nil {
		t.Fatal(err)
	}
	g := prov.started[0].gate
	if g == nil {
		t.Fatal("gate params not passed to StartRunner")
	}
	if g.URL != "http://gw:8081" || g.Timeout != 5*time.Second+hookTimeoutMargin || len(g.Token) != 64 {
		t.Errorf("gate params = %+v", g)
	}
	r, _ := store.GetByName("runner-high-cpu-H")
	if r.GateToken != g.Token || r.ProvisionedFor != "H" || r.ProvisionedProfile != "high-cpu" {
		t.Errorf("store entry = %+v", r)
	}
}

// The core guarantee: a low-cpu runner that GitHub hands a high-cpu job is
// resized to the high-cpu limits before the gate lets the job run.
func TestJobStartedResizesMisroutedRunner(t *testing.T) {
	prov := &mockProvisioner{}
	store := state.NewStore()
	addLowRunner(store, "runner-low-cpu-L", "L", "low-cpu-1")
	s := newGatedScaler(prov, store, defaultGate())

	s.handleJobStarted(context.Background(), jobStarted("runner-low-cpu-L", "H", "high-cpu-1"))
	res := waitBound(t, store, "runner-low-cpu-L")
	s.background.Wait()

	if res.Err != "" || !res.Resized || !res.Misroute || res.CPUs != "4" || res.Memory != "8g" || res.JobName != "high-cpu-1" {
		t.Errorf("bind result = %+v", res)
	}
	if len(prov.updates) != 1 || prov.updates[0] != (updateCall{"container-runner-low-cpu-L", 4e9, 8 << 30}) {
		t.Errorf("updates = %+v, want one 4 CPU / 8g update", prov.updates)
	}
	r, _ := store.GetByName("runner-low-cpu-L")
	if r.JobID != "H" || r.JobName != "high-cpu-1" || r.Profile != "high-cpu" || r.AllocatedCPUs != "4" || r.AllocatedMemory != "8g" {
		t.Errorf("store not rebound: %+v", r)
	}
}

func TestJobStartedSameClassNoResize(t *testing.T) {
	prov := &mockProvisioner{}
	store := state.NewStore()
	addLowRunner(store, "runner-low-cpu-L", "L", "low-cpu-1")
	s := newGatedScaler(prov, store, defaultGate())

	s.handleJobStarted(context.Background(), jobStarted("runner-low-cpu-L", "L2", "low-cpu-2"))
	res := waitBound(t, store, "runner-low-cpu-L")
	s.background.Wait()

	if res.Err != "" || res.Resized || res.Misroute {
		t.Errorf("bind result = %+v, want no resize, no misroute", res)
	}
	if len(prov.updates) != 0 {
		t.Errorf("unexpected updates %+v", prov.updates)
	}
	r, _ := store.GetByName("runner-low-cpu-L")
	if r.JobName != "low-cpu-2" {
		t.Errorf("JobName=%q, want low-cpu-2 (the job that actually started)", r.JobName)
	}
}

func TestJobStartedResizeErrorFailsGate(t *testing.T) {
	prov := &mockProvisioner{updateErr: errors.New("docker said no")}
	store := state.NewStore()
	addLowRunner(store, "runner-low-cpu-L", "L", "low-cpu-1")
	s := newGatedScaler(prov, store, defaultGate())

	s.handleJobStarted(context.Background(), jobStarted("runner-low-cpu-L", "H", "high-cpu-1"))
	res := waitBound(t, store, "runner-low-cpu-L")
	s.background.Wait()

	if res.Err == "" || res.Resized {
		t.Errorf("bind result = %+v, want an error and no resize", res)
	}
	r, _ := store.GetByName("runner-low-cpu-L")
	if r.AllocatedCPUs != "1" || r.AllocatedMemory != "2g" {
		t.Errorf("allocation not rolled back: %+v", r)
	}
}

func TestJobStartedWithoutGateRebindsWithoutResize(t *testing.T) {
	prov := &mockProvisioner{}
	store := state.NewStore()
	addLowRunner(store, "runner-low-cpu-L", "L", "low-cpu-1")
	s := newGatedScaler(prov, store, nil)

	s.handleJobStarted(context.Background(), jobStarted("runner-low-cpu-L", "H", "high-cpu-1"))
	s.background.Wait()

	if len(prov.updates) != 0 {
		t.Errorf("gate off must not resize: %+v", prov.updates)
	}
	res := waitBound(t, store, "runner-low-cpu-L")
	if !res.Misroute || res.Resized || res.CPUs != "1" {
		t.Errorf("bind result = %+v, want misroute reported at the runner's own 1 CPU", res)
	}
	r, _ := store.GetByName("runner-low-cpu-L")
	if r.JobName != "high-cpu-1" || r.Profile != "high-cpu" {
		t.Errorf("identity not rebound for attribution: %+v", r)
	}
}

// With host_capacity set, a grow that doesn't fit waits for a completion to
// free room, then resizes.
func TestJobStartedWaitsForCapacity(t *testing.T) {
	prov := &mockProvisioner{}
	store := state.NewStore()
	store.AddRunner(&state.RunnerInfo{
		RunnerName: "runner-high-cpu-X", ContainerID: "cx", Profile: "high-cpu",
		ProvisionedProfile: "high-cpu", AllocatedCPUs: "4", AllocatedMemory: "8g",
	})
	addLowRunner(store, "runner-low-cpu-L", "L", "low-cpu-1")
	gate := defaultGate()
	gate.Capacity = state.Capacity{NanoCPUs: 6e9}
	s := newGatedScaler(prov, store, gate)

	s.handleJobStarted(context.Background(), jobStarted("runner-low-cpu-L", "H", "high-cpu-1"))

	time.Sleep(50 * time.Millisecond)
	if store.IsBound("runner-low-cpu-L") {
		t.Fatal("bound before capacity was available (4+4 > 6 CPUs)")
	}
	store.Remove("runner-high-cpu-X")

	res := waitBound(t, store, "runner-low-cpu-L")
	s.background.Wait()
	if res.Err != "" || !res.Resized {
		t.Errorf("bind result = %+v, want resized once capacity freed", res)
	}
	if len(prov.updates) != 1 {
		t.Errorf("updates = %+v, want 1", prov.updates)
	}
}

func TestJobStartedCapacityTimeoutFailsGate(t *testing.T) {
	prov := &mockProvisioner{}
	store := state.NewStore()
	store.AddRunner(&state.RunnerInfo{RunnerName: "runner-high-cpu-X", AllocatedCPUs: "4", AllocatedMemory: "8g"})
	addLowRunner(store, "runner-low-cpu-L", "L", "low-cpu-1")
	gate := &GateOptions{WaitTimeout: 30 * time.Millisecond, Capacity: state.Capacity{NanoCPUs: 6e9}}
	s := newGatedScaler(prov, store, gate)

	s.handleJobStarted(context.Background(), jobStarted("runner-low-cpu-L", "H", "high-cpu-1"))
	res := waitBound(t, store, "runner-low-cpu-L")
	s.background.Wait()

	if res.Err != "timeout waiting for host capacity" {
		t.Errorf("Err=%q, want capacity timeout", res.Err)
	}
	if len(prov.updates) != 0 {
		t.Errorf("resized despite no capacity: %+v", prov.updates)
	}
}

// fakeCollector returns fixed usage for any container.
type fakeCollector struct{}

func (fakeCollector) Collect(context.Context, string, time.Duration) (*metrics.JobMetrics, error) {
	return &metrics.JobMetrics{CPUUsedNanoCPUs: 5e8, MemPeakBytes: 1 << 30}, nil
}

// Regression test for spec §3.6: when GitHub swaps jobs between two runners,
// metrics must be recorded under the job that actually ran (and the limits
// it ran under), not the job the runner was provisioned for. Also covers a
// reconcile runner (no job identity at provision) binding and recording.
func TestMetricsRecordedUnderBoundJob(t *testing.T) {
	for _, gated := range []bool{true, false} {
		name := "gate off"
		if gated {
			name = "gate on"
		}
		t.Run(name, func(t *testing.T) {
			mstore, err := metrics.NewStore(filepath.Join(t.TempDir(), "m.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer mstore.Close()

			store := state.NewStore()
			// A reconcile runner provisioned with no job identity.
			addLowRunner(store, "runner-low-cpu-reconcile-0", "reconcile-0", "")

			started := func(runner, id, display string) *scaleset.JobStarted { return jobStarted(runner, id, display) }
			completed := func(runner, id, display string) *scaleset.JobCompleted {
				return &scaleset.JobCompleted{Result: "success", RunnerName: runner,
					JobMessageBase: scaleset.JobMessageBase{JobID: id, JobDisplayName: display}}
			}
			session := &mockSessionClient{messages: []*scaleset.RunnerScaleSetMessage{
				{MessageID: 1, Statistics: zeroStats(), JobAssignedMessages: []*scaleset.JobAssigned{
					{JobMessageBase: scaleset.JobMessageBase{JobDisplayName: "high-cpu-1", JobID: "H"}},
					{JobMessageBase: scaleset.JobMessageBase{JobDisplayName: "low-cpu-1", JobID: "L"}},
				}},
				// GitHub swaps the jobs, and gives the reconcile runner low-cpu-2.
				{MessageID: 2, Statistics: zeroStats(), JobStartedMessages: []*scaleset.JobStarted{
					started("runner-low-cpu-L", "H", "high-cpu-1"),
					started("runner-high-cpu-H", "L", "low-cpu-1"),
					started("runner-low-cpu-reconcile-0", "L2", "low-cpu-2"),
				}},
				{MessageID: 3, Statistics: zeroStats(), JobCompletedMessages: []*scaleset.JobCompleted{
					completed("runner-low-cpu-L", "H", "high-cpu-1"),
					completed("runner-high-cpu-H", "L", "low-cpu-1"),
					completed("runner-low-cpu-reconcile-0", "L2", "low-cpu-2"),
				}},
			}}

			cfg := testConfig()
			var gate *GateOptions
			if gated {
				gate = defaultGate()
			}
			s := New(Options{
				SessionClient:    session,
				JITGenerator:     &mockJITGenerator{},
				Provisioner:      &mockProvisioner{},
				Classifier:       classifier.New(cfg.OrderedProfiles, cfg.DefaultProfile),
				Store:            store,
				Config:           cfg,
				ProxyURL:         "http://proxy:8080",
				MetricsCollector: fakeCollector{},
				MetricsStore:     mstore,
				Gate:             gate,
				Logger:           slog.Default(),
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			session.cancel = cancel
			_ = s.Run(ctx)

			check := func(job, profile string, wantCPU int64) {
				t.Helper()
				hist, err := mstore.GetHistory(job, 10)
				if err != nil {
					t.Fatal(err)
				}
				if len(hist) != 1 {
					t.Fatalf("%s: %d records, want 1", job, len(hist))
				}
				if hist[0].Profile != profile || hist[0].CPUAllocatedNanoCPUs != wantCPU {
					t.Errorf("%s: profile=%s cpu_alloc=%d, want %s / %d", job, hist[0].Profile, hist[0].CPUAllocatedNanoCPUs, profile, wantCPU)
				}
			}
			if gated {
				// Each job ran under its own class's limits after the resize.
				check("high-cpu-1", "high-cpu", 4e9)
				check("low-cpu-1", "low-cpu", 1e9)
			} else {
				// Ungated swaps run under the other class's limits; the
				// record keeps the true job name with the limits it really had.
				check("high-cpu-1", "high-cpu", 1e9)
				check("low-cpu-1", "low-cpu", 4e9)
			}
			check("low-cpu-2", "low-cpu", 1e9)
		})
	}
}
