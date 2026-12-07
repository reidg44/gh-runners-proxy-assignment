package state

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/reidg44/gh-runners-proxy-assignment/internal/units"
)

// RunnerStatus represents the lifecycle state of a runner. Completed runners
// are removed from the store, so there are only two states.
type RunnerStatus string

const (
	StatusIdle RunnerStatus = "idle"
	StatusBusy RunnerStatus = "busy"
)

// ErrUnknownRunner is returned for operations on a runner the store doesn't
// track (never added, or already removed).
var ErrUnknownRunner = errors.New("unknown runner")

// RunnerInfo tracks a runner's container, profile, and job assignment.
//
// Profile, JobID, and JobName start as the job the runner was provisioned
// for and are rebound to the job GitHub actually started on it (AssignJob),
// so metrics are attributed to the job that really ran. ProvisionedFor and
// ProvisionedProfile keep the original values for misroute logging.
type RunnerInfo struct {
	RunnerName         string
	ContainerID        string
	ContainerIP        string
	Profile            string
	JobID              string
	JobName            string
	ProvisionedFor     string // job ID the runner was provisioned for
	ProvisionedProfile string // profile the runner was provisioned with
	GateToken          string // per-runner secret the job-start hook presents to the gate
	AllocatedCPUs      string
	AllocatedMemory    string
	Status             RunnerStatus
	StartedAt          time.Time
}

// BindResult is the outcome of binding a runner to the job GitHub started on
// it: the limits the job will run under, or why it can't run.
type BindResult struct {
	JobID    string `json:"job_id"`
	JobName  string `json:"job"`
	Profile  string `json:"profile"`
	CPUs     string `json:"cpus"`
	Memory   string `json:"memory"`
	Resized  bool   `json:"resized"`
	Misroute bool   `json:"misroute"`
	// Err is non-empty when the container could not be given the job's
	// limits. The gate turns it into a failed job (no step runs).
	Err string `json:"error,omitempty"`
}

// Capacity is the host's allocatable CPU and memory. A zero dimension is
// unlimited.
type Capacity struct {
	NanoCPUs    int64
	MemoryBytes int64
}

// binding is the per-runner bind state: done is closed once the result is set.
type binding struct {
	done   chan struct{}
	result BindResult
}

// Store is a thread-safe store for runner state.
type Store struct {
	mu      sync.RWMutex
	runners map[string]*RunnerInfo // keyed by runner name
	byIP    map[string]string      // container IP -> runner name, for the proxy's per-connection lookups
	binds   map[string]*binding    // keyed by runner name
	// changed is closed and replaced whenever allocations change, so
	// capacity waiters can block until a completion frees room.
	changed chan struct{}
}

// NewStore creates an empty state store.
func NewStore() *Store {
	return &Store{
		runners: make(map[string]*RunnerInfo),
		byIP:    make(map[string]string),
		binds:   make(map[string]*binding),
		changed: make(chan struct{}),
	}
}

// notifyLocked wakes every capacity waiter. Callers hold s.mu.
func (s *Store) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// AddRunner registers a new runner in the store.
func (s *Store) AddRunner(info *RunnerInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.runners[info.RunnerName]; ok && old.ContainerIP != "" {
		delete(s.byIP, old.ContainerIP)
	}
	info.Status = StatusIdle
	s.runners[info.RunnerName] = info
	s.binds[info.RunnerName] = &binding{done: make(chan struct{})}
	if info.ContainerIP != "" {
		s.byIP[info.ContainerIP] = info.RunnerName
	}
	s.notifyLocked()
}

// MarkBusy transitions a runner to the busy state.
func (s *Store) MarkBusy(runnerName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.runners[runnerName]; ok {
		r.Status = StatusBusy
		r.StartedAt = time.Now()
	}
}

// AssignJob marks the runner busy and records the job GitHub actually
// started on it, which may differ from the job it was provisioned for.
// Returns false when the runner is unknown.
func (s *Store) AssignJob(runnerName, jobID, jobName, profile string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runners[runnerName]
	if !ok {
		return false
	}
	r.Status = StatusBusy
	r.StartedAt = time.Now()
	r.JobID = jobID
	r.JobName = jobName
	r.Profile = profile
	return true
}

// Reserve sets the runner's allocation to cpus/memory if the host has room
// for it. Only growth is checked against capacity: a dimension that shrinks
// or stays the same always fits. When the allocation doesn't fit, Reserve
// returns ok=false and a channel that is closed on the next allocation
// change, so the caller can wait and retry.
func (s *Store) Reserve(runnerName, cpus, memory string, capacity Capacity) (ok bool, changed <-chan struct{}, err error) {
	newCPU, err := units.ParseCPU(cpus)
	if err != nil {
		return false, nil, err
	}
	newMem, err := units.ParseMemory(memory)
	if err != nil {
		return false, nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	r, found := s.runners[runnerName]
	if !found {
		return false, nil, fmt.Errorf("%w: %s", ErrUnknownRunner, runnerName)
	}
	oldCPU, oldMem := parseAllocation(r)
	totalCPU, totalMem := s.allocatedTotalLocked()

	if capacity.NanoCPUs > 0 && newCPU > oldCPU && totalCPU-oldCPU+newCPU > capacity.NanoCPUs {
		return false, s.changed, nil
	}
	if capacity.MemoryBytes > 0 && newMem > oldMem && totalMem-oldMem+newMem > capacity.MemoryBytes {
		return false, s.changed, nil
	}

	r.AllocatedCPUs = cpus
	r.AllocatedMemory = memory
	s.notifyLocked()
	return true, nil, nil
}

// SetAllocation records the runner's current limits without a capacity
// check — used to roll back a Reserve whose container update failed.
func (s *Store) SetAllocation(runnerName, cpus, memory string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.runners[runnerName]; ok {
		r.AllocatedCPUs = cpus
		r.AllocatedMemory = memory
		s.notifyLocked()
	}
}

// Bind stores the runner's bind result and releases every WaitBound caller.
// A runner binds once; later calls return false and change nothing, as do
// calls for unknown runners.
func (s *Store) Bind(runnerName string, result BindResult) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.binds[runnerName]
	if !ok || isClosed(b.done) {
		return false
	}
	b.result = result
	close(b.done)
	return true
}

// WaitBound blocks until the runner is bound or ctx ends. A runner that is
// already bound returns its stored result immediately.
func (s *Store) WaitBound(ctx context.Context, runnerName string) (BindResult, error) {
	s.mu.RLock()
	b, ok := s.binds[runnerName]
	s.mu.RUnlock()
	if !ok {
		return BindResult{}, fmt.Errorf("%w: %s", ErrUnknownRunner, runnerName)
	}
	select {
	case <-b.done:
		s.mu.RLock()
		defer s.mu.RUnlock()
		return b.result, nil
	case <-ctx.Done():
		return BindResult{}, ctx.Err()
	}
}

// IsBound reports whether the runner has a bind result.
func (s *Store) IsBound(runnerName string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.binds[runnerName]
	return ok && isClosed(b.done)
}

// AllocatedTotal returns the summed CPU (NanoCPUs) and memory (bytes) limits
// of every tracked runner.
func (s *Store) AllocatedTotal() (nanoCPUs, memoryBytes int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.allocatedTotalLocked()
}

func (s *Store) allocatedTotalLocked() (nanoCPUs, memoryBytes int64) {
	for _, r := range s.runners {
		c, m := parseAllocation(r)
		nanoCPUs += c
		memoryBytes += m
	}
	return nanoCPUs, memoryBytes
}

// parseAllocation parses a runner's allocation strings. They are produced by
// validated config or units.Format*, so a parse failure counts as zero.
func parseAllocation(r *RunnerInfo) (nanoCPUs, memoryBytes int64) {
	if r.AllocatedCPUs != "" {
		nanoCPUs, _ = units.ParseCPU(r.AllocatedCPUs)
	}
	if r.AllocatedMemory != "" {
		memoryBytes, _ = units.ParseMemory(r.AllocatedMemory)
	}
	return nanoCPUs, memoryBytes
}

func isClosed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// GetByName returns a copy of the runner info for the given name.
func (s *Store) GetByName(runnerName string) (*RunnerInfo, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.runners[runnerName]
	if !ok {
		return nil, false
	}
	cp := *r
	return &cp, true
}

// GetByContainerIP returns a copy of the runner info for the given container IP.
func (s *Store) GetByContainerIP(ip string) (*RunnerInfo, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	name, ok := s.byIP[ip]
	if !ok {
		return nil, false
	}
	r, ok := s.runners[name]
	if !ok {
		return nil, false
	}
	cp := *r
	return &cp, true
}

// Remove deletes a runner from the store. A gate request still waiting on
// the runner is released with an error.
func (s *Store) Remove(runnerName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.runners[runnerName]; ok && r.ContainerIP != "" {
		delete(s.byIP, r.ContainerIP)
	}
	if b, ok := s.binds[runnerName]; ok && !isClosed(b.done) {
		b.result = BindResult{Err: "runner removed before its job was bound"}
		close(b.done)
	}
	delete(s.binds, runnerName)
	delete(s.runners, runnerName)
	s.notifyLocked()
}

// All returns a snapshot of all runners.
func (s *Store) All() []*RunnerInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]*RunnerInfo, 0, len(s.runners))
	for _, r := range s.runners {
		cp := *r
		result = append(result, &cp)
	}
	return result
}

// ActiveCount returns the number of tracked runners. Runners are removed on
// completion, so every tracked runner is active (idle or busy).
func (s *Store) ActiveCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.runners)
}
