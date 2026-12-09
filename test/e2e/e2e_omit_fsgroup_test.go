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

package e2e

import (
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
	"github.com/paperclipinc/openclaw-operator/internal/resources"
)

// #646: with fsGroup set, the kubelet walks the whole data volume on every
// mount and OnRootMismatch cannot skip it, because OpenClaw keeps the volume
// root at 0700. spec.security.podSecurityContext.omitFSGroup leaves fsGroup
// unset. kind's default storage class provisions hostPath volumes, which the
// kubelet never re-owns, so this suite checks what the API server stores and
// the opt-in transition of an existing instance.
var _ = Describe("Omitting fsGroup (#646)", func() {
	Context("When an OpenClawInstance opts out of fsGroup", func() {
		var namespace string

		BeforeEach(func() {
			if os.Getenv("E2E_SKIP_RESOURCE_VALIDATION") == "true" {
				Skip("Skipping resource validation in minimal mode")
			}
			namespace = "test-omit-fsgroup-" + time.Now().Format("20060102150405")
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			Expect(k8sClient.Create(ctx, ns)).Should(Succeed())
		})

		AfterEach(func() {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			_ = k8sClient.Delete(ctx, ns)
		})

		getStatefulSet := func(instance *openclawv1alpha1.OpenClawInstance) func(g Gomega) *appsv1.StatefulSet {
			return func(g Gomega) *appsv1.StatefulSet {
				sts := &appsv1.StatefulSet{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{
					Name:      resources.StatefulSetName(instance),
					Namespace: namespace,
				}, sts)).To(Succeed())
				return sts
			}
		}

		It("Should switch an existing instance to a pod without fsGroup and keep init-data-owner", func() {
			instance := &openclawv1alpha1.OpenClawInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "omit-fsgroup",
					Namespace: namespace,
					Annotations: map[string]string{
						"openclaw.rocks/skip-backup": "true",
					},
				},
				Spec: openclawv1alpha1.OpenClawInstanceSpec{
					Image: openclawv1alpha1.ImageSpec{
						Repository: "ghcr.io/openclaw/openclaw",
						Tag:        "latest",
					},
					Storage: openclawv1alpha1.StorageSpec{
						Persistence: openclawv1alpha1.PersistenceSpec{Size: "1Gi"},
					},
				},
			}
			Expect(k8sClient.Create(ctx, instance)).Should(Succeed())

			// Existing behavior first: fsGroup 1000.
			Eventually(func(g Gomega) {
				sc := getStatefulSet(instance)(g).Spec.Template.Spec.SecurityContext
				g.Expect(sc).NotTo(BeNil())
				g.Expect(sc.FSGroup).To(HaveValue(BeEquivalentTo(1000)))
			}, 60*time.Second, 2*time.Second).Should(Succeed())

			// Opt the running instance in, the way an upgrade would.
			policy := corev1.FSGroupChangeOnRootMismatch
			Eventually(func(g Gomega) {
				current := &openclawv1alpha1.OpenClawInstance{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: instance.Name, Namespace: namespace}, current)).To(Succeed())
				if current.Spec.Security.PodSecurityContext == nil {
					current.Spec.Security.PodSecurityContext = &openclawv1alpha1.PodSecurityContextSpec{}
				}
				current.Spec.Security.PodSecurityContext.OmitFSGroup = resources.Ptr(true)
				current.Spec.Security.PodSecurityContext.FSGroupChangePolicy = &policy
				g.Expect(k8sClient.Update(ctx, current)).To(Succeed())
			}, 30*time.Second, 2*time.Second).Should(Succeed())

			Eventually(func(g Gomega) {
				spec := getStatefulSet(instance)(g).Spec.Template.Spec
				g.Expect(spec.SecurityContext).NotTo(BeNil())
				g.Expect(spec.SecurityContext.FSGroup).To(BeNil(), "fsGroup must be dropped from the stored pod template")
				g.Expect(spec.SecurityContext.FSGroupChangePolicy).To(BeNil(), "the policy has no effect without fsGroup")
				g.Expect(spec.SecurityContext.RunAsUser).To(HaveValue(BeEquivalentTo(1000)))
				g.Expect(spec.SecurityContext.RunAsGroup).To(HaveValue(BeEquivalentTo(1000)))
				g.Expect(spec.InitContainers).NotTo(BeEmpty())
				g.Expect(spec.InitContainers[0].Name).To(Equal(resources.DataOwnerInitContainerName),
					"without fsGroup, init-data-owner is what makes the volume root writable")
			}, 60*time.Second, 2*time.Second).Should(Succeed())
		})
	})
})
