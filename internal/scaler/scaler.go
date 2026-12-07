package scaler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/reidg44/gh-runners-proxy-assignment/internal/classifier"
	"github.com/reidg44/gh-runners-proxy-assignment/internal/config"
	"github.com/reidg44/gh-runners-proxy-assignment/internal/dockerutil"
	"github.com/reidg44/gh-runners-proxy-assignment/internal/metrics"
	"github.com/reidg44/gh-runners-proxy-assignment/internal/runner"
	"github.com/reidg44/gh-runners-proxy-assignment/internal/state"
	"github.com/reidg44/gh-runners-proxy-assignment/internal/units"
)

// RunnerProvisioner creates, resizes, and destroys runner containers.
type RunnerProvisioner interface {
	StartRunner(ctx context.Context, name string, profile *config.Profile, jitConfig string, proxyURL string, gate *runner.GateParams) (containerID string, containerIP string, err error)
	UpdateResources(ctx context.Context, containerID string, nanoCPUs, memoryBytes int64) error
	StopRunner(ctx context.Context, containerID string) error
}

// GateOptions turns on the job-start gate. Runners get a hook that holds
// each job before its first step until handleJobStarted has resized the
// container to the job GitHub actually started on it.
type GateOptions struct {
	URL         string         // gate base URL reachable from runner containers
	WaitTimeout time.Duration  // longest a job waits for JobStarted + capacity
	Capacity    state.Capacity // summed-limit cap; zero dimensions are unlimited
}

// hookTimeoutMargin lets the gate's own 503 (sent at WaitTimeout) reach the
// hook before curl gives up, so the job log shows the real reason.
const hookTimeoutMargin = 15 * time.Second

// SessionClient abstracts the scaleset message session for testing.
type SessionClient interface {
	GetMessage(ctx context.Context, lastMessageID int, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error)
	DeleteMessage(ctx context.Context, messageID int) error
}

// JITConfigGenerator generates JIT runner configurations.
type JITConfigGenerator interface {
	GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
}

// pendingJob tracks a job that was assigned but hasn't been started yet.
type pendingJob struct {
	jobID       string
	displayName string
	profile     string
}

const (
	getMessageBaseBackoff = time.Second
	getMessageMaxBackoff  = 30 * time.Second
)

// Options holds the dependencies for a Scaler.
type Options struct {
	SessionClient    SessionClient
	JITGenerator     JITConfigGenerator
	Provisioner      RunnerProvisioner
	Classifier       *classifier.Classifier
	Store            *state.Store
	Config           *config.Config
	ScaleSetID       int
	ProxyURL         string
	MetricsCollector metrics.Collector // optional; nil disables collection
	MetricsStore     *metrics.Store    // optional; nil disables history
	Adjuster         *metrics.Adjuster // optional; nil disables adjustment
	Gate             *GateOptions      // optional; nil keeps best-effort routing
	Logger           *slog.Logger
}

// Scaler implements a custom message loop that inspects per-job details
// to provision runners with appropriate resource profiles.
type Scaler struct {
	sessionClient    SessionClient
	jitGenerator     JITConfigGenerator
	provisioner      RunnerProvisioner
	classifier       *classifier.Classifier
	store            *state.Store
	cfg              *config.Config
	scaleSetID       int
	proxyURL         string
	metricsCollector metrics.Collector
	metricsStore     *metrics.Store
	adjuster         *metrics.Adjuster
	gate             *GateOptions
	logger           *slog.Logger

	// background tracks in-flight bind/resize and job-completion cleanup
	// goroutines so Run doesn't return while containers are still being
	// resized, collected, or stopped.
	background sync.WaitGroup

	// provisionMu serializes admission decisions with the provisioning they
	// gate, so the message loop and completion goroutines can't both see a
	// free slot and overshoot max_runners.
	provisionMu sync.Mutex

	// mu protects pendingJobs, deferred and reconcileSeq.
	mu          sync.Mutex
	pendingJobs map[string]*pendingJob // jobID -> pendingJob
	// deferred holds IDs of jobs assigned while every runner slot was in
	// use, oldest first. They get runners as slots free up.
	deferred []string
	// reconcileSeq gives synthetic reconcile runners unique names across
	// reconcile passes.
	reconcileSeq int
}

// New creates a new Scaler.
func New(opts Options) *Scaler {
	return &Scaler{
		sessionClient:    opts.SessionClient,
		jitGenerator:     opts.JITGenerator,
		provisioner:      opts.Provisioner,
		classifier:       opts.Classifier,
		store:            opts.Store,
		cfg:              opts.Config,
		scaleSetID:       opts.ScaleSetID,
		proxyURL:         opts.ProxyURL,
		metricsCollector: opts.MetricsCollector,
		metricsStore:     opts.MetricsStore,
		adjuster:         opts.Adjuster,
		gate:             opts.Gate,
		logger:           opts.Logger,
		pendingJobs:      make(map[string]*pendingJob),
	}
}

// Run starts the message processing loop. It blocks until the context is cancelled.
func (s *Scaler) Run(ctx context.Context) error {
	defer s.background.Wait()

	lastMessageID := 0
	maxCapacity := s.cfg.Runner.MaxRunners
	backoff := getMessageBaseBackoff

	s.logger.Info("scaler started", "max_capacity", maxCapacity)

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		s.logger.Debug("polling for messages",
			"last_message_id", lastMessageID,
			"max_capacity", maxCapacity,
			"active_runners", s.store.ActiveCount(),
		)

		// maxCapacity is the scale set's TOTAL capacity (X-ScaleSetMaxCapacity),
		// as in the SDK's own listener; the broker subtracts the jobs it has
		// already assigned. Passing the remaining capacity instead (max minus
		// active) sends 0 whenever every slot is busy, and the broker then
		// holds back all messages — including JobStarted — until a completion
		// or the ~50s long-poll timeout. With the job-start gate that is a
		// convoy: every held job waits out the timeout (observed live: 35-45s
		// gate waits, ~3 of 6 slots used).
		msg, err := s.sessionClient.GetMessage(ctx, lastMessageID, maxCapacity)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.logger.Error("failed to get message", "error", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			if backoff *= 2; backoff > getMessageMaxBackoff {
				backoff = getMessageMaxBackoff
			}
			continue
		}
		backoff = getMessageBaseBackoff

		// No messages (202 response from long poll)
		if msg == nil {
			continue
		}

		s.logger.Info("received message",
			"message_id", msg.MessageID,
			"assigned", len(msg.JobAssignedMessages),
			"started", len(msg.JobStartedMessages),
			"completed", len(msg.JobCompletedMessages),
		)

		// Log statistics for debugging
		if msg.Statistics != nil {
			s.logger.Info("statistics",
				"total_available_jobs", msg.Statistics.TotalAvailableJobs,
				"total_acquired_jobs", msg.Statistics.TotalAcquiredJobs,
				"total_assigned_jobs", msg.Statistics.TotalAssignedJobs,
				"total_running_jobs", msg.Statistics.TotalRunningJobs,
				"total_registered_runners", msg.Statistics.TotalRegisteredRunners,
				"total_busy_runners", msg.Statistics.TotalBusyRunners,
				"total_idle_runners", msg.Statistics.TotalIdleRunners,
			)
		}

		// Acknowledge the message first (like the official listener does).
		// This prevents re-delivery of messages we're about to process.
		if err := s.sessionClient.DeleteMessage(ctx, msg.MessageID); err != nil {
			s.logger.Error("failed to ack message", "message_id", msg.MessageID, "error", err)
		}
		lastMessageID = msg.MessageID

		// Process job assignments - provision runners with appropriate resources
		for _, job := range msg.JobAssignedMessages {
			if err := s.handleJobAssigned(ctx, job); err != nil {
				s.logger.Error("failed to handle job assignment",
					"job_display_name", job.JobDisplayName,
					"job_id", job.JobID,
					"error", err,
				)
			}
		}

		// Process job started - bind each runner to the job it really got
		for _, job := range msg.JobStartedMessages {
			s.handleJobStarted(ctx, job)
		}

		// Process job completed - cleanup
		for _, job := range msg.JobCompletedMessages {
			s.handleJobCompleted(ctx, job)
		}

		// CRITICAL: Check Statistics to detect orphaned jobs.
		// If Statistics says there are more assigned jobs than we have active runners,
		// provision additional runners to fill the gap.
		if msg.Statistics != nil {
			s.reconcileRunnerCount(ctx, msg.Statistics)
		}
	}
}

func (s *Scaler) handleJobAssigned(ctx context.Context, job *scaleset.JobAssigned) error {
	profileName := s.classifier.Classify(job.JobDisplayName)
	profile, ok := s.cfg.Profiles[profileName]
	if !ok {
		return fmt.Errorf("profile %q not found", profileName)
	}

	s.logger.Info("job assigned",
		"job_display_name", job.JobDisplayName,
		"job_id", job.JobID,
		"profile", profileName,
	)

	// Track as pending
	s.mu.Lock()
	s.pendingJobs[job.JobID] = &pendingJob{
		jobID:       job.JobID,
		displayName: job.JobDisplayName,
		profile:     profileName,
	}
	s.mu.Unlock()

	// The broker can assign past the X-ScaleSetMaxCapacity header (observed
	// live: 8 assignments against a capacity of 6 at startup), so the
	// max_runners cap is enforced here. A deferred job keeps its assignment;
	// it gets a runner when a slot frees (admitDeferredLocked).
	s.provisionMu.Lock()
	defer s.provisionMu.Unlock()
	if active := s.store.ActiveCount(); active >= s.cfg.Runner.MaxRunners {
		s.mu.Lock()
		s.deferred = append(s.deferred, job.JobID)
		queued := len(s.deferred)
		s.mu.Unlock()
		s.logger.Info("job deferred: at max_runners",
			"job_display_name", job.JobDisplayName,
			"job_id", job.JobID,
			"active_runners", active,
			"max_runners", s.cfg.Runner.MaxRunners,
			"deferred", queued,
		)
		return nil
	}
	return s.provisionRunner(ctx, job.JobDisplayName, job.JobID, profileName, profile)
}

// admitDeferredLocked provisions runners for deferred jobs, oldest first,
// while there are free slots. Jobs that are no longer pending (started on
// another runner, or cancelled) are dropped; a runner they displaced shows
// up as a Statistics deficit and is handled by reconcileRunnerCount. The
// caller must hold provisionMu.
func (s *Scaler) admitDeferredLocked(ctx context.Context) {
	for ctx.Err() == nil && s.store.ActiveCount() < s.cfg.Runner.MaxRunners {
		pj, ok := s.popDeferred()
		if !ok {
			return
		}
		profile, ok := s.cfg.Profiles[pj.profile]
		if !ok {
			s.logger.Error("profile not found for deferred job", "profile", pj.profile, "job_id", pj.jobID)
			continue
		}
		s.logger.Info("admitting deferred job",
			"job_display_name", pj.displayName,
			"job_id", pj.jobID,
			"profile", pj.profile,
		)
		if err := s.provisionRunner(ctx, pj.displayName, pj.jobID, pj.profile, profile); err != nil {
			s.logger.Error("failed to provision runner for deferred job",
				"job_display_name", pj.displayName,
				"job_id", pj.jobID,
				"error", err,
			)
		}
	}
}

// popDeferred removes and returns the oldest deferred job that is still
// pending.
func (s *Scaler) popDeferred() (*pendingJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.deferred) > 0 {
		id := s.deferred[0]
		s.deferred = s.deferred[1:]
		if pj, ok := s.pendingJobs[id]; ok {
			return pj, true
		}
	}
	return nil, false
}

// runnerName is the container and GitHub runner name for a runner
// provisioned for jobID.
func runnerName(profileName, jobID string) string {
	return fmt.Sprintf("runner-%s-%s", profileName, jobID)
}

// provisionRunner creates a JIT config and starts a runner container.
// jobDisplayName may be empty for synthetic reconcile runners that have no
// job identity; those start on the baseline profile and take on a job
// identity only when they bind at JobStarted.
func (s *Scaler) provisionRunner(ctx context.Context, jobDisplayName, jobID, profileName string, profile *config.Profile) error {
	// Generate JIT runner config
	name := runnerName(profileName, jobID)
	jitCfg, err := s.jitGenerator.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{
		Name:       name,
		WorkFolder: s.cfg.Runner.WorkFolder,
	}, s.scaleSetID)
	if err != nil {
		return fmt.Errorf("generating JIT config: %w", err)
	}

	effectiveProfile := s.effectiveProfile(profile, jobDisplayName)

	var gateParams *runner.GateParams
	var gateToken string
	if s.gate != nil {
		gateToken, err = newGateToken()
		if err != nil {
			return fmt.Errorf("generating gate token: %w", err)
		}
		gateParams = &runner.GateParams{
			URL:     s.gate.URL,
			Token:   gateToken,
			Timeout: s.gate.WaitTimeout + hookTimeoutMargin,
		}
	}

	// Start the runner container with the effective (possibly adjusted) profile.
	containerID, containerIP, err := s.provisioner.StartRunner(ctx, name, effectiveProfile, jitCfg.EncodedJITConfig, s.proxyURL, gateParams)
	if err != nil {
		return fmt.Errorf("starting runner container: %w", err)
	}

	s.store.AddRunner(&state.RunnerInfo{
		RunnerName:         name,
		ContainerID:        containerID,
		ContainerIP:        containerIP,
		Profile:            profileName,
		JobID:              jobID,
		JobName:            jobDisplayName,
		ProvisionedFor:     jobID,
		ProvisionedProfile: profileName,
		GateToken:          gateToken,
		AllocatedCPUs:      effectiveProfile.CPUs,
		AllocatedMemory:    effectiveProfile.Memory,
	})

	s.logger.Info("runner provisioned",
		"runner_name", name,
		"container_id", dockerutil.ShortID(containerID),
		"profile", profileName,
		"job_display_name", jobDisplayName,
		"gated", s.gate != nil,
	)

	return nil
}

// effectiveProfile applies the adaptive adjustment for jobDisplayName to the
// baseline profile. It returns the baseline unchanged when adaptive scaling
// is off, the job has no identity (synthetic reconcile runner), or history
// can't be read.
func (s *Scaler) effectiveProfile(profile *config.Profile, jobDisplayName string) *config.Profile {
	if s.adjuster == nil || s.metricsStore == nil || jobDisplayName == "" {
		return profile
	}
	history, err := s.metricsStore.GetHistory(jobDisplayName, s.adjuster.HistoryWindow)
	if err != nil {
		s.logger.Warn("failed to get metrics history, using baseline", "job_display_name", jobDisplayName, "error", err)
		return profile
	}
	adjusted := s.adjuster.Adjust(profile, history)
	s.logger.Info("adaptive adjustment",
		"job_display_name", jobDisplayName,
		"baseline_cpus", profile.CPUs, "baseline_memory", profile.Memory,
		"adjusted_cpus", adjusted.CPUs, "adjusted_memory", adjusted.Memory,
		"reason", adjusted.Reason,
	)
	return &config.Profile{CPUs: adjusted.CPUs, Memory: adjusted.Memory}
}

// newGateToken returns a random per-runner secret for the gate hook.
func newGateToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// handleJobStarted is the binding point: JobStarted is the first time the
// listener learns which job GitHub actually gave a runner, which may not be
// the job the runner was provisioned for (GitHub hands the next queued job
// to whichever runner asks first). The runner's job identity is rebound
// here, synchronously, so metrics are recorded under the job that really
// ran. With the gate on, the container is then resized to that job's
// effective profile off the message loop, and the bind result releases the
// job held at the gate.
func (s *Scaler) handleJobStarted(ctx context.Context, job *scaleset.JobStarted) {
	s.logger.Info("job started",
		"runner_name", job.RunnerName,
		"job_display_name", job.JobDisplayName,
		"job_id", job.JobID,
	)

	// Remove from pending - this job now has a runner
	s.mu.Lock()
	delete(s.pendingJobs, job.JobID)
	s.mu.Unlock()

	r, ok := s.store.GetByName(job.RunnerName)
	if !ok {
		s.logger.Warn("job started on unknown runner", "runner_name", job.RunnerName, "job_display_name", job.JobDisplayName)
		return
	}
	profileName := s.classifier.Classify(job.JobDisplayName)
	s.store.AssignJob(job.RunnerName, job.JobID, job.JobDisplayName, profileName)

	if s.gate == nil {
		// Best effort: the job runs under whatever limits the runner has.
		res := state.BindResult{
			JobID: job.JobID, JobName: job.JobDisplayName, Profile: profileName,
			CPUs: r.AllocatedCPUs, Memory: r.AllocatedMemory,
			Misroute: profileName != r.ProvisionedProfile,
		}
		s.store.Bind(job.RunnerName, res)
		s.logBound(r, res)
		return
	}

	// Docker calls and capacity waits must not block the message loop. The
	// run context is kept (not WithoutCancel) so a shutdown ends capacity
	// waits at once; the held job then fails loudly at the gate.
	s.background.Go(func() {
		s.bindAndResize(ctx, r, job, profileName)
	})
}

// bindAndResize gives the runner's container the effective limits of the job
// GitHub started on it, then releases the job held at the gate. Every path
// ends in store.Bind, so a waiting gate request always gets an answer.
func (s *Scaler) bindAndResize(ctx context.Context, r *state.RunnerInfo, job *scaleset.JobStarted, profileName string) {
	res := state.BindResult{
		JobID: job.JobID, JobName: job.JobDisplayName, Profile: profileName,
		Misroute: profileName != r.ProvisionedProfile,
	}
	defer func() {
		s.store.Bind(r.RunnerName, res)
		s.logBound(r, res)
	}()

	profile, ok := s.cfg.Profiles[profileName]
	if !ok {
		res.Err = fmt.Sprintf("profile %q not found", profileName)
		return
	}
	eff := s.effectiveProfile(profile, job.JobDisplayName)
	res.CPUs, res.Memory = eff.CPUs, eff.Memory

	wantCPU, err := units.ParseCPU(eff.CPUs)
	if err != nil {
		res.Err = err.Error()
		return
	}
	wantMem, err := units.ParseMemory(eff.Memory)
	if err != nil {
		res.Err = err.Error()
		return
	}
	haveCPU, _ := units.ParseCPU(r.AllocatedCPUs)
	haveMem, _ := units.ParseMemory(r.AllocatedMemory)
	if wantCPU == haveCPU && wantMem == haveMem {
		return // already sized for this job — the common case
	}

	// Reserve the new allocation, waiting (bounded) for completions to free
	// room when host_capacity is set and this resize grows past it.
	waitCtx, cancel := context.WithTimeout(ctx, s.gate.WaitTimeout)
	defer cancel()
	loggedWait := false
	for {
		ok, changed, err := s.store.Reserve(r.RunnerName, eff.CPUs, eff.Memory, s.gate.Capacity)
		if err != nil {
			res.Err = fmt.Sprintf("reserving capacity: %v", err)
			return
		}
		if ok {
			break
		}
		if !loggedWait {
			totalCPU, totalMem := s.store.AllocatedTotal()
			s.logger.Info("waiting for host capacity",
				"runner_name", r.RunnerName,
				"want_cpus", eff.CPUs, "want_memory", eff.Memory,
				"allocated_cpus", units.FormatCPU(float64(totalCPU)),
				"allocated_memory", units.FormatMemory(float64(totalMem)),
			)
			loggedWait = true
		}
		select {
		case <-changed:
		case <-waitCtx.Done():
			res.Err = "timeout waiting for host capacity"
			if ctx.Err() != nil {
				res.Err = "listener shutting down"
			}
			return
		}
	}

	if err := s.provisioner.UpdateResources(ctx, r.ContainerID, wantCPU, wantMem); err != nil {
		s.store.SetAllocation(r.RunnerName, r.AllocatedCPUs, r.AllocatedMemory)
		res.Err = fmt.Sprintf("resizing container: %v", err)
		return
	}
	res.Resized = true
	s.logger.Info("runner resized",
		"runner_name", r.RunnerName,
		"container_id", dockerutil.ShortID(r.ContainerID),
		"from_cpus", r.AllocatedCPUs, "from_memory", r.AllocatedMemory,
		"to_cpus", eff.CPUs, "to_memory", eff.Memory,
	)
}

// logBound logs one bind outcome. misroute=true means GitHub started a job
// of a different class than the runner was provisioned for; with the gate on
// that is harmless (the container was resized), without it the job runs
// under the wrong limits.
func (s *Scaler) logBound(r *state.RunnerInfo, res state.BindResult) {
	attrs := []any{
		"runner_name", r.RunnerName,
		"provisioned_for", r.ProvisionedFor,
		"provisioned_profile", r.ProvisionedProfile,
		"actual_job", res.JobName,
		"actual_job_id", res.JobID,
		"profile", res.Profile,
		"misroute", res.Misroute,
		"resized", res.Resized,
		"from_cpus", r.AllocatedCPUs, "from_memory", r.AllocatedMemory,
		"cpus", res.CPUs, "memory", res.Memory,
	}
	if res.Err != "" {
		s.logger.Error("runner bind failed", append(attrs, "error", res.Err)...)
		return
	}
	s.logger.Info("runner bound", attrs...)
}

func (s *Scaler) handleJobCompleted(ctx context.Context, job *scaleset.JobCompleted) {
	s.logger.Info("job completed",
		"runner_name", job.RunnerName,
		"job_display_name", job.JobDisplayName,
		"result", job.Result,
	)

	// Remove from pending in case it was canceled before starting
	s.mu.Lock()
	delete(s.pendingJobs, job.JobID)
	s.mu.Unlock()

	if job.RunnerName == "" {
		s.logger.Warn("completed job with empty runner name",
			"job_display_name", job.JobDisplayName,
			"result", job.Result,
		)
		return
	}

	runner, ok := s.store.GetByName(job.RunnerName)
	if !ok {
		s.logger.Warn("completed job for unknown runner", "runner_name", job.RunnerName)
		return
	}

	// Collect metrics and stop the container off the message loop: metrics
	// collection is several docker execs and ContainerStop can wait out the
	// full SIGTERM timeout, which would otherwise block processing of new
	// job assignments. WithoutCancel so cleanup finishes during shutdown;
	// Run waits for these goroutines before returning.
	cleanupCtx := context.WithoutCancel(ctx)
	s.background.Go(func() {
		runner = s.awaitBind(cleanupCtx, runner)
		s.collectAndRecord(cleanupCtx, runner)

		if err := s.provisioner.StopRunner(cleanupCtx, runner.ContainerID); err != nil {
			s.logger.Error("failed to stop runner container",
				"runner_name", runner.RunnerName,
				"container_id", runner.ContainerID,
				"error", err,
			)
		}

		// The capacity slot is released only after the container is gone.
		// Releasing it earlier (before StopRunner) deadlocks under load:
		// JIT runners are pre-registered at config-generation time, so
		// advertising free capacity while dying runners are still
		// registered makes GitHub assign jobs to registrations that are
		// about to vanish — those assignments orphan, replacement runners
		// idle out and exit, and no further messages arrive (observed
		// live: 5 orphaned assignments, 37-minute stall). Stop latency is
		// kept low by the SIGTERM trap in the runner command instead.
		s.store.Remove(runner.RunnerName)

		// The freed slot goes to the oldest deferred job. ctx is the run
		// context, so nothing new is provisioned during shutdown.
		s.provisionMu.Lock()
		s.admitDeferredLocked(ctx)
		s.provisionMu.Unlock()
	})
}

// awaitBind waits for an in-flight bind/resize of a started runner to finish
// (bounded by the gate's wait timeout), then returns a fresh snapshot so
// metrics are recorded with the job identity and allocation the job ran
// under. Runners that never started a job, or are already bound, return at
// once.
func (s *Scaler) awaitBind(ctx context.Context, r *state.RunnerInfo) *state.RunnerInfo {
	if s.gate != nil && r.Status == state.StatusBusy && !s.store.IsBound(r.RunnerName) {
		waitCtx, cancel := context.WithTimeout(ctx, s.gate.WaitTimeout+hookTimeoutMargin)
		_, _ = s.store.WaitBound(waitCtx, r.RunnerName)
		cancel()
	}
	if fresh, ok := s.store.GetByName(r.RunnerName); ok {
		return fresh
	}
	return r
}

// collectAndRecord reads the completed container's cgroup metrics and records
// them in the history store under the job the runner was bound to at
// JobStarted. Runners that never started a job (empty JobName, e.g. a
// reconcile runner that idled out) are skipped.
func (s *Scaler) collectAndRecord(ctx context.Context, runner *state.RunnerInfo) {
	if s.metricsCollector == nil || s.metricsStore == nil || runner.JobName == "" {
		return
	}

	duration := time.Since(runner.StartedAt)
	if duration <= 0 {
		duration = time.Second
	}

	jobMetrics, err := s.metricsCollector.Collect(ctx, runner.ContainerID, duration)
	if err != nil {
		s.logger.Warn("failed to collect metrics", "runner_name", runner.RunnerName, "error", err)
		return
	}

	// Allocated values were produced by units.Format* (or validated config),
	// so parse failures are not expected; a zero is recorded if they occur.
	allocCPU, _ := units.ParseCPU(runner.AllocatedCPUs)
	allocMem, _ := units.ParseMemory(runner.AllocatedMemory)
	if err := s.metricsStore.Record(&metrics.MetricsRecord{
		JobName:              runner.JobName,
		Profile:              runner.Profile,
		CPUAllocatedNanoCPUs: allocCPU,
		MemAllocatedBytes:    allocMem,
		CPUUsedNanoCPUs:      jobMetrics.CPUUsedNanoCPUs,
		MemPeakBytes:         jobMetrics.MemPeakBytes,
		DurationSec:          duration.Seconds(),
	}); err != nil {
		s.logger.Warn("failed to record metrics", "runner_name", runner.RunnerName, "error", err)
		return
	}

	s.logger.Info("metrics recorded",
		"runner_name", runner.RunnerName,
		"cpu_used", jobMetrics.CPUUsedNanoCPUs,
		"mem_peak", jobMetrics.MemPeakBytes,
		"duration", duration.Seconds(),
	)
}

// reconcileRunnerCount uses Statistics to detect when we need more runners
// than what JobAssigned messages have told us about. This handles the case
// where a runner runs a different job than the one it was provisioned for,
// leaving the original job orphaned. Deferred jobs are admitted first, and
// nothing is provisioned past max_runners.
func (s *Scaler) reconcileRunnerCount(ctx context.Context, stats *scaleset.RunnerScaleSetStatistic) {
	s.provisionMu.Lock()
	defer s.provisionMu.Unlock()

	s.admitDeferredLocked(ctx)

	desiredRunners := stats.TotalAssignedJobs
	activeRunners := s.store.ActiveCount()

	if desiredRunners <= activeRunners {
		return
	}

	deficit := desiredRunners - activeRunners
	room := s.cfg.Runner.MaxRunners - activeRunners
	if room <= 0 {
		s.logger.Debug("runner deficit at max_runners — waiting for a free slot",
			"desired", desiredRunners,
			"active", activeRunners,
		)
		return
	}

	s.logger.Info("runner deficit detected — provisioning additional runners",
		"desired", desiredRunners,
		"active", activeRunners,
		"deficit", deficit,
		"provisioning", min(deficit, room),
	)
	deficit = min(deficit, room)

	// Try to use pending job profiles for classification, skipping jobs that
	// already have a runner named for them (reusing the name would collide).
	// If we don't have enough pending jobs, provision synthetic runners on
	// the default profile with no job identity.
	s.mu.Lock()
	pendingList := make([]*pendingJob, 0, len(s.pendingJobs))
	for _, pj := range s.pendingJobs {
		if _, taken := s.store.GetByName(runnerName(pj.profile, pj.jobID)); !taken {
			pendingList = append(pendingList, pj)
		}
	}
	s.mu.Unlock()

	for i := range deficit {
		var profileName string
		var jobDisplayName string
		var jobID string

		if i < len(pendingList) {
			pj := pendingList[i]
			profileName = pj.profile
			jobDisplayName = pj.displayName
			jobID = pj.jobID
		} else {
			profileName = s.cfg.DefaultProfile
			s.mu.Lock()
			jobID = fmt.Sprintf("reconcile-%d", s.reconcileSeq)
			s.reconcileSeq++
			s.mu.Unlock()
		}

		profile, ok := s.cfg.Profiles[profileName]
		if !ok {
			s.logger.Error("profile not found for reconciliation", "profile", profileName)
			continue
		}

		s.logger.Info("reconciling runner",
			"profile", profileName,
			"job_display_name", jobDisplayName,
			"deficit_index", i,
		)

		if err := s.provisionRunner(ctx, jobDisplayName, jobID, profileName, profile); err != nil {
			s.logger.Error("failed to provision reconciliation runner",
				"profile", profileName,
				"error", err,
			)
		}
	}
}
