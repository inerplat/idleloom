package podnode

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Reasons reported in container and Pod status. The ones the kubelet also
// uses keep its spelling so existing tooling recognises them.
const (
	reasonUnsupported     = "UnsupportedOnNativeNode"
	reasonConfigError     = "CreateContainerConfigError"
	reasonStartError      = "StartError"
	reasonCrashLoop       = "CrashLoopBackOff"
	reasonCompleted       = "Completed"
	reasonError           = "Error"
	reasonStatusUnknown   = "ContainerStatusUnknown"
	reasonPodInitializing = "PodInitializing"
)

// procRecord identifies a running container process across agent restarts.
type procRecord struct {
	PID       int       `json:"pid"`
	Token     string    `json:"token"`
	StartedAt time.Time `json:"startedAt"`
}

// podRecord is everything needed to pick a Pod back up after the agent
// restarts: its processes keep running in their own groups meanwhile.
type podRecord struct {
	Pod       *corev1.Pod           `json:"pod"`
	Status    corev1.PodStatus      `json:"status"`
	InitDone  bool                  `json:"initDone"`
	Processes map[string]procRecord `json:"processes,omitempty"`
	// Links are the absolute mount paths created outside the work directory.
	Links map[string]string `json:"links,omitempty"`
}

// containerRuntime is the resolved execution context of a started container,
// kept so probes and exec run in the same environment as the container.
type containerRuntime struct {
	env     []string
	dir     string
	pathEnv string
}

type podRunner struct {
	provider *Provider
	id       string
	workDir  string
	record   string
	volumes  *volumes

	mu        sync.Mutex
	pod       *corev1.Pod
	status    corev1.PodStatus
	initDone  bool
	processes map[string]procRecord
	runtimes  map[string]containerRuntime
	notes     map[string]bool
	grace     time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

func (p *Provider) newRunner(pod *corev1.Pod) *podRunner {
	workDir := filepath.Join(p.podsRoot(), string(pod.UID))
	runner := &podRunner{
		provider: p, id: pod.Namespace + "/" + pod.Name, workDir: workDir, record: workDir + ".json",
		volumes:   newVolumes(workDir, p.config.PodIP, p.config.NodeName, p.config.Objects),
		pod:       pod,
		processes: map[string]procRecord{}, runtimes: map[string]containerRuntime{}, notes: map[string]bool{},
		grace: 30 * time.Second,
		done:  make(chan struct{}),
	}
	runner.ctx, runner.cancel = context.WithCancel(context.Background())
	if pod.Spec.TerminationGracePeriodSeconds != nil {
		runner.grace = time.Duration(*pod.Spec.TerminationGracePeriodSeconds) * time.Second
	}
	now := metav1.NewTime(p.now())
	runner.status = corev1.PodStatus{
		Phase: corev1.PodPending, StartTime: &now,
		HostIP: p.config.PodIP, PodIP: p.config.PodIP,
	}
	if p.config.PodIP != "" {
		runner.status.HostIPs = []corev1.HostIP{{IP: p.config.PodIP}}
		runner.status.PodIPs = []corev1.PodIP{{IP: p.config.PodIP}}
	}
	for _, container := range pod.Spec.InitContainers {
		runner.status.InitContainerStatuses = append(runner.status.InitContainerStatuses, initialContainerStatus(container, reasonPodInitializing))
	}
	for _, container := range pod.Spec.Containers {
		runner.status.ContainerStatuses = append(runner.status.ContainerStatuses, initialContainerStatus(container, "ContainerCreating"))
	}
	runner.refreshConditions()
	return runner
}

func initialContainerStatus(container corev1.Container, reason string) corev1.ContainerStatus {
	started := false
	return corev1.ContainerStatus{
		Name: container.Name, Image: container.Image, Started: &started,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}},
	}
}

// start launches the Pod's lifecycle. adopt carries the processes recorded by
// an earlier run of the agent.
func (r *podRunner) start(adopt map[string]procRecord) {
	go func() {
		defer close(r.done)
		r.run(r.ctx, adopt)
	}()
}

func (r *podRunner) run(ctx context.Context, adopt map[string]procRecord) {
	pod := r.snapshot()
	if err := validatePod(pod); err != nil {
		// The Pod stays Pending with the reason rather than failing: a
		// failed Pod is recreated by its controller, and the replacement
		// would be held back for exactly the same reason.
		r.event(corev1.EventTypeWarning, reasonUnsupported, err.Error())
		r.mutate(func() {
			r.status.Reason, r.status.Message = reasonUnsupported, err.Error()
			r.setAllWaiting(reasonUnsupported, err.Error())
		})
		return
	}
	for {
		err := r.prepare(ctx)
		if err == nil {
			break
		}
		r.eventOnce(corev1.EventTypeWarning, reasonConfigError, err.Error())
		r.mutate(func() { r.setAllWaiting(reasonConfigError, err.Error()) })
		if !sleep(ctx, r.provider.config.ConfigRetry) {
			return
		}
	}
	if !r.initialized() {
		// Init containers are expected to be idempotent, so one interrupted
		// by an agent restart is simply run again from the start.
		for _, record := range adopt {
			if adopted := adoptProcess(record.PID, record.Token, record.StartedAt, r.provider.config.AdoptInterval); adopted != nil {
				adopted.stop(0)
			}
		}
		adopt = nil
		for index := range pod.Spec.InitContainers {
			succeeded := r.supervise(ctx, &pod.Spec.InitContainers[index], true, nil)
			if ctx.Err() != nil {
				return
			}
			if !succeeded {
				r.mutate(func() {
					r.status.Phase = corev1.PodFailed
					r.status.Reason, r.status.Message = "InitContainerFailed", fmt.Sprintf("init container %q failed", pod.Spec.InitContainers[index].Name)
				})
				return
			}
		}
		r.mutate(func() {
			r.initDone = true
			for index := range r.status.ContainerStatuses {
				if waiting := r.status.ContainerStatuses[index].State.Waiting; waiting != nil && waiting.Reason == reasonPodInitializing {
					waiting.Reason = "ContainerCreating"
				}
			}
		})
	}
	r.mutate(func() { r.status.Phase = corev1.PodRunning })

	refreshCtx, stopRefresh := context.WithCancel(ctx)
	defer stopRefresh()
	go r.refreshVolumes(refreshCtx)

	results := make([]bool, len(pod.Spec.Containers))
	var group sync.WaitGroup
	for index := range pod.Spec.Containers {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			container := &pod.Spec.Containers[index]
			var record *procRecord
			if recorded, ok := adopt[container.Name]; ok {
				record = &recorded
			}
			results[index] = r.supervise(ctx, container, false, record)
		}(index)
	}
	group.Wait()
	if ctx.Err() != nil {
		return
	}
	phase := corev1.PodSucceeded
	for _, succeeded := range results {
		if !succeeded {
			phase = corev1.PodFailed
		}
	}
	r.mutate(func() { r.status.Phase = phase })
}

// prepare builds the Pod's directories and volumes.
func (r *podRunner) prepare(ctx context.Context) error {
	// The work directory holds Secret volumes and the Pod's logs, so only
	// the user running the node may enter it.
	if err := os.MkdirAll(r.workDir, 0o700); err != nil {
		return err
	}
	for _, directory := range []string{filepath.Join(r.workDir, "home"), filepath.Join(r.workDir, "logs"), r.provider.config.CacheDir} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			return err
		}
	}
	notes, err := r.volumes.sync(ctx, r.snapshot())
	for _, note := range notes {
		r.eventOnce(corev1.EventTypeNormal, "VolumeNote", note)
	}
	return err
}

// refreshVolumes rewrites ConfigMap, Secret and downward API files when their
// source changes, as a kubelet would.
func (r *podRunner) refreshVolumes(ctx context.Context) {
	for sleep(ctx, r.provider.config.VolumeRefresh) {
		if _, err := r.volumes.sync(ctx, r.snapshot()); err != nil && ctx.Err() == nil {
			r.provider.logf("pod %s: refresh volumes: %v", r.key(), err)
		}
	}
}

// supervise runs one container until it will not be restarted again and
// reports whether its last run succeeded.
func (r *podRunner) supervise(ctx context.Context, container *corev1.Container, init bool, adopt *procRecord) bool {
	config := r.provider.config
	policy := r.snapshot().Spec.RestartPolicy
	failures := 0
	var running *process
	lost := false
	if adopt != nil {
		if running = adoptProcess(adopt.PID, adopt.Token, adopt.StartedAt, config.AdoptInterval); running == nil {
			lost = true
		} else if _, _, err := r.containerContext(ctx, container); err != nil {
			// The process is fine; only probes and exec need this context.
			r.provider.logf("pod %s: resolve environment of adopted container %s: %v", r.key(), container.Name, err)
		}
	}
	for {
		var terminated corev1.ContainerStateTerminated
		switch {
		case lost:
			// The recorded process died while the agent was not watching.
			lost = false
			now := metav1.NewTime(r.provider.now())
			terminated = corev1.ContainerStateTerminated{
				ExitCode: exitUnknown, Reason: reasonStatusUnknown, StartedAt: metav1.NewTime(adopt.StartedAt), FinishedAt: now,
				Message: "the process exited while the node agent was not running, so its exit status is unknown",
			}
		default:
			if running == nil {
				started, err := r.startContainer(ctx, container)
				if err != nil {
					now := metav1.NewTime(r.provider.now())
					terminated = corev1.ContainerStateTerminated{ExitCode: 128, Reason: reasonStartError, Message: err.Error(), StartedAt: now, FinishedAt: now}
					r.event(corev1.EventTypeWarning, "Failed", fmt.Sprintf("container %s: %v", container.Name, err))
					break
				}
				running = started
				r.event(corev1.EventTypeNormal, "Started", fmt.Sprintf("Started container %s as process %d", container.Name, running.pid))
			}
			terminated = r.watch(ctx, container, init, running)
			running = nil
		}
		ranFor := terminated.FinishedAt.Sub(terminated.StartedAt.Time)
		r.mutate(func() {
			status := r.containerStatus(container.Name, init)
			status.State = corev1.ContainerState{Terminated: &terminated}
			status.Ready = false
			*status.Started = false
			delete(r.processes, container.Name)
		})
		if ctx.Err() != nil {
			return false
		}
		succeeded := terminated.ExitCode == 0
		restart := !succeeded && policy != corev1.RestartPolicyNever
		if !init && policy == corev1.RestartPolicyAlways {
			restart = true
		}
		if !restart {
			return succeeded
		}
		if ranFor >= config.BackoffReset {
			failures = 0
		}
		failures++
		delay := backoff(failures, config.BackoffBase, config.BackoffMax)
		r.mutate(func() {
			status := r.containerStatus(container.Name, init)
			status.LastTerminationState = corev1.ContainerState{Terminated: &terminated}
			status.RestartCount++
			if delay > 0 {
				status.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
					Reason:  reasonCrashLoop,
					Message: fmt.Sprintf("back-off %s restarting failed container %s", delay, container.Name),
				}}
			}
		})
		if delay > 0 {
			r.event(corev1.EventTypeWarning, "BackOff", fmt.Sprintf("Back-off restarting container %s", container.Name))
		}
		if !sleep(ctx, delay) {
			return false
		}
		rotateLog(r.logPath(container.Name))
	}
}

// watch follows a running container until its process exits, stopping it when
// the Pod is deleted or a probe gives up on it.
func (r *podRunner) watch(ctx context.Context, container *corev1.Container, init bool, running *process) corev1.ContainerStateTerminated {
	r.mutate(func() {
		status := r.containerStatus(container.Name, init)
		status.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(running.startedAt)}}
		status.ContainerID = fmt.Sprintf("idleloom://%d", running.pid)
		status.Ready = false
		*status.Started = init || container.StartupProbe == nil
		r.processes[container.Name] = procRecord{PID: running.pid, Token: running.token, StartedAt: running.startedAt}
	})
	probeCtx, stopProbes := context.WithCancel(ctx)
	unhealthy := make(chan string, 2)
	var probes sync.WaitGroup
	if !init {
		probes.Add(1)
		go func() {
			defer probes.Done()
			r.probe(probeCtx, container, unhealthy)
		}()
	}
	message := ""
	select {
	case <-running.exited:
	case <-ctx.Done():
		running.stop(r.gracePeriod())
	case message = <-unhealthy:
		r.event(corev1.EventTypeWarning, "Killing", fmt.Sprintf("container %s %s; restarting it", container.Name, message))
		running.stop(r.gracePeriod())
	}
	stopProbes()
	probes.Wait()
	result := running.result
	terminated := corev1.ContainerStateTerminated{
		ExitCode: result.code, Signal: result.signal, Message: message,
		StartedAt: metav1.NewTime(running.startedAt), FinishedAt: metav1.NewTime(result.at),
		ContainerID: fmt.Sprintf("idleloom://%d", running.pid),
	}
	switch {
	case result.unknown:
		terminated.Reason = reasonStatusUnknown
		terminated.Message = "the process was started by an earlier run of the node agent, so its exit status is unknown"
	case result.code == 0:
		terminated.Reason = reasonCompleted
	default:
		terminated.Reason = reasonError
	}
	return terminated
}

// containerContext resolves what a container's process sees: its
// environment, its volume mounts, and its working directory.
func (r *podRunner) containerContext(ctx context.Context, container *corev1.Container) (*environment, string, error) {
	pod := r.snapshot()
	config := r.provider.config
	env, err := buildEnvironment(ctx, environmentInput{
		Pod: pod, Container: container, PodIP: config.PodIP, NodeName: config.NodeName,
		WorkDir: r.workDir, CacheDir: config.CacheDir, HostEnv: config.HostEnv, Objects: config.Objects,
	})
	if err != nil {
		return nil, "", err
	}
	notes, err := r.volumes.link(pod, container, env.lookup)
	for _, note := range notes {
		r.eventOnce(corev1.EventTypeNormal, "MountPath", note)
	}
	if err != nil {
		return nil, "", err
	}
	directory := r.workDir
	if container.WorkingDir != "" {
		directory = expand(container.WorkingDir, env.lookup)
		if !filepath.IsAbs(directory) {
			directory = filepath.Join(r.workDir, directory)
		}
		if err := os.MkdirAll(directory, 0o755); err != nil {
			return nil, "", fmt.Errorf("workingDir: %w", err)
		}
	}
	pathEnv, _ := env.lookup("PATH")
	r.mu.Lock()
	r.runtimes[container.Name] = containerRuntime{env: env.list(), dir: directory, pathEnv: pathEnv}
	r.mu.Unlock()
	return env, directory, nil
}

// startContainer launches the container's command.
func (r *podRunner) startContainer(ctx context.Context, container *corev1.Container) (*process, error) {
	env, directory, err := r.containerContext(ctx, container)
	if err != nil {
		return nil, err
	}
	command := append(expandAll(container.Command, env.lookup), expandAll(container.Args, env.lookup)...)
	pathEnv, _ := env.lookup("PATH")
	path, err := lookPath(command[0], pathEnv, directory)
	if err != nil {
		return nil, err
	}
	return startProcess(processSpec{path: path, args: command[1:], env: env.list(), dir: directory, logPath: r.logPath(container.Name)})
}

// probe drives the container's startup, liveness and readiness probes. A
// message sent on unhealthy asks the supervisor to restart the container.
func (r *podRunner) probe(ctx context.Context, container *corev1.Container, unhealthy chan<- string) {
	runtime, _ := r.runtime(container.Name)
	target := probeTarget{container: container, podIP: r.provider.config.PodIP, env: runtime.env, dir: runtime.dir, pathEnv: runtime.pathEnv}
	unit := r.provider.config.ProbeUnit
	if container.StartupProbe != nil {
		started := false
		probeLoop(ctx, container.StartupProbe, target, unit, func(healthy bool, err error) bool {
			started = healthy
			if !healthy {
				r.event(corev1.EventTypeWarning, "Unhealthy", fmt.Sprintf("container %s startup probe failed: %v", container.Name, err))
				unhealthy <- "failed its startup probe"
			}
			return true
		})
		if !started {
			return
		}
	}
	r.mutate(func() {
		status := r.containerStatus(container.Name, false)
		*status.Started = true
		status.Ready = container.ReadinessProbe == nil
	})
	var loops sync.WaitGroup
	if container.LivenessProbe != nil {
		loops.Add(1)
		go func() {
			defer loops.Done()
			probeLoop(ctx, container.LivenessProbe, target, unit, func(healthy bool, err error) bool {
				if healthy {
					return false
				}
				r.event(corev1.EventTypeWarning, "Unhealthy", fmt.Sprintf("container %s liveness probe failed: %v", container.Name, err))
				unhealthy <- "failed its liveness probe"
				return true
			})
		}()
	}
	if container.ReadinessProbe != nil {
		loops.Add(1)
		go func() {
			defer loops.Done()
			probeLoop(ctx, container.ReadinessProbe, target, unit, func(healthy bool, err error) bool {
				changed := false
				r.mutate(func() {
					status := r.containerStatus(container.Name, false)
					changed = status.Ready != healthy
					status.Ready = healthy
				})
				if changed && !healthy {
					r.event(corev1.EventTypeWarning, "Unhealthy", fmt.Sprintf("container %s readiness probe failed: %v", container.Name, err))
				}
				return false
			})
		}()
	}
	loops.Wait()
}

// probeLoop repeats a probe on its schedule. report is called each time the
// probe crosses its success or failure threshold, and returns true to stop.
func probeLoop(ctx context.Context, probe *corev1.Probe, target probeTarget, unit time.Duration, report func(healthy bool, err error) bool) {
	schedule := scheduleFor(probe, unit)
	if !sleep(ctx, schedule.initialDelay) {
		return
	}
	successes, failures := 0, 0
	for {
		err := runProbe(ctx, probe, target)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			successes, failures = successes+1, 0
			if successes == schedule.successThreshold && report(true, nil) {
				return
			}
		} else {
			successes, failures = 0, failures+1
			if failures == schedule.failureThreshold && report(false, err) {
				return
			}
		}
		if !sleep(ctx, schedule.period) {
			return
		}
	}
}

// stop terminates the Pod's processes and waits for them to exit.
func (r *podRunner) stop(grace *time.Duration) {
	if grace != nil {
		r.mu.Lock()
		r.grace = *grace
		r.mu.Unlock()
	}
	r.cancel()
	<-r.done
	r.mutate(func() {
		if r.status.Phase != corev1.PodSucceeded && r.status.Phase != corev1.PodFailed {
			r.status.Phase = corev1.PodSucceeded
			for _, status := range r.status.ContainerStatuses {
				if status.State.Terminated == nil || status.State.Terminated.ExitCode != 0 {
					r.status.Phase = corev1.PodFailed
				}
			}
		}
		for index := range r.status.ContainerStatuses {
			r.status.ContainerStatuses[index].Ready = false
		}
	})
}

// remove deletes everything the Pod left on the host.
func (r *podRunner) remove() error {
	r.volumes.unlink()
	if err := os.RemoveAll(r.workDir); err != nil {
		return err
	}
	if err := os.Remove(r.record); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (r *podRunner) gracePeriod() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.grace
}

func (r *podRunner) initialized() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.initDone
}

func (r *podRunner) runtime(container string) (containerRuntime, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	runtime, ok := r.runtimes[container]
	return runtime, ok
}

func (r *podRunner) key() string {
	return r.id
}

func (r *podRunner) logPath(container string) string {
	return filepath.Join(r.workDir, "logs", container+".log")
}

// snapshot returns the Pod with its current status.
func (r *podRunner) snapshot() *corev1.Pod {
	r.mu.Lock()
	defer r.mu.Unlock()
	pod := r.pod.DeepCopy()
	pod.Status = *r.status.DeepCopy()
	return pod
}

func (r *podRunner) setPod(pod *corev1.Pod) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pod = pod
}

// mutate changes the Pod status under the lock, then persists and publishes
// the result.
func (r *podRunner) mutate(change func()) {
	r.mu.Lock()
	change()
	r.refreshConditions()
	r.persist()
	pod := r.pod.DeepCopy()
	pod.Status = *r.status.DeepCopy()
	// Queued under the lock so two concurrent changes are published in the
	// order they were made.
	r.provider.publish(pod)
	r.mu.Unlock()
}

// containerStatus must be called with the lock held.
func (r *podRunner) containerStatus(name string, init bool) *corev1.ContainerStatus {
	statuses := r.status.ContainerStatuses
	if init {
		statuses = r.status.InitContainerStatuses
	}
	for index := range statuses {
		if statuses[index].Name == name {
			return &statuses[index]
		}
	}
	// The statuses are built from the same spec the supervisors iterate, so
	// a miss cannot happen; a scratch value keeps a bug from becoming a
	// nil dereference.
	started := false
	return &corev1.ContainerStatus{Name: name, Started: &started}
}

func (r *podRunner) setAllWaiting(reason, message string) {
	waiting := func(statuses []corev1.ContainerStatus) {
		for index := range statuses {
			if statuses[index].State.Terminated == nil && statuses[index].State.Running == nil {
				statuses[index].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: message}}
			}
		}
	}
	waiting(r.status.InitContainerStatuses)
	waiting(r.status.ContainerStatuses)
}

// refreshConditions must be called with the lock held.
func (r *podRunner) refreshConditions() {
	ready := len(r.status.ContainerStatuses) > 0
	for _, status := range r.status.ContainerStatuses {
		if !status.Ready {
			ready = false
		}
	}
	terminal := r.status.Phase == corev1.PodSucceeded || r.status.Phase == corev1.PodFailed
	if terminal {
		ready = false
	}
	initialized := r.initDone || len(r.pod.Spec.InitContainers) == 0
	r.setCondition(corev1.PodScheduled, true, "")
	r.setCondition(corev1.PodInitialized, initialized, "ContainersNotInitialized")
	notReady := "ContainersNotReady"
	if r.status.Phase == corev1.PodSucceeded {
		notReady = "PodCompleted"
	} else if r.status.Phase == corev1.PodFailed {
		notReady = "PodFailed"
	}
	r.setCondition(corev1.ContainersReady, ready, notReady)
	r.setCondition(corev1.PodReady, ready, notReady)
}

func (r *podRunner) setCondition(conditionType corev1.PodConditionType, value bool, falseReason string) {
	status := corev1.ConditionFalse
	reason := falseReason
	if value {
		status, reason = corev1.ConditionTrue, ""
	}
	for index := range r.status.Conditions {
		condition := &r.status.Conditions[index]
		if condition.Type != conditionType {
			continue
		}
		if condition.Status != status {
			condition.Status = status
			condition.LastTransitionTime = metav1.NewTime(r.provider.now())
		}
		condition.Reason = reason
		return
	}
	r.status.Conditions = append(r.status.Conditions, corev1.PodCondition{
		Type: conditionType, Status: status, Reason: reason, LastTransitionTime: metav1.NewTime(r.provider.now()),
	})
}

// persist must be called with the lock held.
func (r *podRunner) persist() {
	data, err := json.Marshal(podRecord{Pod: r.pod, Status: r.status, InitDone: r.initDone, Processes: r.processes, Links: r.volumes.linked()})
	if err == nil {
		temporary := r.record + ".tmp"
		if err = os.WriteFile(temporary, data, 0o600); err == nil {
			err = os.Rename(temporary, r.record)
		}
	}
	if err != nil {
		r.provider.logf("pod %s: persist state: %v", r.key(), err)
	}
}

func (r *podRunner) event(eventType, reason, message string) {
	if r.provider.config.Events != nil {
		r.provider.config.Events(r.snapshot(), eventType, reason, message)
	}
}

// eventOnce reports a condition that would otherwise repeat on every retry.
func (r *podRunner) eventOnce(eventType, reason, message string) {
	r.mu.Lock()
	seen := r.notes[reason+message]
	r.notes[reason+message] = true
	r.mu.Unlock()
	if !seen {
		r.event(eventType, reason, message)
	}
}

// backoff is the delay before restart number failures: none for the first,
// then doubling from base up to limit.
func backoff(failures int, base, limit time.Duration) time.Duration {
	if failures <= 1 {
		return 0
	}
	delay := base
	for step := 2; step < failures && delay < limit; step++ {
		delay *= 2
	}
	if delay > limit {
		delay = limit
	}
	return delay
}

// sleep waits for the duration and reports false if the context ended first.
func sleep(ctx context.Context, duration time.Duration) bool {
	if duration <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func rotateLog(path string) {
	_ = os.Rename(path, previousLog(path))
}

func previousLog(path string) string {
	return path[:len(path)-len(".log")] + ".previous.log"
}
