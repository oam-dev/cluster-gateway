package chart_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"

	"github.com/ghodss/yaml"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// chartDir is relative to this package, which is where go test runs.
const chartDir = "../../charts/cluster-gateway"

var docSeparator = regexp.MustCompile(`(?m)^---[ \t]*$`)

// render runs `helm template` on the chart with the given values (a YAML document, may be
// empty) and returns the decoded objects. A missing helm fails the spec.
func render(namespace, valuesYAML string) []unstructured.Unstructured {
	GinkgoHelper()
	return renderWith(namespace, valuesYAML)
}

// renderWith is render with extra helm arguments, such as --dry-run=server and --kubeconfig for a render
// whose lookup calls see a cluster.
func renderWith(namespace, valuesYAML string, extra ...string) []unstructured.Unstructured {
	GinkgoHelper()
	helm, err := exec.LookPath("helm")
	Expect(err).NotTo(HaveOccurred(), "helm was not found on the PATH")
	args := append([]string{"template", "gateway", chartDir, "-n", namespace}, extra...)
	if valuesYAML != "" {
		file := filepath.Join(GinkgoT().TempDir(), "values.yaml")
		Expect(os.WriteFile(file, []byte(valuesYAML), 0o600)).To(Succeed())
		args = append(args, "-f", file)
	}
	var stderr bytes.Buffer
	cmd := exec.Command(helm, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	Expect(err).NotTo(HaveOccurred(), "helm template: %s", stderr.String())

	var objs []unstructured.Unstructured
	for _, doc := range docSeparator.Split(string(out), -1) {
		var obj map[string]any
		Expect(yaml.Unmarshal([]byte(doc), &obj)).To(Succeed())
		if len(obj) > 0 {
			objs = append(objs, unstructured.Unstructured{Object: obj})
		}
	}
	return objs
}

// find returns the objects of that kind and name.
func find(objs []unstructured.Unstructured, kind, name string) []unstructured.Unstructured {
	var found []unstructured.Unstructured
	for _, obj := range objs {
		if obj.GetKind() == kind && obj.GetName() == name {
			found = append(found, obj)
		}
	}
	return found
}

// one returns the single object of that kind and name converted to T.
func one[T any](objs []unstructured.Unstructured, kind, name string) T {
	GinkgoHelper()
	found := find(objs, kind, name)
	Expect(found).To(HaveLen(1), fmt.Sprintf("want one %s/%s", kind, name))
	var out T
	Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(found[0].Object, &out)).To(Succeed())
	return out
}
