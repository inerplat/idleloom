package podnode

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
)

// DefaultPath is the search path a container starts with. Homebrew comes
// first because that is where a Mac's developer tools live; a Pod that needs
// something else sets PATH in its own env.
const DefaultPath = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"

// Environment variables the node adds to every container.
const (
	EnvPodIP       = "POD_IP"
	EnvPodWorkDir  = "POD_WORKDIR"
	EnvCache       = "IDLELOOM_CACHE"
	EnvMemoryLimit = "IDLELOOM_MEMORY_LIMIT_BYTES"
)

// hostPassthrough are the host variables a process needs to behave like one
// started from the user's own session. Everything else from the agent's
// environment stays out, so a Pod sees the same environment on every host.
var hostPassthrough = []string{"USER", "LOGNAME", "SHELL", "TMPDIR", "LANG", "LC_ALL"}

// ObjectSource reads the ConfigMaps and Secrets a Pod refers to.
type ObjectSource interface {
	ConfigMap(ctx context.Context, namespace, name string) (*corev1.ConfigMap, error)
	Secret(ctx context.Context, namespace, name string) (*corev1.Secret, error)
}

type environment struct {
	names  []string
	values map[string]string
}

func newEnvironment() *environment {
	return &environment{values: map[string]string{}}
}

func (e *environment) set(name, value string) {
	if _, exists := e.values[name]; !exists {
		e.names = append(e.names, name)
	}
	e.values[name] = value
}

func (e *environment) lookup(name string) (string, bool) {
	value, ok := e.values[name]
	return value, ok
}

func (e *environment) list() []string {
	list := make([]string, 0, len(e.names))
	for _, name := range e.names {
		list = append(list, name+"="+e.values[name])
	}
	return list
}

type environmentInput struct {
	Pod       *corev1.Pod
	Container *corev1.Container
	PodIP     string
	NodeName  string
	WorkDir   string
	CacheDir  string
	HostEnv   func(string) string
	Objects   ObjectSource
}

// buildEnvironment computes the container's environment in the order the
// kubelet does: node-provided variables, then envFrom, then env, each able to
// refer to what came before it with $(VAR).
func buildEnvironment(ctx context.Context, input environmentInput) (*environment, error) {
	env := newEnvironment()
	if input.HostEnv != nil {
		for _, name := range hostPassthrough {
			if value := input.HostEnv(name); value != "" {
				env.set(name, value)
			}
		}
	}
	env.set(EnvPodIP, input.PodIP)
	env.set(EnvPodWorkDir, input.WorkDir)
	env.set(EnvCache, input.CacheDir)
	if limit, ok := memoryLimit(input.Container); ok {
		env.set(EnvMemoryLimit, strconv.FormatInt(limit, 10))
	}
	env.set("HOME", filepath.Join(input.WorkDir, "home"))
	env.set("PATH", DefaultPath)

	namespace := input.Pod.Namespace
	for _, source := range input.Container.EnvFrom {
		switch {
		case source.ConfigMapRef != nil:
			optional := source.ConfigMapRef.Optional != nil && *source.ConfigMapRef.Optional
			configMap, err := input.Objects.ConfigMap(ctx, namespace, source.ConfigMapRef.Name)
			if err != nil {
				if optional && apierrors.IsNotFound(err) {
					continue
				}
				return nil, fmt.Errorf("envFrom configMap %q: %w", source.ConfigMapRef.Name, err)
			}
			for _, key := range sortedKeys(configMap.Data) {
				env.set(source.Prefix+key, configMap.Data[key])
			}
		case source.SecretRef != nil:
			optional := source.SecretRef.Optional != nil && *source.SecretRef.Optional
			secret, err := input.Objects.Secret(ctx, namespace, source.SecretRef.Name)
			if err != nil {
				if optional && apierrors.IsNotFound(err) {
					continue
				}
				return nil, fmt.Errorf("envFrom secret %q: %w", source.SecretRef.Name, err)
			}
			for _, key := range sortedKeys(secret.Data) {
				env.set(source.Prefix+key, string(secret.Data[key]))
			}
		}
	}
	for _, variable := range input.Container.Env {
		if variable.ValueFrom == nil {
			env.set(variable.Name, expand(variable.Value, env.lookup))
			continue
		}
		value, found, err := valueFrom(ctx, input, variable.ValueFrom)
		if err != nil {
			return nil, fmt.Errorf("env %s: %w", variable.Name, err)
		}
		if found {
			env.set(variable.Name, value)
		}
	}
	return env, nil
}

func valueFrom(ctx context.Context, input environmentInput, source *corev1.EnvVarSource) (string, bool, error) {
	namespace := input.Pod.Namespace
	switch {
	case source.FieldRef != nil:
		value, err := podField(input.Pod, input.PodIP, input.NodeName, source.FieldRef.FieldPath)
		return value, err == nil, err
	case source.ResourceFieldRef != nil:
		value, err := containerResourceField(input.Container, source.ResourceFieldRef)
		return value, err == nil, err
	case source.ConfigMapKeyRef != nil:
		reference := source.ConfigMapKeyRef
		optional := reference.Optional != nil && *reference.Optional
		configMap, err := input.Objects.ConfigMap(ctx, namespace, reference.Name)
		if err != nil {
			if optional && apierrors.IsNotFound(err) {
				return "", false, nil
			}
			return "", false, fmt.Errorf("configMap %q: %w", reference.Name, err)
		}
		if value, ok := configMap.Data[reference.Key]; ok {
			return value, true, nil
		}
		if value, ok := configMap.BinaryData[reference.Key]; ok {
			return string(value), true, nil
		}
		if optional {
			return "", false, nil
		}
		return "", false, fmt.Errorf("configMap %q has no key %q", reference.Name, reference.Key)
	case source.SecretKeyRef != nil:
		reference := source.SecretKeyRef
		optional := reference.Optional != nil && *reference.Optional
		secret, err := input.Objects.Secret(ctx, namespace, reference.Name)
		if err != nil {
			if optional && apierrors.IsNotFound(err) {
				return "", false, nil
			}
			return "", false, fmt.Errorf("secret %q: %w", reference.Name, err)
		}
		if value, ok := secret.Data[reference.Key]; ok {
			return string(value), true, nil
		}
		if optional {
			return "", false, nil
		}
		return "", false, fmt.Errorf("secret %q has no key %q", reference.Name, reference.Key)
	default:
		return "", false, fmt.Errorf("valueFrom source is not supported on a Native node")
	}
}

// podField resolves a downward API field path against the Pod.
func podField(pod *corev1.Pod, podIP, nodeName, path string) (string, error) {
	if name, ok := subscript(path, "metadata.labels"); ok {
		return pod.Labels[name], nil
	}
	if name, ok := subscript(path, "metadata.annotations"); ok {
		return pod.Annotations[name], nil
	}
	switch path {
	case "metadata.name":
		return pod.Name, nil
	case "metadata.namespace":
		return pod.Namespace, nil
	case "metadata.uid":
		return string(pod.UID), nil
	case "metadata.labels":
		return formatMap(pod.Labels), nil
	case "metadata.annotations":
		return formatMap(pod.Annotations), nil
	case "spec.nodeName":
		return nodeName, nil
	case "spec.serviceAccountName":
		return pod.Spec.ServiceAccountName, nil
	case "status.podIP", "status.hostIP", "status.podIPs", "status.hostIPs":
		return podIP, nil
	default:
		return "", fmt.Errorf("fieldRef %q is not supported on a Native node", path)
	}
}

func subscript(path, prefix string) (string, bool) {
	if !strings.HasPrefix(path, prefix+"[") || !strings.HasSuffix(path, "]") {
		return "", false
	}
	return strings.Trim(path[len(prefix)+1:len(path)-1], `'"`), true
}

func formatMap(values map[string]string) string {
	lines := make([]string, 0, len(values))
	for _, key := range sortedKeys(values) {
		lines = append(lines, fmt.Sprintf("%s=%q", key, values[key]))
	}
	return strings.Join(lines, "\n")
}

func containerResourceField(container *corev1.Container, selector *corev1.ResourceFieldSelector) (string, error) {
	var quantity resource.Quantity
	var found bool
	switch selector.Resource {
	case "limits.memory":
		quantity, found = container.Resources.Limits[corev1.ResourceMemory]
	case "requests.memory":
		quantity, found = container.Resources.Requests[corev1.ResourceMemory]
	case "limits.cpu":
		quantity, found = container.Resources.Limits[corev1.ResourceCPU]
	case "requests.cpu":
		quantity, found = container.Resources.Requests[corev1.ResourceCPU]
	default:
		return "", fmt.Errorf("resourceFieldRef %q is not supported on a Native node", selector.Resource)
	}
	if !found {
		return "0", nil
	}
	divisor := selector.Divisor
	if divisor.IsZero() {
		divisor = resource.MustParse("1")
	}
	return strconv.FormatInt(int64(math.Ceil(quantity.AsApproximateFloat64()/divisor.AsApproximateFloat64())), 10), nil
}

// memoryLimit is the figure handed to the process as its memory budget: the
// limit, or the request when no limit is set.
func memoryLimit(container *corev1.Container) (int64, bool) {
	if limit, ok := container.Resources.Limits[corev1.ResourceMemory]; ok && !limit.IsZero() {
		return limit.Value(), true
	}
	if request, ok := container.Resources.Requests[corev1.ResourceMemory]; ok && !request.IsZero() {
		return request.Value(), true
	}
	return 0, false
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
