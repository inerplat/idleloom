package podnode

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestRunRegistersTheNodeAndRunsItsPods(t *testing.T) {
	pod := testPod("hello", corev1.RestartPolicyNever, shell("main", `echo "$GREETING" > out`))
	pod.Spec.NodeName = "idleloom-test"
	pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "GREETING", ValueFrom: &corev1.EnvVarSource{
		ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "greeting"}, Key: "text"},
	}}}
	client := fake.NewClientset(pod, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "greeting"}, Data: map[string]string{"text": "hi"},
	})
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() {
		finished <- Run(ctx, Options{
			Client: client, Root: t.TempDir(), Logf: t.Logf,
			Node: NodeConfig{Name: "idleloom-test", Address: "127.0.0.1", KubeletPort: DefaultKubeletPort, ReservedMemory: resource.MustParse("64Mi"), MaxPods: 16, Version: "test"},
		})
	}()
	defer func() {
		cancel()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("Run did not return after its context ended")
		}
	}()

	deadline := time.Now().Add(20 * time.Second)
	for {
		current, err := client.CoreV1().Pods("default").Get(ctx, "hello", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if current.Status.Phase == corev1.PodSucceeded {
			if current.Status.PodIP != "127.0.0.1" {
				t.Fatalf("pod IP = %q", current.Status.PodIP)
			}
			break
		}
		select {
		case err := <-finished:
			t.Fatalf("Run returned early: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pod did not succeed through the API: %+v", current.Status)
		}
		time.Sleep(20 * time.Millisecond)
	}

	registered, err := client.CoreV1().Nodes().Get(ctx, "idleloom-test", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if registered.Labels[LabelRuntime] != LabelRuntimeValue || len(registered.Spec.Taints) != 1 || registered.Spec.Taints[0].Key != TaintNative {
		t.Fatalf("node labels %v taints %v", registered.Labels, registered.Spec.Taints)
	}
	if port := registered.Status.DaemonEndpoints.KubeletEndpoint.Port; port != DefaultKubeletPort {
		t.Fatalf("kubelet port = %d", port)
	}
	allocatable := registered.Status.Allocatable[corev1.ResourceMemory]
	capacity := registered.Status.Capacity[corev1.ResourceMemory]
	if capacity.Value()-allocatable.Value() != 64<<20 {
		t.Fatalf("allocatable %s must be capacity %s less the reserve", allocatable.String(), capacity.String())
	}
	if _, err := client.CoordinationV1().Leases(corev1.NamespaceNodeLease).Get(ctx, "idleloom-test", metav1.GetOptions{}); err != nil {
		t.Fatalf("node lease: %v", err)
	}
}

func TestBuildNodeRejectsAReserveLargerThanTheHost(t *testing.T) {
	_, err := BuildNode(NodeConfig{Name: "n", Address: "10.0.0.1", ReservedMemory: resource.MustParse("8Gi")}, HostInfo{MemoryBytes: 4 << 30, CPUs: 4})
	if err == nil {
		t.Fatal("a reserve that leaves no memory must be rejected")
	}
}

func TestNodeStatusReportsMemoryPressureChanges(t *testing.T) {
	node, err := BuildNode(NodeConfig{Name: "n", Address: "10.0.0.1", MaxPods: 16}, HostInfo{MemoryBytes: 16 << 30, CPUs: 8, GPU: true, OS: "darwin", Arch: "arm64"})
	if err != nil {
		t.Fatal(err)
	}
	if gpu := node.Status.Allocatable[ResourceGPU]; gpu.Value() != 1 {
		t.Fatalf("gpu = %s", gpu.String())
	}
	pressured := false
	status := NewNodeStatus(node, func(context.Context) (bool, error) { return pressured, nil }, time.Hour, nil)
	if changed := status.refresh(context.Background()); changed != nil {
		t.Fatal("an unchanged condition must not be published")
	}
	pressured = true
	changed := status.refresh(context.Background())
	if changed == nil {
		t.Fatal("memory pressure must be published")
	}
	for _, condition := range changed.Status.Conditions {
		if condition.Type == corev1.NodeMemoryPressure && condition.Status != corev1.ConditionTrue {
			t.Fatalf("condition = %+v", condition)
		}
	}
}
