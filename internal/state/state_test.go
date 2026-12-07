package state

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestAddAndGetByName(t *testing.T) {
	s := NewStore()
	s.AddRunner(&RunnerInfo{
		RunnerName:  "runner-1",
		ContainerID: "abc123",
		ContainerIP: "172.18.0.2",
		Profile:     "high-cpu",
		JobID:       "job-1",
		JobName:     "high-cpu",
	})

	r, ok := s.GetByName("runner-1")
	if !ok {
		t.Fatal("runner not found")
	}
	if r.Profile != "high-cpu" {
		t.Errorf("got profile=%q, want high-cpu", r.Profile)
	}
	if r.Status != StatusIdle {
		t.Errorf("got status=%q, want idle", r.Status)
	}
}

func TestGetByContainerIP(t *testing.T) {
	s := NewStore()
	s.AddRunner(&RunnerInfo{
		RunnerName:  "runner-1",
		ContainerIP: "172.18.0.2",
		Profile:     "low-cpu",
	})

	r, ok := s.GetByContainerIP("172.18.0.2")
	if !ok {
		t.Fatal("runner not found by IP")
	}
	if r.RunnerName != "runner-1" {
		t.Errorf("got name=%q, want runner-1", r.RunnerName)
	}
}

func TestGetByContainerIPAfterRemove(t *testing.T) {
	s := NewStore()
	s.AddRunner(&RunnerInfo{RunnerName: "runner-1", ContainerIP: "172.18.0.2"})
	s.Remove("runner-1")

	if _, ok := s.GetByContainerIP("172.18.0.2"); ok {
		t.Error("IP lookup should fail after runner removed")
	}
}

func TestAddRunnerReplacesIPIndex(t *testing.T) {
	s := NewStore()
	s.AddRunner(&RunnerInfo{RunnerName: "runner-1", ContainerIP: "172.18.0.2"})
	// Re-register the same runner name with a new container IP.
	s.AddRunner(&RunnerInfo{RunnerName: "runner-1", ContainerIP: "172.18.0.3"})

	if _, ok := s.GetByContainerIP("172.18.0.2"); ok {
		t.Error("stale IP should no longer resolve")
	}
	if r, ok := s.GetByContainerIP("172.18.0.3"); !ok || r.RunnerName != "runner-1" {
		t.Errorf("new IP should resolve to runner-1, got %v ok=%v", r, ok)
	}
}

func TestMarkBusy(t *testing.T) {
	s := NewStore()
	s.AddRunner(&RunnerInfo{RunnerName: "runner-1"})

	r, _ := s.GetByName("runner-1")
	if r.Status != StatusIdle {
		t.Fatalf("initial status=%q, want idle", r.Status)
	}

	s.MarkBusy("runner-1")
	r, _ = s.GetByName("runner-1")
	if r.Status != StatusBusy {
		t.Fatalf("after MarkBusy status=%q, want busy", r.Status)
	}
	if r.StartedAt.IsZero() {
		t.Error("StartedAt should be set after MarkBusy")
	}
}

func TestRemove(t *testing.T) {
	s := NewStore()
	s.AddRunner(&RunnerInfo{RunnerName: "runner-1"})
	s.Remove("runner-1")

	_, ok := s.GetByName("runner-1")
	if ok {
		t.Error("runner should be removed")
	}
}

func TestActiveCount(t *testing.T) {
	s := NewStore()
	s.AddRunner(&RunnerInfo{RunnerName: "runner-1"})
	s.AddRunner(&RunnerInfo{RunnerName: "runner-2"})
	s.AddRunner(&RunnerInfo{RunnerName: "runner-3"})

	if s.ActiveCount() != 3 {
		t.Errorf("ActiveCount()=%d, want 3", s.ActiveCount())
	}

	s.Remove("runner-3")
	if s.ActiveCount() != 2 {
		t.Errorf("ActiveCount()=%d, want 2 after removal", s.ActiveCount())
	}
}

func TestNotFound(t *testing.T) {
	s := NewStore()
	if _, ok := s.GetByName("nope"); ok {
		t.Error("should not find nonexistent runner")
	}
	if _, ok := s.GetByContainerIP("0.0.0.0"); ok {
		t.Error("should not find by nonexistent IP")
	}
}

func TestMarkNonexistent(t *testing.T) {
	s := NewStore()
	// Should not panic
	s.MarkBusy("nope")
}

func TestConcurrentAccess(t *testing.T) {
	s := NewStore()
	var wg sync.WaitGroup

	for i := range 100 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := "runner-" + string(rune('a'+i%26))
			s.AddRunner(&RunnerInfo{RunnerName: name, ContainerIP: "172.18.0." + string(rune('0'+i%10))})
			s.GetByName(name)
			s.MarkBusy(name)
			s.GetByContainerIP("172.18.0.2")
			s.All()
			s.ActiveCount()
		}(i)
	}
	wg.Wait()
}

func TestAllReturnsSnapshot(t *testing.T) {
	s := NewStore()
	s.AddRunner(&RunnerInfo{RunnerName: "runner-1", Profile: "low-cpu"})
	s.AddRunner(&RunnerInfo{RunnerName: "runner-2", Profile: "high-cpu"})

	all := s.All()
	if len(all) != 2 {
		t.Fatalf("All()=%d, want 2", len(all))
	}

	// Mutating the snapshot should not affect the store
	all[0].Profile = "mutated"
	r, _ := s.GetByName(all[0].RunnerName)
	if r.Profile == "mutated" {
		t.Error("mutating snapshot should not affect store")
	}
}

func TestAssignJobRebindsIdentity(t *testing.T) {
	s := NewStore()
	s.AddRunner(&RunnerInfo{
		RunnerName: "runner-low-cpu-L", Profile: "low-cpu", JobID: "L", JobName: "low-cpu-1",
		ProvisionedFor: "L", ProvisionedProfile: "low-cpu",
	})

	if !s.AssignJob("runner-low-cpu-L", "H", "high-cpu-1", "high-cpu") {
		t.Fatal("AssignJob returned false for a known runner")
	}
	r, _ := s.GetByName("runner-low-cpu-L")
	if r.JobID != "H" || r.JobName != "high-cpu-1" || r.Profile != "high-cpu" {
		t.Errorf("identity not rebound: %+v", r)
	}
	if r.ProvisionedFor != "L" || r.ProvisionedProfile != "low-cpu" {
		t.Errorf("provisioned-for fields must not change: %+v", r)
	}
	if r.Status != StatusBusy || r.StartedAt.IsZero() {
		t.Errorf("AssignJob should mark busy and set StartedAt: %+v", r)
	}
	if s.AssignJob("nope", "x", "y", "z") {
		t.Error("AssignJob should return false for an unknown runner")
	}
}

func TestWaitBoundBlocksUntilBind(t *testing.T) {
	s := NewStore()
	s.AddRunner(&RunnerInfo{RunnerName: "r1"})

	got := make(chan BindResult, 1)
	go func() {
		res, err := s.WaitBound(context.Background(), "r1")
		if err != nil {
			t.Errorf("WaitBound: %v", err)
		}
		got <- res
	}()

	select {
	case <-got:
		t.Fatal("WaitBound returned before Bind")
	case <-time.After(20 * time.Millisecond):
	}

	if !s.Bind("r1", BindResult{JobName: "high-cpu-1", CPUs: "4", Memory: "8g", Resized: true}) {
		t.Fatal("first Bind should succeed")
	}
	select {
	case res := <-got:
		if res.JobName != "high-cpu-1" || !res.Resized {
			t.Errorf("unexpected result %+v", res)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitBound not released by Bind")
	}

	// Repeat calls return the stored result at once; a second Bind is a no-op.
	if s.Bind("r1", BindResult{JobName: "other"}) {
		t.Error("second Bind should return false")
	}
	res, err := s.WaitBound(context.Background(), "r1")
	if err != nil || res.JobName != "high-cpu-1" {
		t.Errorf("repeat WaitBound = %+v, %v", res, err)
	}
	if !s.IsBound("r1") {
		t.Error("IsBound should be true after Bind")
	}
}

func TestWaitBoundCancellation(t *testing.T) {
	s := NewStore()
	s.AddRunner(&RunnerInfo{RunnerName: "r1"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := s.WaitBound(ctx, "r1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err=%v, want DeadlineExceeded", err)
	}
	if _, err := s.WaitBound(context.Background(), "nope"); !errors.Is(err, ErrUnknownRunner) {
		t.Errorf("err=%v, want ErrUnknownRunner", err)
	}
}

func TestRemoveReleasesWaiterWithError(t *testing.T) {
	s := NewStore()
	s.AddRunner(&RunnerInfo{RunnerName: "r1"})
	got := make(chan BindResult, 1)
	go func() {
		res, _ := s.WaitBound(context.Background(), "r1")
		got <- res
	}()
	time.Sleep(10 * time.Millisecond)
	s.Remove("r1")
	select {
	case res := <-got:
		if res.Err == "" {
			t.Error("waiter released by Remove should carry an error")
		}
	case <-time.After(time.Second):
		t.Fatal("Remove did not release the waiter")
	}
	if s.Bind("r1", BindResult{}) {
		t.Error("Bind after Remove should return false")
	}
}

func TestReserveCapacity(t *testing.T) {
	s := NewStore()
	s.AddRunner(&RunnerInfo{RunnerName: "a", AllocatedCPUs: "4", AllocatedMemory: "8g"})
	s.AddRunner(&RunnerInfo{RunnerName: "b", AllocatedCPUs: "1", AllocatedMemory: "2g"})
	capacity := Capacity{NanoCPUs: 6e9, MemoryBytes: 12 << 30}

	if c, m := s.AllocatedTotal(); c != 5e9 || m != 10<<30 {
		t.Fatalf("AllocatedTotal = %d, %d", c, m)
	}

	// Growing b to 4 CPU would take the total to 8 > 6: must wait.
	ok, changed, err := s.Reserve("b", "4", "8g", capacity)
	if err != nil || ok || changed == nil {
		t.Fatalf("Reserve over capacity = ok=%v changed=%v err=%v", ok, changed != nil, err)
	}

	// Shrinking a frees room and wakes the waiter.
	if ok, _, err := s.Reserve("a", "1", "2g", capacity); !ok || err != nil {
		t.Fatalf("shrink must always fit: ok=%v err=%v", ok, err)
	}
	select {
	case <-changed:
	default:
		t.Fatal("allocation change did not close the changed channel")
	}

	if ok, _, err := s.Reserve("b", "4", "8g", capacity); !ok || err != nil {
		t.Fatalf("Reserve after shrink: ok=%v err=%v", ok, err)
	}
	r, _ := s.GetByName("b")
	if r.AllocatedCPUs != "4" || r.AllocatedMemory != "8g" {
		t.Errorf("allocation not recorded: %+v", r)
	}

	// Zero capacity means unlimited.
	if ok, _, _ := s.Reserve("a", "64", "512g", Capacity{}); !ok {
		t.Error("unlimited capacity must always fit")
	}

	// Rollback restores the old allocation.
	s.SetAllocation("a", "1", "2g")
	if c, _ := s.AllocatedTotal(); c != 5e9 {
		t.Errorf("after rollback total CPU = %d, want 5e9", c)
	}

	if _, _, err := s.Reserve("nope", "1", "1g", capacity); !errors.Is(err, ErrUnknownRunner) {
		t.Errorf("err=%v, want ErrUnknownRunner", err)
	}
}
