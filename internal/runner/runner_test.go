package runner

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/reidg44/gh-runners-proxy-assignment/internal/config"
)

// fakeDocker records the calls the provisioner makes. Methods the tests don't
// exercise fall through to the embedded nil interface and would panic.
type fakeDocker struct {
	client.APIClient

	created  *client.ContainerCreateOptions
	copies   []client.CopyToContainerOptions
	copyData [][]byte
	updates  []client.ContainerUpdateOptions
	removed  []string
	started  bool
	copyErr  error
}

func (f *fakeDocker) ContainerCreate(_ context.Context, opts client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	f.created = &opts
	return client.ContainerCreateResult{ID: "cid-0123456789abcdef"}, nil
}

func (f *fakeDocker) CopyToContainer(_ context.Context, _ string, opts client.CopyToContainerOptions) (client.CopyToContainerResult, error) {
	if f.copyErr != nil {
		return client.CopyToContainerResult{}, f.copyErr
	}
	data, _ := io.ReadAll(opts.Content)
	f.copies = append(f.copies, opts)
	f.copyData = append(f.copyData, data)
	return client.CopyToContainerResult{}, nil
}

func (f *fakeDocker) ContainerStart(context.Context, string, client.ContainerStartOptions) (client.ContainerStartResult, error) {
	f.started = true
	return client.ContainerStartResult{}, nil
}

func (f *fakeDocker) ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	return client.ContainerInspectResult{Container: container.InspectResponse{}}, nil
}

func (f *fakeDocker) ContainerRemove(_ context.Context, id string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	f.removed = append(f.removed, id)
	return client.ContainerRemoveResult{}, nil
}

func (f *fakeDocker) ContainerUpdate(_ context.Context, _ string, opts client.ContainerUpdateOptions) (client.ContainerUpdateResult, error) {
	f.updates = append(f.updates, opts)
	return client.ContainerUpdateResult{}, nil
}

func newTestProvisioner(f *fakeDocker) *Provisioner {
	return &Provisioner{docker: f, image: "test:latest", logger: slog.Default()}
}

func envMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func TestStartRunnerSetsMemorySwapEqualToMemory(t *testing.T) {
	f := &fakeDocker{}
	p := newTestProvisioner(f)
	if _, _, err := p.StartRunner(context.Background(), "runner-low-cpu-1", &config.Profile{CPUs: "1", Memory: "2g"}, "jit", "http://proxy:8080", nil); err != nil {
		t.Fatal(err)
	}
	res := f.created.HostConfig.Resources
	if res.NanoCPUs != 1e9 || res.Memory != 2<<30 || res.MemorySwap != 2<<30 {
		t.Errorf("resources = %+v, want 1 CPU, 2g memory, 2g memory-swap", res)
	}
}

func TestStartRunnerWithoutGateHasNoHook(t *testing.T) {
	f := &fakeDocker{}
	p := newTestProvisioner(f)
	if _, _, err := p.StartRunner(context.Background(), "r", &config.Profile{CPUs: "1", Memory: "2g"}, "jit", "http://proxy:8080", nil); err != nil {
		t.Fatal(err)
	}
	if len(f.copies) != 0 {
		t.Errorf("hook copied without a gate: %d copies", len(f.copies))
	}
	if _, ok := envMap(f.created.Config.Env)["ACTIONS_RUNNER_HOOK_JOB_STARTED"]; ok {
		t.Error("hook env var set without a gate")
	}
}

func TestStartRunnerWithGateInstallsHook(t *testing.T) {
	f := &fakeDocker{}
	p := newTestProvisioner(f)
	gate := &GateParams{URL: "http://host.docker.internal:8081", Token: "secret", Timeout: 195 * time.Second}
	if _, _, err := p.StartRunner(context.Background(), "runner-high-cpu-7", &config.Profile{CPUs: "4", Memory: "8g"}, "jit", "http://proxy:8080", gate); err != nil {
		t.Fatal(err)
	}

	env := envMap(f.created.Config.Env)
	want := map[string]string{
		"ACTIONS_RUNNER_HOOK_JOB_STARTED": HookPath,
		"GH_PROXY_RUNNER_NAME":            "runner-high-cpu-7",
		"GH_PROXY_GATE_URL":               "http://host.docker.internal:8081",
		"GH_PROXY_GATE_TOKEN":             "secret",
		"GH_PROXY_GATE_TIMEOUT":           "195",
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("env %s=%q, want %q", k, env[k], v)
		}
	}

	if len(f.copies) != 1 {
		t.Fatalf("copies=%d, want 1", len(f.copies))
	}
	if f.copies[0].DestinationPath != "/opt" {
		t.Errorf("copy destination=%q, want /opt", f.copies[0].DestinationPath)
	}

	// The archive holds the embedded hook at gh-proxy/job-started.sh, 0755.
	tr := tar.NewReader(strings.NewReader(string(f.copyData[0])))
	found := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Name == "gh-proxy/job-started.sh" {
			found = true
			if hdr.Mode != 0o755 {
				t.Errorf("hook mode=%o, want 755", hdr.Mode)
			}
			body, _ := io.ReadAll(tr)
			if string(body) != string(jobStartedHook) || !strings.Contains(string(body), "/v1/gate") {
				t.Error("hook body does not match the embedded script")
			}
		}
	}
	if !found {
		t.Fatal("hook file missing from archive")
	}
	if !strings.HasSuffix(HookPath, "/job-started.sh") || !strings.HasPrefix(HookPath, "/opt/gh-proxy/") {
		t.Errorf("HookPath %q does not match the archive layout", HookPath)
	}
}

func TestStartRunnerHookCopyFailureRemovesContainer(t *testing.T) {
	f := &fakeDocker{copyErr: errors.New("boom")}
	p := newTestProvisioner(f)
	_, _, err := p.StartRunner(context.Background(), "r", &config.Profile{CPUs: "1", Memory: "2g"}, "jit", "http://proxy:8080", &GateParams{URL: "u", Token: "t"})
	if err == nil {
		t.Fatal("expected error when the hook copy fails")
	}
	if f.started {
		t.Error("container started despite missing hook")
	}
	if len(f.removed) != 1 {
		t.Errorf("container not cleaned up: removed=%v", f.removed)
	}
}

func TestUpdateResourcesSetsMemorySwap(t *testing.T) {
	f := &fakeDocker{}
	p := newTestProvisioner(f)
	if err := p.UpdateResources(context.Background(), "cid", 4e9, 8<<30); err != nil {
		t.Fatal(err)
	}
	if len(f.updates) != 1 {
		t.Fatalf("updates=%d, want 1", len(f.updates))
	}
	res := f.updates[0].Resources
	if res.NanoCPUs != 4e9 || res.Memory != 8<<30 || res.MemorySwap != 8<<30 {
		t.Errorf("update resources = %+v, want 4 CPU, 8g, memory-swap 8g", res)
	}
}
