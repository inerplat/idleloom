package podnode

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Labels, taint and resources that identify a Native node to workloads.
const (
	// LabelRuntime selects Native nodes: nodeSelector idleloom.io/runtime=native.
	LabelRuntime      = "idleloom.io/runtime"
	LabelRuntimeValue = "native"
	// TaintNative keeps Pods that did not ask for a Native node off it. A
	// Pod that expects a container would not run here.
	TaintNative = "idleloom.io/native"
	// RuntimeClassName is what a Pod sets to run on a Native node. The
	// RuntimeClass of that name carries the node selector and toleration,
	// so the API server places the Pod; a Pod without it that lands here
	// anyway, such as a DaemonSet's, was not written for this node.
	RuntimeClassName = "idleloom-native"
	// ResourceGPU advertises the host's Metal GPU. Pods share it, so it is
	// informational: a node has one, and a Pod may request it to say so.
	ResourceGPU = corev1.ResourceName("apple.com/gpu")
)

// KubeletVersion is the kubelet API level the node reports. Tools that read
// a Node's version expect a Kubernetes version there, so it names the API the
// node speaks; the agent's own version is in the container runtime field.
const KubeletVersion = "v1.35.4-idleloom"

// NodeConfig describes how a host presents itself as a Kubernetes Node.
type NodeConfig struct {
	Name string
	// Address is the host's address on the cluster network. It is both the
	// Node's InternalIP and the IP of every Pod on it.
	Address string
	// KubeletPort is where the node serves logs, exec and port-forward.
	KubeletPort int32
	// ReservedMemory is held back for the operating system and whatever
	// else the host's owner runs.
	ReservedMemory resource.Quantity
	MaxPods        int64
	Version        string
}

// HostInfo is what the node reports about the machine.
type HostInfo struct {
	MemoryBytes int64
	CPUs        int64
	GPU         bool
	OS          string
	Arch        string
	OSImage     string
	Kernel      string
}

// DetectHost measures the machine the agent is running on.
func DetectHost(ctx context.Context) (HostInfo, error) {
	info := HostInfo{OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: int64(runtime.NumCPU())}
	switch runtime.GOOS {
	case "darwin":
		memory, err := sysctlInt(ctx, "hw.memsize")
		if err != nil {
			return HostInfo{}, err
		}
		info.MemoryBytes = memory
		// Efficiency cores are a poor place for a workload sized by core
		// count, so only the performance cores are offered.
		if cores, err := sysctlInt(ctx, "hw.perflevel0.physicalcpu"); err == nil && cores > 0 {
			info.CPUs = cores
		}
		info.GPU = runtime.GOARCH == "arm64"
		if version, err := exec.CommandContext(ctx, "sw_vers", "-productVersion").Output(); err == nil {
			info.OSImage = "macOS " + strings.TrimSpace(string(version))
		}
		if kernel, err := exec.CommandContext(ctx, "uname", "-r").Output(); err == nil {
			info.Kernel = strings.TrimSpace(string(kernel))
		}
	case "linux":
		data, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			return HostInfo{}, err
		}
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == "MemTotal:" {
				kilobytes, err := strconv.ParseInt(fields[1], 10, 64)
				if err != nil {
					return HostInfo{}, err
				}
				info.MemoryBytes = kilobytes << 10
			}
		}
		if kernel, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
			info.Kernel = strings.TrimSpace(string(kernel))
		}
		info.OSImage = "Linux"
	default:
		return HostInfo{}, fmt.Errorf("a Native node is not supported on %s", runtime.GOOS)
	}
	if info.MemoryBytes <= 0 {
		return HostInfo{}, fmt.Errorf("could not determine the host's memory")
	}
	return info, nil
}

func sysctlInt(ctx context.Context, name string) (int64, error) {
	output, err := exec.CommandContext(ctx, "sysctl", "-n", name).Output()
	if err != nil {
		return 0, fmt.Errorf("read sysctl %s: %w", name, err)
	}
	return strconv.ParseInt(strings.TrimSpace(string(output)), 10, 64)
}

// MemoryPressure reports whether the host is short of memory. On macOS that
// is the kernel's own pressure level, which accounts for compression and
// swap in a way free-page arithmetic does not.
func MemoryPressure(ctx context.Context) (bool, error) {
	if runtime.GOOS != "darwin" {
		return false, nil
	}
	level, err := sysctlInt(ctx, "kern.memorystatus_vm_pressure_level")
	if err != nil {
		return false, err
	}
	// 1 is normal, 2 is warning, 4 is critical.
	return level >= 2, nil
}

// BuildNode returns the Node object the host registers as.
func BuildNode(config NodeConfig, host HostInfo) (*corev1.Node, error) {
	if config.Name == "" || config.Address == "" {
		return nil, fmt.Errorf("the node name and address are required")
	}
	memory := host.MemoryBytes - config.ReservedMemory.Value()
	if memory <= 0 {
		return nil, fmt.Errorf("reserved memory %s leaves nothing of the host's %s for pods", config.ReservedMemory.String(), resource.NewQuantity(host.MemoryBytes, resource.BinarySI))
	}
	capacity := corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewQuantity(host.CPUs, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(host.MemoryBytes, resource.BinarySI),
		corev1.ResourcePods:   *resource.NewQuantity(config.MaxPods, resource.DecimalSI),
	}
	allocatable := capacity.DeepCopy()
	allocatable[corev1.ResourceMemory] = *resource.NewQuantity(memory, resource.BinarySI)
	if host.GPU {
		capacity[ResourceGPU] = resource.MustParse("1")
		allocatable[ResourceGPU] = resource.MustParse("1")
	}
	now := metav1.Now()
	condition := func(conditionType corev1.NodeConditionType, status corev1.ConditionStatus, reason, message string) corev1.NodeCondition {
		return corev1.NodeCondition{Type: conditionType, Status: status, Reason: reason, Message: message, LastHeartbeatTime: now, LastTransitionTime: now}
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: config.Name,
			// A node may only give itself the well-known kubernetes.io
			// labels below; NodeRestriction rejects any other label in
			// that domain, so nothing else from it belongs here.
			Labels: map[string]string{
				LabelRuntime:           LabelRuntimeValue,
				corev1.LabelOSStable:   host.OS,
				corev1.LabelArchStable: host.Arch,
				corev1.LabelHostname:   config.Name,
			},
		},
		Spec: corev1.NodeSpec{
			Taints: []corev1.Taint{{Key: TaintNative, Value: "true", Effect: corev1.TaintEffectNoSchedule}},
		},
		Status: corev1.NodeStatus{
			Phase:       corev1.NodeRunning,
			Capacity:    capacity,
			Allocatable: allocatable,
			Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: config.Address},
				{Type: corev1.NodeHostName, Address: config.Name},
			},
			DaemonEndpoints: corev1.NodeDaemonEndpoints{KubeletEndpoint: corev1.DaemonEndpoint{Port: config.KubeletPort}},
			NodeInfo: corev1.NodeSystemInfo{
				OperatingSystem: host.OS, Architecture: host.Arch, OSImage: host.OSImage, KernelVersion: host.Kernel,
				KubeletVersion: KubeletVersion, ContainerRuntimeVersion: "idleloom-native://" + config.Version,
			},
			Conditions: []corev1.NodeCondition{
				condition(corev1.NodeReady, corev1.ConditionTrue, "NativeNodeReady", "the Native node agent is running"),
				condition(corev1.NodeMemoryPressure, corev1.ConditionFalse, "HostHasSufficientMemory", "the host reports normal memory pressure"),
				condition(corev1.NodeDiskPressure, corev1.ConditionFalse, "HostHasNoDiskPressure", ""),
				condition(corev1.NodePIDPressure, corev1.ConditionFalse, "HostHasSufficientPID", ""),
				condition(corev1.NodeNetworkUnavailable, corev1.ConditionFalse, "ClusterLinkReady", ""),
			},
		},
	}, nil
}

// NodeStatus keeps the Node's conditions current. Memory pressure is the one
// that changes: when the host runs short, the condition turns true and the
// scheduler stops placing Pods here until it clears.
type NodeStatus struct {
	node     *corev1.Node
	pressure func(context.Context) (bool, error)
	interval time.Duration
	logf     func(string, ...any)

	mu sync.Mutex
}

// NewNodeStatus watches memory pressure for the given Node.
func NewNodeStatus(node *corev1.Node, pressure func(context.Context) (bool, error), interval time.Duration, logf func(string, ...any)) *NodeStatus {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &NodeStatus{node: node.DeepCopy(), pressure: pressure, interval: interval, logf: logf}
}

// Ping reports that the agent is alive; it is what keeps the Node Ready.
func (s *NodeStatus) Ping(ctx context.Context) error {
	return ctx.Err()
}

// NotifyNodeStatus starts publishing Node status changes.
func (s *NodeStatus) NotifyNodeStatus(ctx context.Context, notify func(*corev1.Node)) {
	go func() {
		for {
			if node := s.refresh(ctx); node != nil {
				notify(node)
			}
			if !sleep(ctx, s.interval) {
				return
			}
		}
	}()
}

// refresh measures the host and returns the Node when a condition changed.
func (s *NodeStatus) refresh(ctx context.Context) *corev1.Node {
	pressured, err := s.pressure(ctx)
	if err != nil {
		s.logf("read memory pressure: %v", err)
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	status, reason, message := corev1.ConditionFalse, "HostHasSufficientMemory", "the host reports normal memory pressure"
	if pressured {
		status, reason, message = corev1.ConditionTrue, "HostHasMemoryPressure", "the host reports memory pressure; no new pods are placed until it clears"
	}
	for index := range s.node.Status.Conditions {
		condition := &s.node.Status.Conditions[index]
		if condition.Type != corev1.NodeMemoryPressure || condition.Status == status {
			continue
		}
		now := metav1.Now()
		condition.Status, condition.Reason, condition.Message = status, reason, message
		condition.LastTransitionTime, condition.LastHeartbeatTime = now, now
		return s.node.DeepCopy()
	}
	return nil
}
