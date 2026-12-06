package podnode

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	vklog "github.com/virtual-kubelet/virtual-kubelet/log"
	"github.com/virtual-kubelet/virtual-kubelet/node"
	"github.com/virtual-kubelet/virtual-kubelet/node/api"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"

	"github.com/inerplat/idleloom/internal/native/kubeletbridge"
)

// DefaultKubeletPort is where a Native node serves logs, exec and
// port-forward. It is not the kubelet's usual 10250 because the existing
// Native agent already listens there on the same host.
const DefaultKubeletPort = 10350

// Options configures a Native node agent.
type Options struct {
	Client kubernetes.Interface
	Node   NodeConfig
	// Root holds Pod work directories; CacheDir is the node-wide cache
	// handed to Pods as IDLELOOM_CACHE.
	Root     string
	CacheDir string
	// Kubelet configures the API the control plane calls for logs, exec
	// and port-forward. It is optional: without it the node runs Pods but
	// kubectl logs and exec are unavailable.
	Kubelet *KubeletOptions
	Logf    func(format string, values ...any)
}

// KubeletOptions is the serving identity and client trust of the node's
// kubelet API.
type KubeletOptions struct {
	ListenAddress              string
	Identity                   kubeletbridge.Identity
	ClientCA                   []byte
	AllowedClientCommonNames   []string
	AllowedClientOrganizations []string
}

// Run registers the host as a Node and runs the Pods scheduled to it until
// the context ends. Stopping the agent does not stop the Pods: their
// processes keep running and are picked up again by the next start.
func Run(ctx context.Context, options Options) error {
	if options.Client == nil || options.Root == "" {
		return fmt.Errorf("a Kubernetes client and a root directory are required")
	}
	logf := options.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if options.CacheDir == "" {
		options.CacheDir = filepath.Join(options.Root, "cache")
	}
	host, err := DetectHost(ctx)
	if err != nil {
		return err
	}
	nodeObject, err := BuildNode(options.Node, host)
	if err != nil {
		return err
	}
	vklog.L = libraryLogger{logf: logf}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	broadcaster := record.NewBroadcaster()
	broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: options.Client.CoreV1().Events(corev1.NamespaceAll)})
	defer broadcaster.Shutdown()
	recorder := broadcaster.NewRecorder(scheme.Scheme, corev1.EventSource{Component: "idleloom-node", Host: options.Node.Name})

	provider, err := NewProvider(Config{
		NodeName: options.Node.Name, PodIP: options.Node.Address, Root: options.Root, CacheDir: options.CacheDir,
		Objects: clientObjects{client: options.Client},
		Events: func(pod *corev1.Pod, eventType, reason, message string) {
			recorder.Event(pod, eventType, reason, message)
		},
		// The library removes a deleted Pod's object only when its grace
		// period has run out. A kubelet removes it as soon as the containers
		// are gone, which is what lets a replacement that needs the same
		// host port be scheduled without the wait.
		Deleted: func(pod *corev1.Pod) {
			zero := int64(0)
			err := options.Client.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{
				GracePeriodSeconds: &zero, Preconditions: &metav1.Preconditions{UID: &pod.UID},
			})
			if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				logf("pod %s/%s: remove after its processes exited: %v", pod.Namespace, pod.Name, err)
			}
		},
		Logf: logf,
	})
	if err != nil {
		return err
	}
	if err := provider.Recover(); err != nil {
		return fmt.Errorf("recover pods from %s: %w", options.Root, err)
	}

	// The Pod informer is the only one that talks to the API server. The
	// library also wants ConfigMap, Secret and Service informers for its own
	// environment resolution, which is switched off here: this provider
	// reads exactly the objects a Pod names, when it needs them, so the node
	// never holds a cluster-wide copy of every Secret.
	podInformers := informers.NewSharedInformerFactoryWithOptions(options.Client, time.Minute, informers.WithTweakListOptions(func(list *metav1.ListOptions) {
		list.FieldSelector = fields.OneTermEqualSelector("spec.nodeName", options.Node.Name).String()
	}))
	unused := informers.NewSharedInformerFactory(options.Client, 0)
	podController, err := node.NewPodController(node.PodControllerConfig{
		PodClient: options.Client.CoreV1(), PodInformer: podInformers.Core().V1().Pods(),
		EventRecorder: recorder, Provider: provider,
		ConfigMapInformer: unused.Core().V1().ConfigMaps(), SecretInformer: unused.Core().V1().Secrets(),
		ServiceInformer:           unused.Core().V1().Services(),
		SkipDownwardAPIResolution: true,
	})
	if err != nil {
		return err
	}
	status := NewNodeStatus(nodeObject, MemoryPressure, 0, logf)
	nodeController, err := node.NewNodeController(status, nodeObject, options.Client.CoreV1().Nodes(),
		node.WithNodeEnableLeaseV1(options.Client.CoordinationV1().Leases(corev1.NamespaceNodeLease), 0),
	)
	if err != nil {
		return err
	}

	failures := make(chan error, 3)
	if options.Kubelet != nil {
		lister := podInformers.Core().V1().Pods().Lister()
		handler := api.PodHandler(api.PodHandlerConfig{
			RunInContainer: provider.RunInContainer, AttachToContainer: provider.AttachToContainer,
			PortForward: provider.PortForward, GetContainerLogs: provider.GetContainerLogs,
			GetPods: provider.GetPods,
			GetPodsFromKubernetes: func(context.Context) ([]*corev1.Pod, error) {
				return lister.List(labels.Everything())
			},
			StreamIdleTimeout: 4 * time.Hour, StreamCreationTimeout: 30 * time.Second,
		}, false)
		server, err := kubeletbridge.NewServer(kubeletbridge.ServerConfig{
			ListenAddress: options.Kubelet.ListenAddress, Identity: options.Kubelet.Identity, ClientCA: options.Kubelet.ClientCA,
			AllowedClientCommonNames:   options.Kubelet.AllowedClientCommonNames,
			AllowedClientOrganizations: options.Kubelet.AllowedClientOrganizations,
			Handler:                    handler,
		})
		if err != nil {
			return err
		}
		go func() {
			if err := server.Run(ctx); err != nil && ctx.Err() == nil {
				failures <- fmt.Errorf("kubelet API: %w", err)
			}
		}()
	}

	podInformers.Start(ctx.Done())
	go func() {
		if err := podController.Run(ctx, 4); err != nil && ctx.Err() == nil {
			failures <- fmt.Errorf("pod controller: %w", err)
		}
	}()
	select {
	case <-podController.Ready():
	case err := <-failures:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
	go func() {
		if err := nodeController.Run(ctx); err != nil && ctx.Err() == nil {
			failures <- fmt.Errorf("node controller: %w", err)
		}
	}()
	select {
	case <-nodeController.Ready():
		logf("node %s registered at %s; pods run under %s", options.Node.Name, options.Node.Address, options.Root)
	case err := <-failures:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-failures:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// clientObjects reads ConfigMaps and Secrets straight from the API server.
type clientObjects struct {
	client kubernetes.Interface
}

func (c clientObjects) ConfigMap(ctx context.Context, namespace, name string) (*corev1.ConfigMap, error) {
	return c.client.CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (c clientObjects) Secret(ctx context.Context, namespace, name string) (*corev1.Secret, error) {
	return c.client.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
}

// libraryLogger forwards the virtual-kubelet library's warnings and errors
// to the agent log. Its debug and info output is per-reconcile chatter.
type libraryLogger struct {
	logf   func(string, ...any)
	fields string
}

func (l libraryLogger) print(level string, values ...any) {
	// Two status changes in quick succession race the informer cache; the
	// library retries the loser, so the conflict itself is not news.
	if strings.Contains(l.fields, "the object has been modified") {
		return
	}
	message := strings.TrimSpace(fmt.Sprintln(values...))
	// The node removes a deleted Pod as soon as its processes exit, ahead
	// of the library's own grace-period timer, which then has nothing to do.
	if strings.Contains(message, "as told to forget") {
		return
	}
	l.logf("%s: %s%s", level, message, l.fields)
}

func (l libraryLogger) Debug(...any)                   {}
func (l libraryLogger) Debugf(string, ...any)          {}
func (l libraryLogger) Info(...any)                    {}
func (l libraryLogger) Infof(string, ...any)           {}
func (l libraryLogger) Warn(values ...any)             { l.print("warning", values...) }
func (l libraryLogger) Warnf(format string, v ...any)  { l.print("warning", fmt.Sprintf(format, v...)) }
func (l libraryLogger) Error(values ...any)            { l.print("error", values...) }
func (l libraryLogger) Errorf(format string, v ...any) { l.print("error", fmt.Sprintf(format, v...)) }
func (l libraryLogger) Fatal(values ...any)            { l.print("fatal", values...) }
func (l libraryLogger) Fatalf(format string, v ...any) { l.print("fatal", fmt.Sprintf(format, v...)) }

func (l libraryLogger) WithField(key string, value any) vklog.Logger {
	return libraryLogger{logf: l.logf, fields: fmt.Sprintf("%s %s=%v", l.fields, key, value)}
}

func (l libraryLogger) WithFields(values vklog.Fields) vklog.Logger {
	next := l
	for _, key := range sortedKeys(values) {
		next.fields += fmt.Sprintf(" %s=%v", key, values[key])
	}
	return next
}

func (l libraryLogger) WithError(err error) vklog.Logger {
	return l.WithField("error", err)
}
