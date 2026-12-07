package gate

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/reidg44/gh-runners-proxy-assignment/internal/state"
)

func newTestGate(t *testing.T, wait time.Duration) (*state.Store, *httptest.Server) {
	t.Helper()
	store := state.NewStore()
	store.AddRunner(&state.RunnerInfo{RunnerName: "runner-low-cpu-L", GateToken: "tok"})
	srv := httptest.NewServer(New(store, wait, slog.Default()).Handler())
	t.Cleanup(srv.Close)
	return store, srv
}

func call(t *testing.T, srv *httptest.Server, runner, token string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+Path, strings.NewReader(`{"runner":"`+runner+`"}`))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	return resp.StatusCode, m
}

func TestGateRejectsBadToken(t *testing.T) {
	_, srv := newTestGate(t, time.Second)
	if code, _ := call(t, srv, "runner-low-cpu-L", "wrong"); code != http.StatusForbidden {
		t.Errorf("bad token: status=%d, want 403", code)
	}
	if code, _ := call(t, srv, "runner-low-cpu-L", ""); code != http.StatusForbidden {
		t.Errorf("missing token: status=%d, want 403", code)
	}
}

func TestGateRejectsUnknownRunner(t *testing.T) {
	_, srv := newTestGate(t, time.Second)
	if code, _ := call(t, srv, "runner-nope", "tok"); code != http.StatusForbidden {
		t.Errorf("unknown runner: status=%d, want 403", code)
	}
}

func TestGateRejectsBadBody(t *testing.T) {
	_, srv := newTestGate(t, time.Second)
	resp, err := http.Post(srv.URL+Path, "application/json", strings.NewReader("not json"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status=%d, want 400", resp.StatusCode)
	}
}

func TestGateWaitsForBindThenReturns200(t *testing.T) {
	store, srv := newTestGate(t, 5*time.Second)

	go func() {
		time.Sleep(50 * time.Millisecond)
		store.Bind("runner-low-cpu-L", state.BindResult{
			JobID: "H", JobName: "high-cpu-1", Profile: "high-cpu", CPUs: "4", Memory: "8g",
			Resized: true, Misroute: true,
		})
	}()

	start := time.Now()
	code, body := call(t, srv, "runner-low-cpu-L", "tok")
	if code != http.StatusOK {
		t.Fatalf("status=%d body=%v, want 200", code, body)
	}
	if time.Since(start) < 40*time.Millisecond {
		t.Error("gate returned before the runner was bound")
	}
	if body["job"] != "high-cpu-1" || body["cpus"] != "4" || body["memory"] != "8g" || body["resized"] != true || body["misroute"] != true {
		t.Errorf("unexpected body %v", body)
	}

	// A repeat call for a bound runner answers at once with the stored result.
	start = time.Now()
	code, body = call(t, srv, "runner-low-cpu-L", "tok")
	if code != http.StatusOK || body["job"] != "high-cpu-1" {
		t.Errorf("repeat call: status=%d body=%v", code, body)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Error("repeat call should not wait")
	}
}

func TestGateTimeoutReturns503(t *testing.T) {
	_, srv := newTestGate(t, 30*time.Millisecond)
	code, body := call(t, srv, "runner-low-cpu-L", "tok")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503", code)
	}
	if !strings.Contains(body["error"].(string), "timeout waiting for JobStarted") {
		t.Errorf("error=%v", body["error"])
	}
}

func TestGateBindErrorReturns503(t *testing.T) {
	store, srv := newTestGate(t, time.Second)
	store.Bind("runner-low-cpu-L", state.BindResult{Err: "resizing container: no room"})
	code, body := call(t, srv, "runner-low-cpu-L", "tok")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503", code)
	}
	if body["error"] != "resizing container: no room" {
		t.Errorf("error=%v", body["error"])
	}
}
