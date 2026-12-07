package runner

import (
	"archive/tar"
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/reidg44/gh-runners-proxy-assignment/internal/config"
	"github.com/reidg44/gh-runners-proxy-assignment/internal/dockerutil"
	"github.com/reidg44/gh-runners-proxy-assignment/internal/units"
)

const networkName = "gh-proxy-runners"

// HookPath is where the job-start gate hook is installed in each container.
// GitHub's docs say hooks must not live in the runner application directory
// (/home/runner in this image); /opt is root-owned, so the hook is copied in
// as root before the container starts.
const HookPath = "/opt/gh-proxy/job-started.sh"

//go:embed hooks/job-started.sh
var jobStartedHook []byte

// GateParams configures the job-start gate for one runner. A nil
// *GateParams starts the runner without the hook (best-effort routing).
type GateParams struct {
	URL     string        // gate base URL reachable from the container
	Token   string        // per-runner secret the hook presents
	Timeout time.Duration // hook's own deadline (GitHub has no hook timeout)
}

// Provisioner manages Docker container lifecycle for GitHub Actions runners.
type Provisioner struct {
	docker       client.APIClient
	image        string
	networkID    string
	gatewayIP    string
	postJobGrace time.Duration
	logger       *slog.Logger
}

// New creates a Provisioner, pulling the runner image and creating the bridge
// network. postJobGrace keeps containers alive after the runner process exits
// so callers (the metrics collector) can still read cgroup files; pass 0 to
// have containers exit as soon as the runner does.
func New(ctx context.Context, imageName string, postJobGrace time.Duration, logger *slog.Logger) (*Provisioner, error) {
	cli, err := dockerutil.NewClient()
	if err != nil {
		return nil, err
	}

	p := &Provisioner{
		docker:       cli,
		image:        imageName,
		postJobGrace: postJobGrace,
		logger:       logger,
	}

	if err := p.ensureImage(ctx); err != nil {
		return nil, err
	}

	if err := p.ensureNetwork(ctx); err != nil {
		return nil, err
	}

	return p, nil
}

// DockerClient exposes the underlying Docker client so other components
// (e.g. the metrics collector) can share the connection.
func (p *Provisioner) DockerClient() client.APIClient {
	return p.docker
}

// GatewayIP returns the address containers should use to reach the host.
// On Docker Desktop (macOS/Windows), the bridge gateway IP doesn't route to
// the host, so we use host.docker.internal instead.
func (p *Provisioner) GatewayIP() string {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return "host.docker.internal"
	}
	return p.gatewayIP
}

// StartRunner creates and starts a Docker container for a JIT runner. With a
// non-nil gate, the job-start hook is installed and wired up so the job waits
// for the listener to bind and resize the container before its first step.
func (p *Provisioner) StartRunner(ctx context.Context, name string, profile *config.Profile, jitConfig string, proxyURL string, gate *GateParams) (containerID string, containerIP string, err error) {
	nanoCPUs, err := units.ParseCPU(profile.CPUs)
	if err != nil {
		return "", "", fmt.Errorf("parsing CPUs %q: %w", profile.CPUs, err)
	}
	memoryBytes, err := units.ParseMemory(profile.Memory)
	if err != nil {
		return "", "", fmt.Errorf("parsing memory %q: %w", profile.Memory, err)
	}

	cmd := "/home/runner/run.sh"
	if p.postJobGrace > 0 {
		// PID 1 only receives SIGTERM if a handler is installed, and bash
		// runs traps only after the foreground command finishes — so docker
		// stop lets run.sh finish cleanly, then interrupts the grace sleep
		// immediately instead of waiting out Docker's 10s SIGKILL timeout.
		cmd = fmt.Sprintf("trap 'exit 0' TERM; %s; sleep %d & wait $!", cmd, int(p.postJobGrace.Seconds()))
	}

	resp, err := p.docker.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image: p.image,
			Cmd:   []string{"bash", "-c", cmd},
			Env:   runnerEnv(name, jitConfig, proxyURL, gate),
			User:  "runner",
		},
		HostConfig: &container.HostConfig{
			Resources: resources(nanoCPUs, memoryBytes),
		},
		NetworkingConfig: &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{
				networkName: {NetworkID: p.networkID},
			},
		},
		Name: name,
	})
	if err != nil {
		return "", "", fmt.Errorf("creating container: %w", err)
	}

	if gate != nil {
		if err := p.installHook(ctx, resp.ID); err != nil {
			_, _ = p.docker.ContainerRemove(ctx, resp.ID, client.ContainerRemoveOptions{Force: true})
			return "", "", fmt.Errorf("installing job-start hook: %w", err)
		}
	}

	if _, err := p.docker.ContainerStart(ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
		// Clean up on failure
		_, _ = p.docker.ContainerRemove(ctx, resp.ID, client.ContainerRemoveOptions{Force: true})
		return "", "", fmt.Errorf("starting container: %w", err)
	}

	// Get container IP
	inspect, err := p.docker.ContainerInspect(ctx, resp.ID, client.ContainerInspectOptions{})
	if err != nil {
		return "", "", fmt.Errorf("inspecting container: %w", err)
	}

	ip := ""
	if ns := inspect.Container.NetworkSettings; ns != nil {
		if ep, ok := ns.Networks[networkName]; ok && ep != nil && ep.IPAddress.IsValid() {
			ip = ep.IPAddress.String()
		}
	}

	p.logger.Info("container started",
		"name", name,
		"container_id", dockerutil.ShortID(resp.ID),
		"ip", ip,
		"cpus", profile.CPUs,
		"memory", profile.Memory,
	)

	return resp.ID, ip, nil
}

// runnerEnv builds the container environment: the JIT config, the proxy, and
// (when gated) the job-start hook and the values it needs.
func runnerEnv(name, jitConfig, proxyURL string, gate *GateParams) []string {
	env := []string{
		"ACTIONS_RUNNER_INPUT_JITCONFIG=" + jitConfig,
		"https_proxy=" + proxyURL,
		"http_proxy=" + proxyURL,
		"HTTPS_PROXY=" + proxyURL,
		"HTTP_PROXY=" + proxyURL,
	}
	if gate != nil {
		env = append(env,
			"ACTIONS_RUNNER_HOOK_JOB_STARTED="+HookPath,
			"GH_PROXY_RUNNER_NAME="+name,
			"GH_PROXY_GATE_URL="+gate.URL,
			"GH_PROXY_GATE_TOKEN="+gate.Token,
			fmt.Sprintf("GH_PROXY_GATE_TIMEOUT=%d", int(gate.Timeout.Seconds())),
		)
	}
	return env
}

// resources returns container limits with MemorySwap equal to Memory. Docker
// refuses to raise Memory above the current memory-swap limit unless both are
// updated together, and equal values also disable swap inside runners, which
// keeps the limits honest.
func resources(nanoCPUs, memoryBytes int64) container.Resources {
	return container.Resources{
		NanoCPUs:   nanoCPUs,
		Memory:     memoryBytes,
		MemorySwap: memoryBytes,
	}
}

// installHook copies the embedded job-start hook into the created (not yet
// started) container. The copy runs as root, so it can write under /opt.
func (p *Provisioner) installHook(ctx context.Context, containerID string) error {
	archive, err := hookArchive()
	if err != nil {
		return err
	}
	_, err = p.docker.CopyToContainer(ctx, containerID, client.CopyToContainerOptions{
		DestinationPath: "/opt",
		Content:         archive,
	})
	return err
}

// hookArchive builds the tar stream CopyToContainer extracts under /opt:
// gh-proxy/ and gh-proxy/job-started.sh, root-owned, mode 0755.
func hookArchive() (io.Reader, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	now := time.Now()
	if err := tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeDir, Name: "gh-proxy/", Mode: 0o755, ModTime: now,
	}); err != nil {
		return nil, err
	}
	if err := tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg, Name: "gh-proxy/job-started.sh", Mode: 0o755,
		Size: int64(len(jobStartedHook)), ModTime: now,
	}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(jobStartedHook); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return &buf, nil
}

// UpdateResources changes a running container's CPU and memory limits in
// place. The cgroup files (cpu.max, memory.max) change immediately, so a job
// held at the gate starts its first step under the new limits.
func (p *Provisioner) UpdateResources(ctx context.Context, containerID string, nanoCPUs, memoryBytes int64) error {
	res := resources(nanoCPUs, memoryBytes)
	result, err := p.docker.ContainerUpdate(ctx, containerID, client.ContainerUpdateOptions{Resources: &res})
	if err != nil {
		return fmt.Errorf("updating container %s: %w", dockerutil.ShortID(containerID), err)
	}
	for _, w := range result.Warnings {
		p.logger.Warn("container update warning", "container_id", dockerutil.ShortID(containerID), "warning", w)
	}
	return nil
}

// HostResources reports the CPUs and memory Docker can hand out (the Docker
// Desktop VM's, on macOS).
func (p *Provisioner) HostResources(ctx context.Context) (cpus int, memoryBytes int64, err error) {
	info, err := p.docker.Info(ctx, client.InfoOptions{})
	if err != nil {
		return 0, 0, fmt.Errorf("reading docker info: %w", err)
	}
	return info.Info.NCPU, info.Info.MemTotal, nil
}

// StopRunner stops and removes a runner container.
func (p *Provisioner) StopRunner(ctx context.Context, containerID string) error {
	p.logger.Info("stopping container", "container_id", dockerutil.ShortID(containerID))

	if _, err := p.docker.ContainerStop(ctx, containerID, client.ContainerStopOptions{}); err != nil {
		p.logger.Warn("failed to stop container, forcing removal", "error", err)
	}

	if _, err := p.docker.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{Force: true}); err != nil {
		return fmt.Errorf("removing container %s: %w", dockerutil.ShortID(containerID), err)
	}

	return nil
}

// StopAll stops and removes all tracked containers concurrently. Used for
// graceful shutdown, where each sequential stop could otherwise wait the full
// SIGTERM timeout.
func (p *Provisioner) StopAll(ctx context.Context, containerIDs []string) {
	var wg sync.WaitGroup
	for _, id := range containerIDs {
		wg.Go(func() {
			if err := p.StopRunner(ctx, id); err != nil {
				p.logger.Error("failed to stop container during shutdown", "container_id", dockerutil.ShortID(id), "error", err)
			}
		})
	}
	wg.Wait()
}

// ensureImage pulls the runner image only if it isn't already present locally.
// Run `docker pull` manually to pick up a newer tag.
func (p *Provisioner) ensureImage(ctx context.Context) error {
	if _, err := p.docker.ImageInspect(ctx, p.image); err == nil {
		p.logger.Info("runner image present locally", "image", p.image)
		return nil
	}

	p.logger.Info("pulling runner image", "image", p.image)
	reader, err := p.docker.ImagePull(ctx, p.image, client.ImagePullOptions{})
	if err != nil {
		return fmt.Errorf("pulling image %s: %w", p.image, err)
	}
	defer reader.Close()
	// Consume the output to complete the pull
	_, _ = io.Copy(io.Discard, reader)
	p.logger.Info("image pull complete", "image", p.image)
	return nil
}

func (p *Provisioner) ensureNetwork(ctx context.Context) error {
	// Check if network exists
	networks, err := p.docker.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		return fmt.Errorf("listing networks: %w", err)
	}
	for _, n := range networks.Items {
		if n.Name == networkName {
			p.networkID = n.ID
			// Inspect to get gateway
			inspect, err := p.docker.NetworkInspect(ctx, n.ID, client.NetworkInspectOptions{})
			if err != nil {
				return fmt.Errorf("inspecting network: %w", err)
			}
			p.gatewayIP = firstGateway(inspect.Network.IPAM)
			p.logger.Info("using existing network", "name", networkName, "gateway", p.gatewayIP)
			return nil
		}
	}

	// Create network
	resp, err := p.docker.NetworkCreate(ctx, networkName, client.NetworkCreateOptions{
		Driver: "bridge",
	})
	if err != nil {
		return fmt.Errorf("creating network %s: %w", networkName, err)
	}
	p.networkID = resp.ID

	// Inspect to get gateway IP
	inspect, err := p.docker.NetworkInspect(ctx, resp.ID, client.NetworkInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspecting new network: %w", err)
	}
	p.gatewayIP = firstGateway(inspect.Network.IPAM)

	p.logger.Info("created network", "name", networkName, "id", dockerutil.ShortID(resp.ID), "gateway", p.gatewayIP)
	return nil
}

// firstGateway returns the gateway of the network's first IPAM config, or ""
// when there is none.
func firstGateway(ipam network.IPAM) string {
	if len(ipam.Config) > 0 && ipam.Config[0].Gateway.IsValid() {
		return ipam.Config[0].Gateway.String()
	}
	return ""
}
