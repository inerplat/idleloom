package podnode

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// volumeFile is one file a ConfigMap, Secret or downward API volume holds.
type volumeFile struct {
	data []byte
	mode os.FileMode
}

// volumes materialises a Pod's volumes under its work directory. There is no
// mount namespace on the host, so a volume is a plain directory and a
// volumeMount is a symbolic link to it.
type volumes struct {
	workDir  string
	podIP    string
	nodeName string
	objects  ObjectSource

	// mu serialises the supervisors of a Pod's containers and its refresh
	// loop, which all touch the same directories.
	mu sync.Mutex
	// written remembers the source digest of every generated file, so a
	// refresh rewrites a file only when its source changed and leaves the
	// process's own edits alone otherwise.
	written map[string][sha256.Size]byte
	// links are the absolute mount paths this Pod created outside its work
	// directory. They are removed with the Pod.
	links map[string]string
}

func newVolumes(workDir, podIP, nodeName string, objects ObjectSource) *volumes {
	return &volumes{
		workDir: workDir, podIP: podIP, nodeName: nodeName, objects: objects,
		written: map[string][sha256.Size]byte{}, links: map[string]string{},
	}
}

// path is where a volume's content lives on the host.
func (v *volumes) path(volume corev1.Volume) string {
	if volume.HostPath != nil {
		return volume.HostPath.Path
	}
	return filepath.Join(v.workDir, "volumes", volume.Name)
}

// sync creates or refreshes every volume. The returned notes describe things
// the Pod asked for that were skipped without failing it.
func (v *volumes) sync(ctx context.Context, pod *corev1.Pod) ([]string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var notes []string
	for _, volume := range pod.Spec.Volumes {
		directory := v.path(volume)
		source := volume.VolumeSource
		switch {
		case source.HostPath != nil:
			if err := prepareHostPath(source.HostPath); err != nil {
				return notes, fmt.Errorf("volume %q: %w", volume.Name, err)
			}
			continue
		case source.EmptyDir != nil:
			if err := os.MkdirAll(directory, 0o755); err != nil {
				return notes, fmt.Errorf("volume %q: %w", volume.Name, err)
			}
			continue
		}
		files := map[string]volumeFile{}
		var err error
		switch {
		case source.ConfigMap != nil:
			err = v.configMapFiles(ctx, pod, files, source.ConfigMap.Name, source.ConfigMap.Items, source.ConfigMap.Optional, source.ConfigMap.DefaultMode)
		case source.Secret != nil:
			err = v.secretFiles(ctx, pod, files, source.Secret.SecretName, source.Secret.Items, source.Secret.Optional, source.Secret.DefaultMode)
		case source.DownwardAPI != nil:
			err = v.downwardFiles(pod, files, source.DownwardAPI.Items, source.DownwardAPI.DefaultMode)
		case source.Projected != nil:
			for _, projection := range source.Projected.Sources {
				switch {
				case projection.ConfigMap != nil:
					err = v.configMapFiles(ctx, pod, files, projection.ConfigMap.Name, projection.ConfigMap.Items, projection.ConfigMap.Optional, source.Projected.DefaultMode)
				case projection.Secret != nil:
					err = v.secretFiles(ctx, pod, files, projection.Secret.Name, projection.Secret.Items, projection.Secret.Optional, source.Projected.DefaultMode)
				case projection.DownwardAPI != nil:
					err = v.downwardFiles(pod, files, projection.DownwardAPI.Items, source.Projected.DefaultMode)
				case projection.ServiceAccountToken != nil:
					notes = append(notes, fmt.Sprintf("volume %q: a Native node does not issue ServiceAccount tokens, so %s is not written", volume.Name, projection.ServiceAccountToken.Path))
				}
				if err != nil {
					break
				}
			}
		}
		if err != nil {
			return notes, fmt.Errorf("volume %q: %w", volume.Name, err)
		}
		if err := v.write(directory, files); err != nil {
			return notes, fmt.Errorf("volume %q: %w", volume.Name, err)
		}
	}
	return notes, nil
}

func prepareHostPath(source *corev1.HostPathVolumeSource) error {
	if !filepath.IsAbs(source.Path) {
		return fmt.Errorf("hostPath %q must be absolute", source.Path)
	}
	if source.Type == nil {
		return nil
	}
	switch *source.Type {
	case corev1.HostPathDirectoryOrCreate:
		return os.MkdirAll(source.Path, 0o755)
	case corev1.HostPathFileOrCreate:
		file, err := os.OpenFile(source.Path, os.O_CREATE, 0o644)
		if err != nil {
			return err
		}
		return file.Close()
	case corev1.HostPathDirectory, corev1.HostPathFile:
		if _, err := os.Stat(source.Path); err != nil {
			return err
		}
	}
	return nil
}

func (v *volumes) configMapFiles(ctx context.Context, pod *corev1.Pod, files map[string]volumeFile, name string, items []corev1.KeyToPath, optional *bool, defaultMode *int32) error {
	configMap, err := v.objects.ConfigMap(ctx, pod.Namespace, name)
	if err != nil {
		if optional != nil && *optional && apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("configMap %q: %w", name, err)
	}
	data := map[string][]byte{}
	for key, value := range configMap.Data {
		data[key] = []byte(value)
	}
	for key, value := range configMap.BinaryData {
		data[key] = value
	}
	return selectFiles(files, data, items, optional, defaultMode, "configMap "+name)
}

func (v *volumes) secretFiles(ctx context.Context, pod *corev1.Pod, files map[string]volumeFile, name string, items []corev1.KeyToPath, optional *bool, defaultMode *int32) error {
	secret, err := v.objects.Secret(ctx, pod.Namespace, name)
	if err != nil {
		if optional != nil && *optional && apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("secret %q: %w", name, err)
	}
	return selectFiles(files, secret.Data, items, optional, defaultMode, "secret "+name)
}

func selectFiles(files map[string]volumeFile, data map[string][]byte, items []corev1.KeyToPath, optional *bool, defaultMode *int32, source string) error {
	if len(items) == 0 {
		for key, value := range data {
			files[key] = volumeFile{data: value, mode: fileMode(nil, defaultMode)}
		}
		return nil
	}
	for _, item := range items {
		value, ok := data[item.Key]
		if !ok {
			if optional != nil && *optional {
				continue
			}
			return fmt.Errorf("%s has no key %q", source, item.Key)
		}
		files[item.Path] = volumeFile{data: value, mode: fileMode(item.Mode, defaultMode)}
	}
	return nil
}

func (v *volumes) downwardFiles(pod *corev1.Pod, files map[string]volumeFile, items []corev1.DownwardAPIVolumeFile, defaultMode *int32) error {
	for _, item := range items {
		var value string
		var err error
		switch {
		case item.FieldRef != nil:
			value, err = podField(pod, v.podIP, v.nodeName, item.FieldRef.FieldPath)
		case item.ResourceFieldRef != nil:
			container := findContainer(pod, item.ResourceFieldRef.ContainerName)
			if container == nil {
				err = fmt.Errorf("resourceFieldRef names unknown container %q", item.ResourceFieldRef.ContainerName)
			} else {
				value, err = containerResourceField(container, item.ResourceFieldRef)
			}
		}
		if err != nil {
			return fmt.Errorf("downwardAPI %s: %w", item.Path, err)
		}
		files[item.Path] = volumeFile{data: []byte(value), mode: fileMode(item.Mode, defaultMode)}
	}
	return nil
}

// fileMode keeps the requested permission bits but always leaves the file
// writable by its owner: the process owns these copies and may edit them.
func fileMode(mode, defaultMode *int32) os.FileMode {
	bits := os.FileMode(0o644)
	if defaultMode != nil {
		bits = os.FileMode(*defaultMode)
	}
	if mode != nil {
		bits = os.FileMode(*mode)
	}
	return bits.Perm() | 0o600
}

func (v *volumes) write(directory string, files map[string]volumeFile) error {
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	current := map[string]bool{}
	for relative, file := range files {
		path, err := within(directory, relative)
		if err != nil {
			return err
		}
		current[path] = true
		digest := sha256.Sum256(append([]byte(file.mode.String()+"\x00"), file.data...))
		if previous, ok := v.written[path]; ok && previous == digest {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		temporary := path + ".idleloom-tmp"
		if err := os.WriteFile(temporary, file.data, file.mode); err != nil {
			return err
		}
		if err := os.Chmod(temporary, file.mode); err != nil {
			return err
		}
		if err := os.Rename(temporary, path); err != nil {
			return err
		}
		v.written[path] = digest
	}
	prefix := directory + string(filepath.Separator)
	for path := range v.written {
		if strings.HasPrefix(path, prefix) && !current[path] {
			_ = os.Remove(path)
			delete(v.written, path)
		}
	}
	return nil
}

func within(directory, relative string) (string, error) {
	path := filepath.Join(directory, relative)
	if path != directory && !strings.HasPrefix(path, directory+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q leaves its volume", relative)
	}
	return path, nil
}

// link makes a container's volumeMounts reachable. Every mountPath appears
// under the Pod work directory at the same relative path, which always works.
// The absolute path is linked too when the host allows it; macOS does not let
// anything create directories at the filesystem root, so a manifest should
// refer to mounts relative to the work directory.
func (v *volumes) link(pod *corev1.Pod, container *corev1.Container, lookup func(string) (string, bool)) ([]string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var notes []string
	for _, mount := range container.VolumeMounts {
		volume := findVolume(pod, mount.Name)
		if volume == nil {
			return notes, fmt.Errorf("volumeMount %q names an unknown volume", mount.Name)
		}
		target := v.path(*volume)
		subPath := mount.SubPath
		if mount.SubPathExpr != "" {
			subPath = expand(mount.SubPathExpr, lookup)
		}
		if subPath != "" {
			var err error
			if target, err = within(target, subPath); err != nil {
				return notes, fmt.Errorf("volumeMount %q: %w", mount.Name, err)
			}
			if volume.EmptyDir != nil || volume.HostPath != nil {
				if err := os.MkdirAll(target, 0o755); err != nil {
					return notes, fmt.Errorf("volumeMount %q: %w", mount.Name, err)
				}
			}
		}
		mountPath := filepath.Clean(mount.MountPath)
		relative, err := within(v.workDir, mountPath)
		if err != nil {
			return notes, fmt.Errorf("volumeMount %q: %w", mount.Name, err)
		}
		if relative == v.workDir {
			return notes, fmt.Errorf("volumeMount %q cannot replace the pod work directory", mount.Name)
		}
		if err := symlink(target, relative); err != nil {
			return notes, fmt.Errorf("volumeMount %q: %w", mount.Name, err)
		}
		if !filepath.IsAbs(mountPath) || mountPath == target {
			continue
		}
		if existing, ok := v.links[mountPath]; ok && existing == target {
			continue
		}
		if _, err := os.Lstat(mountPath); err == nil {
			// A link this Pod made before the agent restarted is still its own.
			if current, err := os.Readlink(mountPath); err == nil && current == target {
				v.links[mountPath] = target
				continue
			}
			notes = append(notes, fmt.Sprintf("%s already exists on the host, so volume %q is at %s instead", mountPath, mount.Name, relative))
			continue
		}
		if err := os.Symlink(target, mountPath); err != nil {
			notes = append(notes, fmt.Sprintf("%s cannot be created on the host, so volume %q is at %s instead", mountPath, mount.Name, relative))
			continue
		}
		v.links[mountPath] = target
	}
	return notes, nil
}

// symlink points location at target, replacing a link left by an earlier
// start but never a real file or directory.
func symlink(target, location string) error {
	if target == location {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(location), 0o755); err != nil {
		return err
	}
	if info, err := os.Lstat(location); err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("%s already exists in the pod work directory", location)
		}
		if current, err := os.Readlink(location); err == nil && current == target {
			return nil
		}
		if err := os.Remove(location); err != nil {
			return err
		}
	}
	return os.Symlink(target, location)
}

// linked returns the absolute links this Pod holds.
func (v *volumes) linked() map[string]string {
	v.mu.Lock()
	defer v.mu.Unlock()
	links := make(map[string]string, len(v.links))
	for location, target := range v.links {
		links[location] = target
	}
	return links
}

// unlink removes the absolute links this Pod created, leaving anything that
// has since been replaced by something else.
func (v *volumes) unlink() {
	v.mu.Lock()
	defer v.mu.Unlock()
	for location, target := range v.links {
		if current, err := os.Readlink(location); err == nil && current == target {
			_ = os.Remove(location)
		}
		delete(v.links, location)
	}
}

func findVolume(pod *corev1.Pod, name string) *corev1.Volume {
	for index := range pod.Spec.Volumes {
		if pod.Spec.Volumes[index].Name == name {
			return &pod.Spec.Volumes[index]
		}
	}
	return nil
}

func findContainer(pod *corev1.Pod, name string) *corev1.Container {
	for index := range pod.Spec.Containers {
		if pod.Spec.Containers[index].Name == name {
			return &pod.Spec.Containers[index]
		}
	}
	for index := range pod.Spec.InitContainers {
		if pod.Spec.InitContainers[index].Name == name {
			return &pod.Spec.InitContainers[index]
		}
	}
	return nil
}
