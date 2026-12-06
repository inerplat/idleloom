package main

import (
	"context"
	"strings"
	"testing"

	"github.com/inerplat/idleloom/internal/native/podnode"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestPodNodePodActiveCountsOnlyPodsTheOperatorMustMove(t *testing.T) {
	running := corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}
	now := metav1.Now()
	cases := map[string]struct {
		pod  corev1.Pod
		want bool
	}{
		"running":       {corev1.Pod{Status: running}, true},
		"crash looping": {corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{RestartCount: 2}}}}, true},
		"initializing":  {corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending, InitContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}, true},
		"daemon set":    {corev1.Pod{ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{Kind: "DaemonSet"}}}, Status: running}, false},
		"never started": {corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}}}}}}, false},
		"finished":      {corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodSucceeded}}, false},
		"terminating":   {corev1.Pod{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now}, Status: running}, false},
	}
	for name, test := range cases {
		if got := podNodePodActive(&test.pod); got != test.want {
			t.Errorf("%s: active = %t, want %t", name, got, test.want)
		}
	}
}

func TestEnsurePodNodeDrainedNamesThePodsStillRunning(t *testing.T) {
	// The fake client does not apply field selectors, so every Pod here is
	// on the node being deleted.
	client := fake.NewClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "server"}, Spec: corev1.PodSpec{NodeName: "idleloom-mac-one"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}},
	})
	err := ensurePodNodeDrained(context.Background(), client, "mac-one")
	if err == nil || !strings.Contains(err.Error(), "apps/server") || !strings.Contains(err.Error(), "kubectl drain idleloom-mac-one") {
		t.Fatalf("error = %v", err)
	}
	if err := client.CoreV1().Pods("apps").Delete(context.Background(), "server", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ensurePodNodeDrained(context.Background(), client, "mac-one"); err != nil {
		t.Fatalf("a drained node must be deletable: %v", err)
	}
}

func TestDeletePodNodeLeavesAForeignNodeOfTheSameName(t *testing.T) {
	foreign := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "idleloom-mac-one"}}
	native := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "idleloom-mac-two", Labels: map[string]string{podnode.LabelRuntime: podnode.LabelRuntimeValue}}}
	client := fake.NewClientset(foreign, native)
	for _, hostID := range []string{"mac-one", "mac-two", "never-registered"} {
		if err := deletePodNode(context.Background(), client, hostID); err != nil {
			t.Fatalf("%s: %v", hostID, err)
		}
	}
	if _, err := client.CoreV1().Nodes().Get(context.Background(), "idleloom-mac-one", metav1.GetOptions{}); err != nil {
		t.Fatalf("a node that is not a Native node must be left alone: %v", err)
	}
	if _, err := client.CoreV1().Nodes().Get(context.Background(), "idleloom-mac-two", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the Native node must be deleted: %v", err)
	}
}

func TestJoinRejectsPodNodeWithoutTheMeshLink(t *testing.T) {
	err := runJoin(context.Background(), []string{"mac-one", "--pod-node", "--link", "api-only", "--state-dir", t.TempDir()})
	if err == nil || !isUsageError(err) || !strings.Contains(err.Error(), "--pod-node requires --link wirekube") {
		t.Fatalf("error = %v", err)
	}
}

func TestNodeServiceRequiresItsIdentity(t *testing.T) {
	for _, args := range [][]string{{}, {"--host-id", "mac-one"}} {
		if err := runNode(context.Background(), append(args, "--state-dir", t.TempDir())); err == nil {
			t.Fatalf("runNode(%v) must fail without a host ID and kubeconfig", args)
		}
	}
}
