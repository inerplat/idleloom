package podnode

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/virtual-kubelet/virtual-kubelet/node/api"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/inerplat/idleloom/internal/procgroup"
)

type fakeObjects struct {
	mu         sync.Mutex
	configMaps map[string]*corev1.ConfigMap
	secrets    map[string]*corev1.Secret
}

func (f *fakeObjects) ConfigMap(_ context.Context, namespace, name string) (*corev1.ConfigMap, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if value, ok := f.configMaps[namespace+"/"+name]; ok {
		return value.DeepCopy(), nil
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, name)
}

func (f *fakeObjects) Secret(_ context.Context, namespace, name string) (*corev1.Secret, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if value, ok := f.secrets[namespace+"/"+name]; ok {
		return value.DeepCopy(), nil
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, name)
}

func (f *fakeObjects) setConfigMap(namespace, name string, data map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.configMaps[namespace+"/"+name] = &corev1.ConfigMap{Data: data}
}

type harness struct {
	t        *testing.T
	provider *Provider
	objects  *fakeObjects
	root     string

	mu     sync.Mutex
	events []string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, root: t.TempDir(), objects: &fakeObjects{configMaps: map[string]*corev1.ConfigMap{}, secrets: map[string]*corev1.Secret{}}}
	h.provider = h.newProvider()
	return h
}

func (h *harness) newProvider() *Provider {
	h.t.Helper()
	provider, err := NewProvider(Config{
		NodeName: "node-a", PodIP: "127.0.0.1", Root: h.root, Objects: h.objects,
		Events: func(_ *corev1.Pod, _, reason, message string) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.events = append(h.events, reason+": "+message)
		},
		Logf:        h.t.Logf,
		BackoffBase: 20 * time.Millisecond, BackoffMax: 40 * time.Millisecond,
		ProbeUnit: 20 * time.Millisecond, ConfigRetry: 20 * time.Millisecond,
		VolumeRefresh: 30 * time.Millisecond, AdoptInterval: 20 * time.Millisecond,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	provider.NotifyPods(h.t.Context(), func(*corev1.Pod) {})
	return provider
}

func (h *harness) create(pod *corev1.Pod) {
	h.t.Helper()
	if err := h.provider.CreatePod(context.Background(), pod); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() {
		if runner, err := h.provider.runner(pod.Namespace, pod.Name); err == nil {
			zero := time.Duration(0)
			h.provider.discard(runner, &zero)
		}
	})
}

func (h *harness) waitFor(pod *corev1.Pod, description string, condition func(*corev1.PodStatus) bool) *corev1.PodStatus {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var status *corev1.PodStatus
	for time.Now().Before(deadline) {
		var err error
		status, err = h.provider.GetPodStatus(context.Background(), pod.Namespace, pod.Name)
		if err == nil && condition(status) {
			return status
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %s; status: %+v\nevents: %v\nlogs: %s", description, status, h.eventList(), h.logs(pod))
	return nil
}

func (h *harness) eventList() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.events...)
}

func (h *harness) logs(pod *corev1.Pod) string {
	var output strings.Builder
	for _, container := range append(append([]corev1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...) {
		reader, err := h.provider.GetContainerLogs(context.Background(), pod.Namespace, pod.Name, container.Name, api.ContainerLogOpts{})
		if err != nil {
			continue
		}
		data, _ := io.ReadAll(reader)
		_ = reader.Close()
		fmt.Fprintf(&output, "[%s]\n%s", container.Name, data)
	}
	return output.String()
}

func (h *harness) log(pod *corev1.Pod, container string) string {
	h.t.Helper()
	reader, err := h.provider.GetContainerLogs(context.Background(), pod.Namespace, pod.Name, container, api.ContainerLogOpts{})
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	data, err := io.ReadAll(reader)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(data)
}

func phase(want corev1.PodPhase) func(*corev1.PodStatus) bool {
	return func(status *corev1.PodStatus) bool { return status.Phase == want }
}

func shell(name, script string) corev1.Container {
	return corev1.Container{Name: name, Image: ImageHost, Command: []string{"sh", "-c", script}}
}

var runtimeClass = RuntimeClassName

func testPod(name string, policy corev1.RestartPolicy, containers ...corev1.Container) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: types.UID("uid-" + name), Labels: map[string]string{"app": name}},
		Spec:       corev1.PodSpec{RestartPolicy: policy, Containers: containers, RuntimeClassName: &runtimeClass, HostNetwork: true},
	}
}

func TestPodRunsInitContainersThenCompletes(t *testing.T) {
	h := newHarness(t)
	pod := testPod("job", corev1.RestartPolicyNever, shell("main", `cat step; echo "home=$HOME"; pwd`))
	pod.Spec.InitContainers = []corev1.Container{shell("first", "printf one > step"), shell("second", "printf two >> step")}
	h.create(pod)
	status := h.waitFor(pod, "the pod to succeed", phase(corev1.PodSucceeded))

	workDir := filepath.Join(h.root, "pods", string(pod.UID))
	if got, want := h.log(pod, "main"), "onetwohome="+workDir+"/home\n"+workDir+"\n"; got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
	for _, init := range status.InitContainerStatuses {
		if init.State.Terminated == nil || init.State.Terminated.ExitCode != 0 {
			t.Fatalf("init container %s did not complete: %+v", init.Name, init.State)
		}
	}
	if terminated := status.ContainerStatuses[0].State.Terminated; terminated == nil || terminated.Reason != reasonCompleted {
		t.Fatalf("main container state = %+v", status.ContainerStatuses[0].State)
	}
	if status.PodIP != "127.0.0.1" || status.HostIP != "127.0.0.1" {
		t.Fatalf("pod addresses = %q / %q", status.PodIP, status.HostIP)
	}
}

func TestFailedInitContainerFailsPodWithRestartPolicyNever(t *testing.T) {
	h := newHarness(t)
	pod := testPod("init-fails", corev1.RestartPolicyNever, shell("main", "echo never"))
	pod.Spec.InitContainers = []corev1.Container{shell("init", "exit 3")}
	h.create(pod)
	status := h.waitFor(pod, "the pod to fail", phase(corev1.PodFailed))
	if code := status.InitContainerStatuses[0].State.Terminated.ExitCode; code != 3 {
		t.Fatalf("init exit code = %d", code)
	}
	if status.ContainerStatuses[0].State.Waiting == nil {
		t.Fatalf("main container must not have started: %+v", status.ContainerStatuses[0].State)
	}
}

func TestEnvironmentResolvesReferencesAndExpansion(t *testing.T) {
	h := newHarness(t)
	h.objects.setConfigMap("default", "settings", map[string]string{"MODE": "fast", "level": "3"})
	h.objects.secrets["default/credentials"] = &corev1.Secret{Data: map[string][]byte{"token": []byte("s3cret")}}
	container := shell("main", `echo "$GREETING|$MODE|$LEVEL|$TOKEN|$NAME|$NODE|$IDLELOOM_MEMORY_LIMIT_BYTES|$MISSING|$1" > out`)
	container.Args = []string{"sh", "$(POD_IP):$(PORT)", "$$(PORT)"}
	container.Command = append(container.Command, container.Args...)
	container.Args = nil
	container.Resources.Requests = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}
	container.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")}
	optional := true
	container.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "settings"}}}}
	container.Env = []corev1.EnvVar{
		{Name: "PORT", Value: "8000"},
		{Name: "GREETING", Value: "hello $(PORT) $(UNDEFINED)"},
		{Name: "LEVEL", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "settings"}, Key: "level"}}},
		{Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "credentials"}, Key: "token"}}},
		{Name: "NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
		{Name: "NODE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"}}},
		{Name: "MISSING", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "absent"}, Key: "k", Optional: &optional}}},
	}
	pod := testPod("env", corev1.RestartPolicyNever, container)
	h.create(pod)
	h.waitFor(pod, "the pod to succeed", phase(corev1.PodSucceeded))
	data, err := os.ReadFile(filepath.Join(h.root, "pods", string(pod.UID), "out"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), "hello 8000 $(UNDEFINED)|fast|3|s3cret|env|node-a|2147483648||127.0.0.1:8000\n"; got != want {
		t.Fatalf("environment = %q, want %q", got, want)
	}
}

func TestVolumesAreLinkedUnderTheWorkDirectoryAndRefreshed(t *testing.T) {
	h := newHarness(t)
	h.objects.setConfigMap("default", "app", map[string]string{"settings.json": "v1", "other": "x"})
	hostDirectory := t.TempDir()
	if err := os.WriteFile(filepath.Join(hostDirectory, "model"), []byte("weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	container := shell("main", `cat config/settings.json; cat models/model; echo scratch > data/file; cat /config/settings.json 2>/dev/null; while [ "$(cat config/settings.json)" != v2 ]; do sleep 0.02; done; echo refreshed`)
	container.VolumeMounts = []corev1.VolumeMount{
		{Name: "config", MountPath: "/config"}, {Name: "models", MountPath: "/models"}, {Name: "scratch", MountPath: "data"},
	}
	pod := testPod("volumes", corev1.RestartPolicyNever, container)
	pod.Spec.Volumes = []corev1.Volume{
		{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app"}}}},
		{Name: "models", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: hostDirectory}}},
		{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	h.create(pod)
	h.waitFor(pod, "the container to start", func(status *corev1.PodStatus) bool { return status.ContainerStatuses[0].State.Running != nil })
	h.objects.setConfigMap("default", "app", map[string]string{"settings.json": "v2"})
	h.waitFor(pod, "the pod to succeed", phase(corev1.PodSucceeded))
	if got, want := h.log(pod, "main"), "v1weightsrefreshed\n"; got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
	workDir := filepath.Join(h.root, "pods", string(pod.UID))
	if _, err := os.Stat(filepath.Join(workDir, "volumes", "scratch", "file")); err != nil {
		t.Fatalf("emptyDir content: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "volumes", "config", "other")); !os.IsNotExist(err) {
		t.Fatalf("a key removed from the ConfigMap must be removed from the volume: %v", err)
	}
	found := false
	for _, event := range h.eventList() {
		found = found || strings.HasPrefix(event, "MountPath: /config cannot be created")
	}
	if !found {
		t.Fatalf("expected an event explaining where /config is; events: %v", h.eventList())
	}
}

func TestMissingConfigMapHoldsThePodUntilItAppears(t *testing.T) {
	h := newHarness(t)
	container := shell("main", "cat config/key")
	container.VolumeMounts = []corev1.VolumeMount{{Name: "config", MountPath: "/config"}}
	pod := testPod("late-config", corev1.RestartPolicyNever, container)
	pod.Spec.Volumes = []corev1.Volume{{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "late"}}}}}
	h.create(pod)
	h.waitFor(pod, "the config error", func(status *corev1.PodStatus) bool {
		waiting := status.ContainerStatuses[0].State.Waiting
		return status.Phase == corev1.PodPending && waiting != nil && waiting.Reason == reasonConfigError
	})
	h.objects.setConfigMap("default", "late", map[string]string{"key": "arrived"})
	h.waitFor(pod, "the pod to succeed", phase(corev1.PodSucceeded))
	if got := h.log(pod, "main"); got != "arrived" {
		t.Fatalf("log = %q", got)
	}
}

func TestRestartPolicyAlwaysRestartsWithBackoff(t *testing.T) {
	h := newHarness(t)
	pod := testPod("crash", corev1.RestartPolicyAlways, shell("main", "echo run >> runs; exit 7"))
	h.create(pod)
	status := h.waitFor(pod, "three restarts", func(status *corev1.PodStatus) bool { return status.ContainerStatuses[0].RestartCount >= 3 })
	if status.Phase != corev1.PodRunning {
		t.Fatalf("phase = %s", status.Phase)
	}
	last := status.ContainerStatuses[0].LastTerminationState.Terminated
	if last == nil || last.ExitCode != 7 || last.Reason != reasonError {
		t.Fatalf("last termination = %+v", last)
	}
	h.waitFor(pod, "a back-off state", func(status *corev1.PodStatus) bool {
		waiting := status.ContainerStatuses[0].State.Waiting
		return waiting != nil && waiting.Reason == reasonCrashLoop
	})
}

func TestRestartPolicyOnFailureStopsAfterSuccess(t *testing.T) {
	h := newHarness(t)
	pod := testPod("retry", corev1.RestartPolicyOnFailure, shell("main", "if [ -f seen ]; then exit 0; fi; touch seen; exit 1"))
	h.create(pod)
	status := h.waitFor(pod, "the pod to succeed", phase(corev1.PodSucceeded))
	if count := status.ContainerStatuses[0].RestartCount; count != 1 {
		t.Fatalf("restart count = %d", count)
	}
	if got := h.log(pod, "main"); got != "" {
		t.Fatalf("log = %q", got)
	}
}

func TestMissingExecutableIsAStartError(t *testing.T) {
	h := newHarness(t)
	pod := testPod("no-binary", corev1.RestartPolicyNever, corev1.Container{Name: "main", Image: ImageHost, Command: []string{"definitely-not-installed"}})
	h.create(pod)
	status := h.waitFor(pod, "the pod to fail", phase(corev1.PodFailed))
	terminated := status.ContainerStatuses[0].State.Terminated
	if terminated.Reason != reasonStartError || !strings.Contains(terminated.Message, "is not installed on this host") {
		t.Fatalf("terminated = %+v", terminated)
	}
}

func TestProbesDriveReadinessAndRestart(t *testing.T) {
	h := newHarness(t)
	container := shell("main", "touch started; sleep 0.2; touch ready; sleep 1000")
	container.StartupProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"test", "-f", "started"}}}, PeriodSeconds: 1, FailureThreshold: 100}
	container.ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"test", "-f", "ready"}}}, PeriodSeconds: 1}
	container.LivenessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"sh", "-c", "test ! -f broken"}}}, PeriodSeconds: 1, FailureThreshold: 2}
	pod := testPod("probes", corev1.RestartPolicyAlways, container)
	h.create(pod)
	ready := func(status *corev1.PodStatus) bool {
		for _, condition := range status.Conditions {
			if condition.Type == corev1.PodReady {
				return condition.Status == corev1.ConditionTrue
			}
		}
		return false
	}
	h.waitFor(pod, "the pod to become ready", ready)
	workDir := filepath.Join(h.root, "pods", string(pod.UID))
	if err := os.Remove(filepath.Join(workDir, "ready")); err != nil {
		t.Fatal(err)
	}
	h.waitFor(pod, "the pod to become unready", func(status *corev1.PodStatus) bool { return !ready(status) })
	if err := os.WriteFile(filepath.Join(workDir, "broken"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	h.waitFor(pod, "a liveness restart", func(status *corev1.PodStatus) bool { return status.ContainerStatuses[0].RestartCount >= 1 })
}

func TestHTTPAndTCPProbes(t *testing.T) {
	container := corev1.Container{Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 1}}}
	if _, err := resolvePort(intstr.FromString("metrics"), &container); err == nil {
		t.Fatal("an unknown port name must fail")
	}
	if port, err := resolvePort(intstr.FromString("http"), &container); err != nil || port != 1 {
		t.Fatalf("named port = %d, %v", port, err)
	}
	err := runProbe(context.Background(), &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(1)}}}, probeTarget{container: &container, podIP: "127.0.0.1"})
	if err == nil {
		t.Fatal("a closed port must fail the TCP probe")
	}
}

func TestDeletePodStopsProcessesAndRemovesTheWorkDirectory(t *testing.T) {
	h := newHarness(t)
	var published []*corev1.Pod
	var mu sync.Mutex
	h.provider.NotifyPods(t.Context(), func(pod *corev1.Pod) {
		mu.Lock()
		defer mu.Unlock()
		published = append(published, pod)
	})
	pod := testPod("server", corev1.RestartPolicyAlways, shell("main", "sleep 1000 & wait"))
	h.create(pod)
	status := h.waitFor(pod, "the container to run", func(status *corev1.PodStatus) bool { return status.ContainerStatuses[0].State.Running != nil })
	var pid int
	if _, err := fmt.Sscanf(status.ContainerStatuses[0].ContainerID, "idleloom://%d", &pid); err != nil {
		t.Fatal(err)
	}
	grace := int64(5)
	deleted := pod.DeepCopy()
	deleted.DeletionGracePeriodSeconds = &grace
	if err := h.provider.DeletePod(context.Background(), deleted); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := h.provider.GetPod(context.Background(), pod.Namespace, pod.Name); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the pod was not removed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if gone, err := procgroup.Gone(pid); err != nil || !gone {
		t.Fatalf("process group %d still exists: %v", pid, err)
	}
	workDir := filepath.Join(h.root, "pods", string(pod.UID))
	for _, path := range []string{workDir, workDir + ".json"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s was not removed: %v", path, err)
		}
	}
	// Statuses are delivered on their own goroutine, so the terminal one may
	// arrive a moment after the Pod is gone.
	terminal := func() (corev1.PodStatus, bool) {
		mu.Lock()
		defer mu.Unlock()
		final := published[len(published)-1].Status
		return final, final.ContainerStatuses[0].State.Terminated != nil && (final.Phase == corev1.PodFailed || final.Phase == corev1.PodSucceeded)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		final, ok := terminal()
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the last published status must be terminal: %+v", final)
		}
	}
}

func TestUnsupportedPodsStayPendingWithTheReason(t *testing.T) {
	sidecar := corev1.ContainerRestartPolicyAlways
	cases := map[string]struct {
		change func(*corev1.Pod)
		want   string
	}{
		"image":            {func(pod *corev1.Pod) { pod.Spec.Containers[0].Image = "nginx:1.27" }, `the image must be "host"`},
		"command":          {func(pod *corev1.Pod) { pod.Spec.Containers[0].Command = nil }, "the command is required"},
		"host network":     {func(pod *corev1.Pod) { pod.Spec.HostNetwork = false }, "must set hostNetwork: true"},
		"no runtime class": {func(pod *corev1.Pod) { pod.Spec.RuntimeClassName = nil }, "does not set runtimeClassName: idleloom-native"},
		"other runtime class": {func(pod *corev1.Pod) {
			other := "gvisor"
			pod.Spec.RuntimeClassName = &other
		}, "does not set runtimeClassName: idleloom-native"},
		"pvc": {func(pod *corev1.Pod) {
			pod.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}}}
		}, "persistentVolumeClaim"},
		"sidecar": {func(pod *corev1.Pod) {
			pod.Spec.InitContainers = []corev1.Container{{Name: "side", Image: ImageHost, Command: []string{"true"}, RestartPolicy: &sidecar}}
		}, "sidecar"},
		"grpc probe": {func(pod *corev1.Pod) {
			pod.Spec.Containers[0].LivenessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{GRPC: &corev1.GRPCAction{Port: 1}}}
		}, "must use httpGet, tcpSocket, or exec"},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			pod := testPod("unsupported", corev1.RestartPolicyAlways, shell("main", "echo should-not-run > ran"))
			test.change(pod)
			h.create(pod)
			status := h.waitFor(pod, "the unsupported reason", func(status *corev1.PodStatus) bool { return status.Reason == reasonUnsupported })
			if status.Phase != corev1.PodPending || !strings.Contains(status.Message, test.want) {
				t.Fatalf("status = %s %q, want Pending mentioning %q", status.Phase, status.Message, test.want)
			}
			if _, err := os.Stat(filepath.Join(h.root, "pods", string(pod.UID), "ran")); !os.IsNotExist(err) {
				t.Fatalf("an unsupported pod must not run anything: %v", err)
			}
		})
	}
}

func TestRecoverAdoptsRunningProcessesWithoutRestartingThem(t *testing.T) {
	h := newHarness(t)
	pod := testPod("survivor", corev1.RestartPolicyAlways, shell("main", "echo $$ > pid; sleep 1000 & wait"))
	done := testPod("finished", corev1.RestartPolicyNever, shell("main", "echo done"))
	h.create(pod)
	h.create(done)
	before := h.waitFor(pod, "the container to run", func(status *corev1.PodStatus) bool { return status.ContainerStatuses[0].State.Running != nil })
	h.waitFor(done, "the finished pod", phase(corev1.PodSucceeded))

	// A second provider over the same root stands in for a restarted agent.
	restarted := h.newProvider()
	if err := restarted.Recover(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if runner, err := restarted.runner(pod.Namespace, pod.Name); err == nil {
			zero := time.Duration(0)
			restarted.discard(runner, &zero)
		}
	})
	h.provider = restarted
	after := h.waitFor(pod, "the adopted container to be ready", func(status *corev1.PodStatus) bool { return status.ContainerStatuses[0].Ready })
	if after.ContainerStatuses[0].ContainerID != before.ContainerStatuses[0].ContainerID || after.ContainerStatuses[0].RestartCount != 0 {
		t.Fatalf("the container was restarted: before %s, after %s (restarts %d)", before.ContainerStatuses[0].ContainerID, after.ContainerStatuses[0].ContainerID, after.ContainerStatuses[0].RestartCount)
	}
	if status, err := restarted.GetPodStatus(context.Background(), done.Namespace, done.Name); err != nil || status.Phase != corev1.PodSucceeded {
		t.Fatalf("the finished pod was not recovered as finished: %+v, %v", status, err)
	}
	var output bytes.Buffer
	if err := restarted.RunInContainer(context.Background(), pod.Namespace, pod.Name, "main", []string{"sh", "-c", "echo $POD_WORKDIR"}, &fakeAttach{stdout: &output}); err != nil {
		t.Fatal(err)
	}
	if got, want := output.String(), filepath.Join(h.root, "pods", string(pod.UID))+"\n"; got != want {
		t.Fatalf("exec in adopted container = %q, want %q", got, want)
	}
}

func TestRecoverRestartsAContainerThatDiedWhileTheAgentWasDown(t *testing.T) {
	h := newHarness(t)
	pod := testPod("lost", corev1.RestartPolicyAlways, shell("main", "echo run >> runs; sleep 1000 & wait"))
	h.create(pod)
	status := h.waitFor(pod, "the container to run", func(status *corev1.PodStatus) bool { return status.ContainerStatuses[0].State.Running != nil })
	var pid int
	if _, err := fmt.Sscanf(status.ContainerStatuses[0].ContainerID, "idleloom://%d", &pid); err != nil {
		t.Fatal(err)
	}
	// Freeze the first provider's view by replacing the record it wrote
	// with one naming a process that no longer exists.
	record := filepath.Join(h.root, "pods", string(pod.UID)+".json")
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte(fmt.Sprintf(`"pid":%d`, pid)), []byte(`"pid":1`), 1)
	fresh := &harness{t: t, root: t.TempDir(), objects: h.objects}
	if err := os.MkdirAll(filepath.Join(fresh.root, "pods"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fresh.root, "pods", string(pod.UID)+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	fresh.provider = fresh.newProvider()
	if err := fresh.provider.Recover(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if runner, err := fresh.provider.runner(pod.Namespace, pod.Name); err == nil {
			zero := time.Duration(0)
			fresh.provider.discard(runner, &zero)
		}
	})
	recovered := fresh.waitFor(pod, "the container to be restarted", func(status *corev1.PodStatus) bool {
		return status.ContainerStatuses[0].RestartCount == 1 && status.ContainerStatuses[0].State.Running != nil
	})
	if last := recovered.ContainerStatuses[0].LastTerminationState.Terminated; last == nil || last.Reason != reasonStatusUnknown {
		t.Fatalf("last termination = %+v", last)
	}
}

func TestStopAllKillsRecordedProcesses(t *testing.T) {
	h := newHarness(t)
	pod := testPod("orphan", corev1.RestartPolicyAlways, shell("main", "sleep 1000 & wait"))
	h.create(pod)
	status := h.waitFor(pod, "the container to run", func(status *corev1.PodStatus) bool { return status.ContainerStatuses[0].State.Running != nil })
	var pid int
	if _, err := fmt.Sscanf(status.ContainerStatuses[0].ContainerID, "idleloom://%d", &pid); err != nil {
		t.Fatal(err)
	}
	// Copy the record aside: StopAll runs when no agent is left, so it must
	// work from the record alone.
	data, err := os.ReadFile(filepath.Join(h.root, "pods", string(pod.UID)+".json"))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "pods"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pods", "record.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := StopAll(root); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if gone, err := procgroup.Gone(pid); err == nil && gone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("process group %d survived StopAll", pid)
		}
	}
	if err := StopAll(filepath.Join(root, "missing")); err != nil {
		t.Fatalf("a root with no pods is not an error: %v", err)
	}
}

type fakeAttach struct {
	stdin  io.Reader
	stdout *bytes.Buffer
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func (a *fakeAttach) Stdin() io.Reader            { return a.stdin }
func (a *fakeAttach) Stdout() io.WriteCloser      { return nopWriteCloser{a.stdout} }
func (a *fakeAttach) Stderr() io.WriteCloser      { return nopWriteCloser{a.stdout} }
func (a *fakeAttach) TTY() bool                   { return false }
func (a *fakeAttach) Resize() <-chan api.TermSize { return nil }

func TestExecRunsInTheContainerEnvironmentAndReportsExitCodes(t *testing.T) {
	h := newHarness(t)
	container := shell("main", "sleep 1000")
	container.Env = []corev1.EnvVar{{Name: "COLOR", Value: "teal"}}
	pod := testPod("exec", corev1.RestartPolicyAlways, container)
	h.create(pod)
	h.waitFor(pod, "the container to run", func(status *corev1.PodStatus) bool { return status.ContainerStatuses[0].State.Running != nil })
	var output bytes.Buffer
	if err := h.provider.RunInContainer(context.Background(), "default", "exec", "main", []string{"sh", "-c", "read line; echo $COLOR $line"}, &fakeAttach{stdin: strings.NewReader("input\n"), stdout: &output}); err != nil {
		t.Fatal(err)
	}
	if got := output.String(); got != "teal input\n" {
		t.Fatalf("exec output = %q", got)
	}
	err := h.provider.RunInContainer(context.Background(), "default", "exec", "main", []string{"sh", "-c", "exit 4"}, &fakeAttach{stdout: &output})
	exit, ok := err.(interface{ ExitStatus() int })
	if !ok || exit.ExitStatus() != 4 {
		t.Fatalf("exec error = %v", err)
	}
}

func TestLogsSupportTailPreviousAndFollow(t *testing.T) {
	h := newHarness(t)
	pod := testPod("logs", corev1.RestartPolicyOnFailure, shell("main", `if [ -f again ]; then echo second; while [ ! -f stop ]; do sleep 0.02; done; echo last; exit 0; fi; touch again; printf 'a\nb\nc\n'; exit 1`))
	h.create(pod)
	h.waitFor(pod, "the restarted container", func(status *corev1.PodStatus) bool {
		return status.ContainerStatuses[0].RestartCount == 1 && status.ContainerStatuses[0].State.Running != nil
	})
	read := func(options api.ContainerLogOpts) string {
		t.Helper()
		reader, err := h.provider.GetContainerLogs(context.Background(), "default", "logs", "main", options)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reader.Close() }()
		data, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if got := read(api.ContainerLogOpts{Previous: true}); got != "a\nb\nc\n" {
		t.Fatalf("previous log = %q", got)
	}
	if got := read(api.ContainerLogOpts{Previous: true, Tail: 2}); got != "b\nc\n" {
		t.Fatalf("tailed log = %q", got)
	}
	if got := read(api.ContainerLogOpts{Previous: true, LimitBytes: 3}); got != "a\nb" {
		t.Fatalf("limited log = %q", got)
	}
	followed := make(chan string, 1)
	go func() { followed <- read(api.ContainerLogOpts{Follow: true}) }()
	time.Sleep(50 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(h.root, "pods", string(pod.UID), "stop"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-followed:
		if got != "second\nlast\n" {
			t.Fatalf("followed log = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("following a finished container's log must end")
	}
}

func TestExpand(t *testing.T) {
	lookup := func(name string) (string, bool) {
		value, ok := map[string]string{"A": "1", "B": ""}[name]
		return value, ok
	}
	for input, want := range map[string]string{
		"plain": "plain", "$(A)": "1", "x$(A)y$(B)z": "x1yz", "$(MISSING)": "$(MISSING)",
		"$$(A)": "$(A)", "$A": "$A", "$(A": "$(A", "cost: $$5": "cost: $5", "$": "$",
	} {
		if got := expand(input, lookup); got != want {
			t.Errorf("expand(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestBackoff(t *testing.T) {
	for failures, want := range map[int]time.Duration{1: 0, 2: 10 * time.Second, 3: 20 * time.Second, 4: 40 * time.Second, 12: 5 * time.Minute} {
		if got := backoff(failures, 10*time.Second, 5*time.Minute); got != want {
			t.Errorf("backoff(%d) = %s, want %s", failures, got, want)
		}
	}
}
