// Package gate serves the job-start gate. Each runner's
// ACTIONS_RUNNER_HOOK_JOB_STARTED hook calls POST /v1/gate before the job's
// first step and blocks until the scaler has bound the runner to the job
// GitHub actually started on it (and resized the container to that job's
// limits). A 200 lets the job run; anything else makes the hook exit
// nonzero, so GitHub fails the job without running any step.
//
// The gate is a separate listener from the CONNECT proxy: runner containers
// have http_proxy set, and keeping control-plane traffic off the proxy keeps
// the proxy a pure tunnel. Runner identity comes from the request body plus a
// per-runner bearer token, not the source IP (on Docker Desktop every
// connection arrives from 127.0.0.1).
package gate

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/reidg44/gh-runners-proxy-assignment/internal/state"
)

// Path is the gate endpoint the hook calls.
const Path = "/v1/gate"

// Server answers gate requests from the state store's bind results.
type Server struct {
	store       *state.Store
	waitTimeout time.Duration
	logger      *slog.Logger
}

// New creates a gate server. waitTimeout bounds how long one request waits
// for its runner to be bound.
func New(store *state.Store, waitTimeout time.Duration, logger *slog.Logger) *Server {
	return &Server{store: store, waitTimeout: waitTimeout, logger: logger}
}

// Handler returns the gate's HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+Path, s.handleGate)
	return mux
}

type request struct {
	Runner string `json:"runner"`
}

// Response is the body of a successful gate call.
type Response struct {
	Runner string `json:"runner"`
	state.BindResult
	WaitedMS int64 `json:"waited_ms"`
}

type errorResponse struct {
	Error string `json:"error"`
}

func (s *Server) handleGate(w http.ResponseWriter, r *http.Request) {
	var req request
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || req.Runner == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "body must be {\"runner\": \"<name>\"}"})
		return
	}

	info, ok := s.store.GetByName(req.Runner)
	if !ok || info.GateToken == "" || !tokenMatches(r, info.GateToken) {
		s.logger.Warn("gate failed", "runner_name", req.Runner, "reason", "unknown runner or bad token")
		writeJSON(w, http.StatusForbidden, errorResponse{Error: "unknown runner or bad token"})
		return
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), s.waitTimeout)
	defer cancel()
	result, err := s.store.WaitBound(ctx, req.Runner)
	waited := time.Since(start)

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		s.fail(w, req.Runner, waited, "timeout waiting for JobStarted")
		return
	case err != nil:
		// Client went away (job cancelled) or the runner vanished.
		s.fail(w, req.Runner, waited, err.Error())
		return
	case result.Err != "":
		s.fail(w, req.Runner, waited, result.Err)
		return
	}

	s.logger.Info("gate wait",
		"runner_name", req.Runner,
		"job_display_name", result.JobName,
		"profile", result.Profile,
		"resized", result.Resized,
		"waited", waited.Round(time.Millisecond),
	)
	writeJSON(w, http.StatusOK, Response{Runner: req.Runner, BindResult: result, WaitedMS: waited.Milliseconds()})
}

func (s *Server) fail(w http.ResponseWriter, runner string, waited time.Duration, reason string) {
	s.logger.Warn("gate failed", "runner_name", runner, "reason", reason, "waited", waited.Round(time.Millisecond))
	writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: reason})
}

// tokenMatches compares the bearer token in constant time.
func tokenMatches(r *http.Request, want string) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
