package podnode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/virtual-kubelet/virtual-kubelet/errdefs"
	"github.com/virtual-kubelet/virtual-kubelet/node/api"
	corev1 "k8s.io/api/core/v1"
	utilexec "k8s.io/utils/exec"

	"github.com/inerplat/idleloom/internal/procgroup"
)

// Config describes one Native node's Pod runtime.
type Config struct {
	// NodeName is the Kubernetes Node this runtime backs.
	NodeName string
	// PodIP is the address every Pod on this node reports. Pods share it,
	// because their processes all live in the host's network namespace.
	PodIP string
	// Root holds the per-Pod work directories and their records.
	Root string
	// CacheDir is the node-wide directory that outlives Pods.
	CacheDir string
	// Objects reads the ConfigMaps and Secrets Pods refer to.
	Objects ObjectSource
	// Events records a Kubernetes event about a Pod.
	Events func(pod *corev1.Pod, eventType, reason, message string)
	// Deleted is called once a deleted Pod's processes have exited, so the
	// Pod object can be removed without waiting out its grace period.
	Deleted func(pod *corev1.Pod)
	Logf    func(format string, values ...any)
	// HostEnv reads the agent's own environment; it defaults to os.Getenv.
	HostEnv func(string) string
	Now     func() time.Time

	// Timing. The zero value of each selects the Kubernetes default.
	BackoffBase   time.Duration
	BackoffMax    time.Duration
	BackoffReset  time.Duration
	ProbeUnit     time.Duration
	ConfigRetry   time.Duration
	VolumeRefresh time.Duration
	AdoptInterval time.Duration
}

// Provider runs the Pods bound to one Native node as host processes.
type Provider struct {
	config Config

	mu   sync.Mutex
	pods map[string]*podRunner

	notifyMu sync.Mutex
	notify   func(*corev1.Pod)
	pending  []*corev1.Pod
	deliver  sync.Once
	wake     chan struct{}
}

// NewProvider prepares the runtime. Call Recover before handing it to the
// Pod controller so Pods that survived an agent restart are known to it.
func NewProvider(config Config) (*Provider, error) {
	if config.NodeName == "" || config.Root == "" || config.Objects == nil {
		return nil, fmt.Errorf("the node name, root directory, and object source are required")
	}
	if config.CacheDir == "" {
		config.CacheDir = filepath.Join(config.Root, "cache")
	}
	if config.HostEnv == nil {
		config.HostEnv = os.Getenv
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	defaults := []struct {
		value    *time.Duration
		fallback time.Duration
	}{
		{&config.BackoffBase, 10 * time.Second}, {&config.BackoffMax, 5 * time.Minute}, {&config.BackoffReset, 10 * time.Minute},
		{&config.ProbeUnit, time.Second}, {&config.ConfigRetry, 10 * time.Second}, {&config.VolumeRefresh, time.Minute},
		{&config.AdoptInterval, time.Second},
	}
	for _, item := range defaults {
		if *item.value <= 0 {
			*item.value = item.fallback
		}
	}
	provider := &Provider{config: config, pods: map[string]*podRunner{}, wake: make(chan struct{}, 1)}
	if err := os.MkdirAll(provider.podsRoot(), 0o755); err != nil {
		return nil, err
	}
	return provider, nil
}

func (p *Provider) podsRoot() string {
	return filepath.Join(p.config.Root, "pods")
}

func (p *Provider) now() time.Time {
	return p.config.Now()
}

func (p *Provider) logf(format string, values ...any) {
	if p.config.Logf != nil {
		p.config.Logf(format, values...)
	}
}

// Recover reloads the Pods recorded by an earlier run of the agent. Their
// processes were never stopped, so a running container is picked up where it
// was rather than started a second time.
func (p *Provider) Recover() error {
	entries, err := os.ReadDir(p.podsRoot())
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(p.podsRoot(), entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var record podRecord
		if err := json.Unmarshal(data, &record); err != nil || record.Pod == nil {
			p.logf("ignoring unreadable pod record %s", path)
			continue
		}
		runner := p.newRunner(record.Pod)
		if len(record.Status.ContainerStatuses) == len(record.Pod.Spec.Containers) && len(record.Status.InitContainerStatuses) == len(record.Pod.Spec.InitContainers) {
			// The host's address may have changed since the record was
			// written; the one this run was started with is current.
			addresses := runner.status
			runner.status = record.Status
			runner.status.HostIP, runner.status.HostIPs = addresses.HostIP, addresses.HostIPs
			runner.status.PodIP, runner.status.PodIPs = addresses.PodIP, addresses.PodIPs
		}
		runner.initDone = record.InitDone
		for location, target := range record.Links {
			runner.volumes.links[location] = target
		}
		for _, statuses := range [][]corev1.ContainerStatus{runner.status.InitContainerStatuses, runner.status.ContainerStatuses} {
			for index := range statuses {
				// Readiness is re-established by the probes, not remembered.
				started := false
				statuses[index].Started, statuses[index].Ready = &started, false
			}
		}
		runner.refreshConditions()
		p.mu.Lock()
		p.pods[runner.key()] = runner
		p.mu.Unlock()
		if phase := runner.status.Phase; phase == corev1.PodSucceeded || phase == corev1.PodFailed {
			close(runner.done)
			continue
		}
		runner.start(record.Processes)
	}
	return nil
}

// StopAll force-stops every Pod process recorded under root and removes what
// the Pods left outside it. It is for taking a host out of the cluster, when
// no agent is left to stop them one by one; the caller removes root itself.
func StopAll(root string) error {
	directory := filepath.Join(root, "pods")
	entries, err := os.ReadDir(directory)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			failures = append(failures, err.Error())
			continue
		}
		var record podRecord
		if err := json.Unmarshal(data, &record); err != nil {
			continue
		}
		for name, recorded := range record.Processes {
			if !sameProcess(recorded.PID, recorded.Token) {
				continue
			}
			if err := procgroup.Kill(recorded.PID); err != nil {
				failures = append(failures, fmt.Sprintf("stop container %s (process %d): %v", name, recorded.PID, err))
			}
		}
		for location, target := range record.Links {
			if current, err := os.Readlink(location); err == nil && current == target {
				_ = os.Remove(location)
			}
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("stop pod processes: %s", strings.Join(failures, "; "))
	}
	return nil
}

// CreatePod starts a Pod's processes.
func (p *Provider) CreatePod(_ context.Context, pod *corev1.Pod) error {
	key := pod.Namespace + "/" + pod.Name
	p.mu.Lock()
	existing := p.pods[key]
	p.mu.Unlock()
	if existing != nil {
		if existing.snapshot().UID == pod.UID {
			existing.setPod(pod.DeepCopy())
			return nil
		}
		// A Pod of the same name was replaced before its predecessor was
		// reported gone; the old processes must not outlive it.
		p.discard(existing, nil)
	}
	runner := p.newRunner(pod.DeepCopy())
	p.mu.Lock()
	p.pods[key] = runner
	p.mu.Unlock()
	runner.mutate(func() {})
	runner.start(nil)
	return nil
}

// UpdatePod records the Pod's new metadata. Nothing a Pod may change after
// creation affects its running processes.
func (p *Provider) UpdatePod(_ context.Context, pod *corev1.Pod) error {
	runner, err := p.runner(pod.Namespace, pod.Name)
	if err != nil {
		return err
	}
	runner.setPod(pod.DeepCopy())
	return nil
}

// DeletePod stops the Pod's processes. It returns at once; the terminal
// status is published when they have exited, within the Pod's grace period.
func (p *Provider) DeletePod(_ context.Context, pod *corev1.Pod) error {
	runner, err := p.runner(pod.Namespace, pod.Name)
	if err != nil {
		return err
	}
	var grace *time.Duration
	if pod.DeletionGracePeriodSeconds != nil {
		period := time.Duration(*pod.DeletionGracePeriodSeconds) * time.Second
		grace = &period
	}
	go func() {
		p.discard(runner, grace)
		if p.config.Deleted != nil {
			p.config.Deleted(pod)
		}
	}()
	return nil
}

func (p *Provider) discard(runner *podRunner, grace *time.Duration) {
	runner.stop(grace)
	p.mu.Lock()
	if p.pods[runner.key()] == runner {
		delete(p.pods, runner.key())
	}
	p.mu.Unlock()
	if err := runner.remove(); err != nil {
		p.logf("pod %s: remove work directory: %v", runner.key(), err)
	}
}

func (p *Provider) runner(namespace, name string) (*podRunner, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	runner, ok := p.pods[namespace+"/"+name]
	if !ok {
		return nil, errdefs.NotFoundf("pod %s/%s is not running on this node", namespace, name)
	}
	return runner, nil
}

// GetPod returns the Pod with its current status.
func (p *Provider) GetPod(_ context.Context, namespace, name string) (*corev1.Pod, error) {
	runner, err := p.runner(namespace, name)
	if err != nil {
		return nil, err
	}
	return runner.snapshot(), nil
}

// GetPodStatus returns the Pod's current status.
func (p *Provider) GetPodStatus(ctx context.Context, namespace, name string) (*corev1.PodStatus, error) {
	pod, err := p.GetPod(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	return &pod.Status, nil
}

// GetPods lists every Pod this node holds.
func (p *Provider) GetPods(context.Context) ([]*corev1.Pod, error) {
	p.mu.Lock()
	runners := make([]*podRunner, 0, len(p.pods))
	for _, runner := range p.pods {
		runners = append(runners, runner)
	}
	p.mu.Unlock()
	pods := make([]*corev1.Pod, 0, len(runners))
	for _, runner := range runners {
		pods = append(pods, runner.snapshot())
	}
	return pods, nil
}

// NotifyPods registers the callback that receives every Pod status change.
func (p *Provider) NotifyPods(ctx context.Context, notify func(*corev1.Pod)) {
	p.notifyMu.Lock()
	p.notify = notify
	p.notifyMu.Unlock()
	p.deliver.Do(func() {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-p.wake:
				}
				for {
					p.notifyMu.Lock()
					if len(p.pending) == 0 {
						p.notifyMu.Unlock()
						break
					}
					pod, callback := p.pending[0], p.notify
					p.pending = p.pending[1:]
					p.notifyMu.Unlock()
					callback(pod)
				}
			}
		}()
	})
	p.signal()
}

// publish queues a status change. Delivery happens on one goroutine so the
// controller sees changes in the order they were made, and a slow API server
// never blocks a container's supervisor.
func (p *Provider) publish(pod *corev1.Pod) {
	p.notifyMu.Lock()
	p.pending = append(p.pending, pod)
	p.notifyMu.Unlock()
	p.signal()
}

func (p *Provider) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// GetContainerLogs streams a container's log file.
func (p *Provider) GetContainerLogs(ctx context.Context, namespace, podName, containerName string, options api.ContainerLogOpts) (io.ReadCloser, error) {
	runner, err := p.runner(namespace, podName)
	if err != nil {
		return nil, err
	}
	if findContainer(runner.snapshot(), containerName) == nil {
		return nil, errdefs.NotFoundf("pod %s/%s has no container %q", namespace, podName, containerName)
	}
	path := runner.logPath(containerName)
	if options.Previous {
		path = previousLog(path)
	}
	running := func() bool {
		select {
		case <-runner.done:
			return false
		default:
			return true
		}
	}
	return openLog(ctx, path, options, running)
}

// RunInContainer runs a command in the container's environment and working
// directory. There is no container to enter, so this is a new host process
// that sees what the container's process sees.
func (p *Provider) RunInContainer(ctx context.Context, namespace, podName, containerName string, command []string, attach api.AttachIO) error {
	runner, err := p.runner(namespace, podName)
	if err != nil {
		return err
	}
	runtime, ok := runner.runtime(containerName)
	if !ok {
		return errdefs.NotFoundf("container %q of pod %s/%s has not been started", containerName, namespace, podName)
	}
	if len(command) == 0 {
		return errdefs.InvalidInput("a command is required")
	}
	path, err := lookPath(command[0], runtime.pathEnv, runtime.dir)
	if err != nil {
		return utilexec.CodeExitError{Err: err, Code: 127}
	}
	process := exec.Command(path, command[1:]...)
	process.Env = runtime.env
	process.Dir = runtime.dir
	if stdin := attach.Stdin(); stdin != nil {
		process.Stdin = stdin
	}
	if stdout := attach.Stdout(); stdout != nil {
		process.Stdout = stdout
		defer func() { _ = stdout.Close() }()
	}
	if stderr := attach.Stderr(); stderr != nil {
		process.Stderr = stderr
		defer func() { _ = stderr.Close() }()
	} else if attach.TTY() {
		// A terminal session has one output stream.
		process.Stderr = process.Stdout
	}
	procgroup.SetGroup(process)
	if err := process.Start(); err != nil {
		return utilexec.CodeExitError{Err: err, Code: 126}
	}
	done := make(chan error, 1)
	go func() { done <- process.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		_ = procgroup.Kill(process.Process.Pid)
		err = <-done
	}
	if exit, ok := err.(*exec.ExitError); ok {
		return utilexec.CodeExitError{Err: err, Code: exit.ExitCode()}
	}
	return err
}

// AttachToContainer is not available: a container's output goes to its log
// file, not to a stream that can be joined.
func (p *Provider) AttachToContainer(context.Context, string, string, string, api.AttachIO) error {
	return errdefs.InvalidInput("kubectl attach is not supported on a Native node; use kubectl logs -f or kubectl exec")
}

// PortForward connects the stream to a port on the host, where every Pod's
// processes listen.
func (p *Provider) PortForward(ctx context.Context, namespace, podName string, port int32, stream io.ReadWriteCloser) error {
	if _, err := p.runner(namespace, podName); err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()
	var connection net.Conn
	var err error
	for _, host := range []string{p.config.PodIP, "127.0.0.1"} {
		if host == "" {
			continue
		}
		if connection, err = (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(int(port)))); err == nil {
			break
		}
	}
	if err != nil {
		return err
	}
	defer func() { _ = connection.Close() }()
	finished := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(connection, stream); finished <- struct{}{} }()
	go func() { _, _ = io.Copy(stream, connection); finished <- struct{}{} }()
	select {
	case <-finished:
	case <-ctx.Done():
	}
	return nil
}
