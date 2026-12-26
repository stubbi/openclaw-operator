/*
Copyright 2026 Paperclip Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
	"github.com/paperclipinc/openclaw-operator/internal/resources"
)

// The init-data-owner init container (#607) runs as root with CAP_CHOWN. A
// namespace enforcing the "restricted" Pod Security Standard rejects such a
// pod at admission, so with storage.fixOwnership unset the operator must leave
// it out there, while an explicit value always wins.
var _ = Describe("init-data-owner and Pod Security Standards", func() {
	const (
		timeout  = time.Second * 30
		interval = time.Millisecond * 250
	)

	var counter int

	newNamespace := func(enforce string) string {
		counter++
		name := fmt.Sprintf("data-owner-pss-%d-%d", time.Now().UnixNano(), counter)
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if enforce != "" {
			ns.Labels = map[string]string{resources.PodSecurityEnforceLabel: enforce}
		}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		return name
	}

	// initContainerNames creates an instance and returns the init container
	// names of the StatefulSet the operator renders for it.
	initContainerNames := func(namespace string, fixOwnership *bool, mutate ...func(*openclawv1alpha1.OpenClawInstance)) []string {
		instance := &openclawv1alpha1.OpenClawInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "data-owner", Namespace: namespace},
			Spec: openclawv1alpha1.OpenClawInstanceSpec{
				Storage: openclawv1alpha1.StorageSpec{FixOwnership: fixOwnership},
			},
		}
		instance.Spec.Config.Raw = &openclawv1alpha1.RawConfig{
			RawExtension: runtime.RawExtension{Raw: []byte(`{}`)},
		}
		for _, m := range mutate {
			m(instance)
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())

		sts := &appsv1.StatefulSet{}
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{
				Name:      resources.StatefulSetName(instance),
				Namespace: namespace,
			}, sts)
		}, timeout, interval).Should(Succeed())

		names := make([]string, 0, len(sts.Spec.Template.Spec.InitContainers))
		for _, c := range sts.Spec.Template.Spec.InitContainers {
			names = append(names, c.Name)
		}
		return names
	}

	// admitPod asks the API server, which runs Pod Security Admission, whether
	// it accepts a pod from the template of the instance's StatefulSet.
	admitPod := func(namespace string) error {
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "data-owner", Namespace: namespace}, sts)).To(Succeed())
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "admission-probe",
				Namespace:   namespace,
				Labels:      sts.Spec.Template.Labels,
				Annotations: sts.Spec.Template.Annotations,
			},
			Spec: sts.Spec.Template.Spec,
		}
		return k8sClient.Create(ctx, pod, client.DryRunAll)
	}

	It("runs init-data-owner by default in a namespace without Pod Security enforcement", func() {
		names := initContainerNames(newNamespace(""), nil)
		Expect(names).To(ContainElement(resources.DataOwnerInitContainerName))
		Expect(names[0]).To(Equal(resources.DataOwnerInitContainerName))
	})

	It("runs init-data-owner by default in a namespace enforcing baseline", func() {
		// baseline permits root containers and the CHOWN capability.
		Expect(initContainerNames(newNamespace("baseline"), nil)).
			To(ContainElement(resources.DataOwnerInitContainerName))
	})

	It("leaves init-data-owner out by default in a namespace enforcing restricted", func() {
		namespace := newNamespace("restricted")
		Expect(initContainerNames(namespace, nil)).
			NotTo(ContainElement(resources.DataOwnerInitContainerName))
		Expect(admitPod(namespace)).To(Succeed(), "Pod Security Admission must accept the default pod")
	})

	It("honors an explicit fixOwnership=true in a namespace enforcing restricted", func() {
		namespace := newNamespace("restricted")
		Expect(initContainerNames(namespace, resources.Ptr(true))).
			To(ContainElement(resources.DataOwnerInitContainerName))
		err := admitPod(namespace)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "got: %v", err)
		Expect(err.Error()).To(ContainSubstring("violates PodSecurity"))
	})

	It("applies the same default to the Chromium profile volume", func() {
		omitFSGroupWithChromiumProfile := func(instance *openclawv1alpha1.OpenClawInstance) {
			instance.Spec.Security.PodSecurityContext = &openclawv1alpha1.PodSecurityContextSpec{
				OmitFSGroup: resources.Ptr(true),
			}
			instance.Spec.Chromium.Enabled = true
			instance.Spec.Chromium.Persistence.Enabled = true
		}

		Expect(initContainerNames(newNamespace(""), nil, omitFSGroupWithChromiumProfile)).
			To(ContainElements(resources.DataOwnerInitContainerName, resources.ChromiumDataOwnerInitContainerName))

		namespace := newNamespace("restricted")
		names := initContainerNames(namespace, nil, omitFSGroupWithChromiumProfile)
		Expect(names).NotTo(ContainElement(resources.DataOwnerInitContainerName))
		Expect(names).NotTo(ContainElement(resources.ChromiumDataOwnerInitContainerName))
		Expect(admitPod(namespace)).To(Succeed(), "Pod Security Admission must accept the default pod")
	})

	It("honors an explicit fixOwnership=false in an unrestricted namespace", func() {
		Expect(initContainerNames(newNamespace(""), resources.Ptr(false))).
			NotTo(ContainElement(resources.DataOwnerInitContainerName))
	})

	It("does not write the resolved default back to the stored spec", func() {
		namespace := newNamespace("restricted")
		Expect(initContainerNames(namespace, nil)).
			NotTo(ContainElement(resources.DataOwnerInitContainerName))

		stored := &openclawv1alpha1.OpenClawInstance{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "data-owner", Namespace: namespace}, stored)).To(Succeed())
		Expect(stored.Spec.Storage.FixOwnership).To(BeNil(),
			"the namespace-derived default must stay in memory so relabeling the namespace takes effect")
	})

	It("fails reconciliation without touching the StatefulSet when the namespace cannot be read", func() {
		namespace := newNamespace("restricted")
		Expect(initContainerNames(namespace, nil)).
			NotTo(ContainElement(resources.DataOwnerInitContainerName))

		stsKey := types.NamespacedName{Name: "data-owner", Namespace: namespace}
		before := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, stsKey, before)).To(Succeed())

		instance := &openclawv1alpha1.OpenClawInstance{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "data-owner", Namespace: namespace}, instance)).To(Succeed())

		// A reconciler whose Namespace read fails, as with RBAC that predates
		// the namespaces "get" rule, while workload writes would still succeed.
		r := &OpenClawInstanceReconciler{
			Client:            k8sClient,
			Scheme:            k8sClient.Scheme(),
			OperatorNamespace: "default",
			APIReader:         failingNamespaceReader{Reader: k8sClient},
		}
		err := r.reconcileResources(ctx, instance)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.storage.fixOwnership"))
		Expect(errors.Is(err, errNamespaceForbidden)).To(BeTrue())

		after := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, stsKey, after)).To(Succeed())
		Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
		names := make([]string, 0, len(after.Spec.Template.Spec.InitContainers))
		for _, c := range after.Spec.Template.Spec.InitContainers {
			names = append(names, c.Name)
		}
		Expect(names).NotTo(ContainElement(resources.DataOwnerInitContainerName))
	})

	It("skips the namespace lookup when fixOwnership is set explicitly", func() {
		r := &OpenClawInstanceReconciler{APIReader: failingNamespaceReader{Reader: k8sClient}}
		for _, v := range []bool{true, false} {
			instance := &openclawv1alpha1.OpenClawInstance{
				ObjectMeta: metav1.ObjectMeta{Name: "explicit", Namespace: "unreadable"},
				Spec: openclawv1alpha1.OpenClawInstanceSpec{
					Storage: openclawv1alpha1.StorageSpec{FixOwnership: resources.Ptr(v)},
				},
			}
			Expect(r.applyNamespaceDefaults(ctx, instance)).To(Succeed())
			Expect(*instance.Spec.Storage.FixOwnership).To(Equal(v))
		}
	})
})

var errNamespaceForbidden = errors.New("namespaces is forbidden")

// failingNamespaceReader fails every Namespace read and delegates the rest.
type failingNamespaceReader struct {
	client.Reader
}

func (f failingNamespaceReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Namespace); ok {
		return errNamespaceForbidden
	}
	return f.Reader.Get(ctx, key, obj, opts...)
}
