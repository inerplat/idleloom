package podnode

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// The published examples have to be Pods this node actually accepts.
func TestPublishedExamplesAreSupported(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "..", "..", "examples", "native", "pod-node-*.yaml"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no pod node examples found: %v", err)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
		deployments := 0
		for {
			var deployment appsv1.Deployment
			if err := decoder.Decode(&deployment); err == io.EOF {
				break
			} else if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if deployment.Kind != "Deployment" {
				continue
			}
			deployments++
			template := deployment.Spec.Template
			if err := validatePod(&corev1.Pod{Spec: template.Spec}); err != nil {
				t.Errorf("%s: %v", path, err)
			}
			if template.Spec.NodeSelector[LabelRuntime] != LabelRuntimeValue {
				t.Errorf("%s: the example must select Native nodes", path)
			}
			tolerated := false
			for _, toleration := range template.Spec.Tolerations {
				tolerated = tolerated || toleration.Key == TaintNative
			}
			if !tolerated {
				t.Errorf("%s: the example must tolerate the Native taint", path)
			}
		}
		if deployments == 0 {
			t.Errorf("%s: no Deployment found", path)
		}
	}
}
