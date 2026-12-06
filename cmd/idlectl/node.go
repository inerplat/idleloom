package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/inerplat/idleloom/internal/native/devruntime"
	"github.com/inerplat/idleloom/internal/native/enroll"
	"github.com/inerplat/idleloom/internal/native/kubeletbridge"
	"github.com/inerplat/idleloom/internal/native/podnode"
	nativewirekube "github.com/inerplat/idleloom/internal/native/wirekube"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// runNode is the launchd service that makes a joined Mac a schedulable Node
// and runs the Pods bound to it as host processes.
func runNode(ctx context.Context, args []string) error {
	flags, kubeconfig, kubeContext := clusterFlags("node")
	hostID := flags.String("host-id", "", "enrolled host ID")
	root := flags.String("root", filepath.Join(devruntime.DefaultRoot(), "node"), "pod work directories")
	cacheDirectory := flags.String("cache-dir", filepath.Join(devruntime.DefaultRoot(), "cache"), "node-wide cache handed to pods as IDLELOOM_CACHE")
	stateDirectory := flags.String("state-dir", mustStateDirectory(), "private agent state")
	address := flags.String("address", "", "node and pod address; defaults to the host's WireKube mesh address")
	kubeletListen := flags.String("kubelet-listen", "0.0.0.0:"+strconv.Itoa(podnode.DefaultKubeletPort), "kubelet API endpoint for logs, exec, and port-forward")
	reservedMemory := flags.String("reserved-memory", "8Gi", "memory held back from pods for macOS and the host's own use")
	maxPods := flags.Int64("max-pods", 16, "pods the node accepts at once")
	kubeletClientCNs := flags.String("kubelet-client-cn", "kube-apiserver-kubelet-client", "comma-separated kubelet client certificate common names")
	kubeletClientOrganizations := flags.String("kubelet-client-organization", "system:masters", "comma-separated kubelet client certificate organizations")
	if err := flags.Parse(args); err != nil {
		return err
	}
	logf := func(format string, values ...any) { _, _ = fmt.Fprintf(os.Stderr, "node: "+format+"\n", values...) }
	if *hostID == "" {
		return fmt.Errorf("--host-id is required")
	}
	if *kubeconfig == "" {
		return fmt.Errorf("--kubeconfig is required; use the node kubeconfig created by join --pod-node")
	}
	reserved, err := resource.ParseQuantity(*reservedMemory)
	if err != nil || reserved.Sign() < 0 {
		return fmt.Errorf("--reserved-memory %q is not a valid quantity", *reservedMemory)
	}
	if *maxPods <= 0 {
		return fmt.Errorf("--max-pods must be positive")
	}
	_, port, err := net.SplitHostPort(*kubeletListen)
	if err != nil {
		return fmt.Errorf("--kubelet-listen: %w", err)
	}
	kubeletPort, err := strconv.ParseInt(port, 10, 32)
	if err != nil || kubeletPort <= 0 {
		return fmt.Errorf("--kubelet-listen must name a port")
	}
	if *address == "" {
		state, err := nativewirekube.ReadState(*stateDirectory)
		if err != nil {
			return fmt.Errorf("read WireKube connected leaf (a pod node needs the cluster link; pass --address to override): %w", err)
		}
		if *address, err = assignedMeshIPv4(state.AssignedMeshIP); err != nil {
			return err
		}
	}
	if net.ParseIP(*address) == nil {
		return fmt.Errorf("--address %q is not an IP address", *address)
	}
	config, err := loadConfig(*kubeconfig, *kubeContext)
	if err != nil {
		return err
	}
	config.UserAgent = "idleloom-node"
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}
	if err := verifyIdentity(ctx, clientset, enroll.NodeUser(*hostID)); err != nil {
		return err
	}
	options := podnode.Options{
		Client: clientset, Root: *root, CacheDir: *cacheDirectory, Logf: logf,
		Node: podnode.NodeConfig{
			Name: enroll.NodeName(*hostID), Address: *address, KubeletPort: int32(kubeletPort),
			ReservedMemory: reserved, MaxPods: *maxPods, Version: version,
		},
	}
	// The kubelet API needs the Kubernetes-signed serving identity and the
	// client CA that join stores. Without them the node still runs Pods;
	// only kubectl logs, exec and port-forward are unavailable.
	identity := kubeletbridge.IdentityPaths(*stateDirectory)
	clientCA, caErr := os.ReadFile(kubeletbridge.ClientCAPath(*stateDirectory))
	_, certificateErr := os.Stat(identity.CertificateFile)
	if caErr == nil && certificateErr == nil {
		options.Kubelet = &podnode.KubeletOptions{
			ListenAddress: *kubeletListen, Identity: identity, ClientCA: clientCA,
			AllowedClientCommonNames: splitNonEmpty(*kubeletClientCNs), AllowedClientOrganizations: splitNonEmpty(*kubeletClientOrganizations),
		}
	} else {
		logf("no kubelet serving identity in %s; kubectl logs, exec, and port-forward are unavailable", *stateDirectory)
	}
	return podnode.Run(ctx, options)
}

// ensurePodNodeDrained refuses to take a host out of the cluster while Pods
// it is really running are still bound to its Node. Deleting the host stops
// them, and that should be the operator's decision, made with kubectl drain,
// rather than a side effect.
func ensurePodNodeDrained(ctx context.Context, client kubernetes.Interface, hostID string) error {
	nodeName := enroll.NodeName(hostID)
	pods, err := client.CoreV1().Pods(corev1.NamespaceAll).List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + nodeName})
	if err != nil {
		return fmt.Errorf("list pods on node %s: %w", nodeName, err)
	}
	var active []string
	for _, pod := range pods.Items {
		if !podNodePodActive(&pod) {
			continue
		}
		active = append(active, pod.Namespace+"/"+pod.Name)
	}
	if len(active) > 0 {
		return fmt.Errorf("node %s still runs %d pod(s): %s; drain it first with \"kubectl drain %s --ignore-daemonsets --delete-emptydir-data\"", nodeName, len(active), strings.Join(active, ", "), nodeName)
	}
	return nil
}

// podNodePodActive reports whether a Pod bound to the node is one the
// operator has to move. DaemonSet Pods cannot be drained and Pods the node
// never ran have nothing to stop, so neither holds up a delete.
func podNodePodActive(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return false
	}
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == "DaemonSet" {
			return false
		}
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.State.Running != nil || status.RestartCount > 0 {
			return true
		}
	}
	for _, status := range pod.Status.InitContainerStatuses {
		if status.State.Running != nil || status.State.Terminated != nil {
			return true
		}
	}
	return false
}

// deletePodNode removes the host's Node object so the scheduler stops
// considering it. A host whose agent never registered one is not an error,
// and a Node of the same name that is not a Native node is left alone.
func deletePodNode(ctx context.Context, client kubernetes.Interface, hostID string) error {
	name := enroll.NodeName(hostID)
	node, err := client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read node %s: %w", name, err)
	}
	if node.Labels[podnode.LabelRuntime] != podnode.LabelRuntimeValue {
		return nil
	}
	options := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &node.UID}}
	if err := client.CoreV1().Nodes().Delete(ctx, name, options); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete node %s: %w", name, err)
	}
	return nil
}
