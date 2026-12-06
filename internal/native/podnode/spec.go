package podnode

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
)

// ImageHost is the only execution environment this provider prepares so far:
// the container runs with whatever is already installed on the host.
const ImageHost = "host"

// validatePod reports the first part of a Pod spec this node cannot honour.
// Running a Pod while quietly dropping something it asked for is worse than
// not running it, so an unsupported field holds the whole Pod back with the
// reason in its status.
func validatePod(pod *corev1.Pod) error {
	if len(pod.Spec.Containers) == 0 {
		return fmt.Errorf("the pod has no containers")
	}
	if pod.Spec.RuntimeClassName == nil || *pod.Spec.RuntimeClassName != RuntimeClassName {
		return fmt.Errorf("the pod does not set runtimeClassName: %s, so it was not written for a Native node, which runs host processes rather than containers", RuntimeClassName)
	}
	// There is no network namespace on the host, so the Pod is in the
	// host's network whatever it says. Requiring it to say so is what makes
	// the API server fill in host ports and the scheduler keep two Pods off
	// the same one.
	if !pod.Spec.HostNetwork {
		return fmt.Errorf("the pod must set hostNetwork: true: its processes run in the host's network, and saying so is what reserves its ports")
	}
	for _, volume := range pod.Spec.Volumes {
		if err := validateVolume(volume); err != nil {
			return err
		}
	}
	for index := range pod.Spec.InitContainers {
		container := &pod.Spec.InitContainers[index]
		if container.RestartPolicy != nil && *container.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			return fmt.Errorf("init container %q is a sidecar (restartPolicy: Always), which a Native node does not run; move it to containers", container.Name)
		}
		if err := validateContainer(container, "init container"); err != nil {
			return err
		}
	}
	for index := range pod.Spec.Containers {
		if err := validateContainer(&pod.Spec.Containers[index], "container"); err != nil {
			return err
		}
	}
	return nil
}

func validateContainer(container *corev1.Container, kind string) error {
	if container.Image != ImageHost {
		return fmt.Errorf("%s %q uses image %q: a Native node runs host processes, so the image must be %q", kind, container.Name, container.Image, ImageHost)
	}
	if len(container.Command) == 0 {
		return fmt.Errorf("%s %q has no command: there is no image entrypoint on a Native node, so the command is required", kind, container.Name)
	}
	for name, probe := range map[string]*corev1.Probe{"startupProbe": container.StartupProbe, "livenessProbe": container.LivenessProbe, "readinessProbe": container.ReadinessProbe} {
		if probe == nil {
			continue
		}
		if probe.HTTPGet == nil && probe.TCPSocket == nil && probe.Exec == nil {
			return fmt.Errorf("%s %q %s must use httpGet, tcpSocket, or exec", kind, container.Name, name)
		}
	}
	return nil
}

func validateVolume(volume corev1.Volume) error {
	source := volume.VolumeSource
	switch {
	case source.HostPath != nil, source.EmptyDir != nil, source.ConfigMap != nil, source.Secret != nil, source.DownwardAPI != nil:
		return nil
	case source.Projected != nil:
		for _, projection := range source.Projected.Sources {
			if projection.ConfigMap == nil && projection.Secret == nil && projection.DownwardAPI == nil && projection.ServiceAccountToken == nil {
				return fmt.Errorf("volume %q projects a source a Native node cannot provide; use configMap, secret, or downwardAPI", volume.Name)
			}
		}
		return nil
	case source.PersistentVolumeClaim != nil:
		return fmt.Errorf("volume %q is a persistentVolumeClaim, which a Native node cannot attach; use hostPath or emptyDir", volume.Name)
	default:
		return fmt.Errorf("volume %q has a type a Native node cannot provide; use hostPath, emptyDir, configMap, secret, downwardAPI, or projected", volume.Name)
	}
}
