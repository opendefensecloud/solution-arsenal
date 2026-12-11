// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package chart_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kjson "k8s.io/apimachinery/pkg/runtime/serializer/json"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	apiregistrationv1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"
	"sigs.k8s.io/yaml"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestChart(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Chart Suite")
}

// Fail rather than skip without helm: skipped specs pass, so a CI job without
// helm would report coverage these specs never provided.
var _ = BeforeSuite(func() {
	_, err := exec.LookPath("helm")
	Expect(err).NotTo(HaveOccurred(), "the chart specs need helm on PATH")
})

// helmTemplate renders the named chart under charts/ as release "solar" with
// the given --set overrides, limited to one template when showOnly is set. It
// returns the manifest, or helm's error output if rendering fails.
func helmTemplate(ctx context.Context, chart, showOnly string, sets ...string) (string, error) {
	args := []string{"template", "solar", filepath.Join("..", "..", "charts", chart)}
	if showOnly != "" {
		args = append(args, "--show-only", showOnly)
	}
	for _, s := range sets {
		args = append(args, "--set", s)
	}

	out, err := exec.CommandContext(ctx, "helm", args...).Output()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return string(exitErr.Stderr), err
	}

	return string(out), err
}

// scheme knows the built-in kinds and APIService.
var scheme = func() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(apiregistrationv1.AddToScheme(s))

	return s
}()

// strictDecoder rejects unknown and duplicate fields, so a field rendered at
// the wrong indentation fails instead of being dropped.
var strictDecoder = kjson.NewSerializerWithOptions(kjson.DefaultMetaFactory, scheme, scheme,
	kjson.SerializerOptions{Yaml: true, Strict: true})

// render renders the chart like helmTemplate, expects it to succeed and returns
// the manifest and its objects. Objects of a group the scheme knows are decoded
// strictly, which also catches a misspelled kind or version, and their pods may
// only mount volumes they have. Other groups (cert-manager, monitoring, solar)
// only need to be valid YAML.
func render(ctx context.Context, chart, showOnly string, sets ...string) (string, []*unstructured.Unstructured) {
	GinkgoHelper()

	out, err := helmTemplate(ctx, chart, showOnly, sets...)
	Expect(err).NotTo(HaveOccurred(), out)

	var objs []*unstructured.Unstructured
	reader := utilyaml.NewYAMLReader(bufio.NewReader(strings.NewReader(out)))
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return out, objs
		}
		Expect(err).NotTo(HaveOccurred())

		obj := map[string]any{}
		Expect(yaml.Unmarshal(doc, &obj)).To(Succeed(), string(doc))
		if len(obj) == 0 {
			continue
		}
		u := &unstructured.Unstructured{Object: obj}
		if scheme.IsGroupRegistered(u.GroupVersionKind().Group) {
			typed, _, err := strictDecoder.Decode(doc, nil, nil)
			Expect(err).NotTo(HaveOccurred(), string(doc))
			expectMountsResolve(typed)
		}
		objs = append(objs, u)
	}
}

// kindNames lists the objects as "Kind/name".
func kindNames(objs []*unstructured.Unstructured) []string {
	names := make([]string, 0, len(objs))
	for _, o := range objs {
		names = append(names, o.GetKind()+"/"+o.GetName())
	}

	return names
}

// componentKindNames lists the objects labeled with the given
// app.kubernetes.io/component as "Kind/name".
func componentKindNames(objs []*unstructured.Unstructured, component string) []string {
	var names []string
	for _, o := range objs {
		if o.GetLabels()["app.kubernetes.io/component"] == component {
			names = append(names, o.GetKind()+"/"+o.GetName())
		}
	}

	return names
}

// find returns the object of the given kind and name, failing the spec if
// there is none.
func find(objs []*unstructured.Unstructured, kind, name string) *unstructured.Unstructured {
	GinkgoHelper()

	for _, o := range objs {
		if o.GetKind() == kind && o.GetName() == name {
			return o
		}
	}
	Fail(fmt.Sprintf("no %s/%s among %v", kind, name, kindNames(objs)))

	return nil
}

// field returns the value at path in o, or nil if there is none.
func field(o *unstructured.Unstructured, path ...string) any {
	v, _, _ := unstructured.NestedFieldNoCopy(o.Object, path...)

	return v
}

// expectMountsResolve fails if a container of a Deployment or StatefulSet
// mounts a volume its pod does not have.
func expectMountsResolve(obj runtime.Object) {
	GinkgoHelper()

	var pod corev1.PodSpec
	volumes := map[string]bool{}
	switch o := obj.(type) {
	case *appsv1.Deployment:
		pod = o.Spec.Template.Spec
	case *appsv1.StatefulSet:
		pod = o.Spec.Template.Spec
		for _, claim := range o.Spec.VolumeClaimTemplates {
			volumes[claim.Name] = true
		}
	default:
		return
	}
	for _, v := range pod.Volumes {
		volumes[v.Name] = true
	}
	for _, c := range append(pod.InitContainers, pod.Containers...) {
		for _, m := range c.VolumeMounts {
			Expect(volumes).To(HaveKey(m.Name), "container %s mounts a volume its pod does not have", c.Name)
		}
	}
}

// single expects exactly one object and returns it.
func single(objs []*unstructured.Unstructured) *unstructured.Unstructured {
	GinkgoHelper()

	Expect(objs).To(HaveLen(1), "rendered %v", kindNames(objs))

	return objs[0]
}

// podSpec returns the pod template of the named Deployment.
func podSpec(objs []*unstructured.Unstructured, name string) corev1.PodSpec {
	GinkgoHelper()

	var d appsv1.Deployment
	Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(find(objs, "Deployment", name).Object, &d)).To(Succeed())

	return d.Spec.Template.Spec
}

// expectCABundle expects the named Deployment's container to trust the bundle
// in configMap: the file SSL_CERT_FILE names is the one the volume projects.
func expectCABundle(objs []*unstructured.Unstructured, name, configMap string) {
	GinkgoHelper()

	pod := podSpec(objs, name)
	Expect(pod.Containers).To(HaveLen(1))
	Expect(pod.Containers[0].Env).To(ContainElement(
		corev1.EnvVar{Name: "SSL_CERT_FILE", Value: "/etc/ssl/certs/ca-bundle.pem"}))
	Expect(pod.Containers[0].VolumeMounts).To(ContainElement(
		corev1.VolumeMount{Name: "ca-bundle", MountPath: "/etc/ssl/certs", ReadOnly: true}))
	Expect(pod.Volumes).To(ContainElement(corev1.Volume{Name: "ca-bundle", ConfigMap: &corev1.ConfigMapVolumeSource{
		Name:  configMap,
		Items: []corev1.KeyToPath{{Key: "trust-bundle.pem", Path: "ca-bundle.pem"}},
	}}))
}
