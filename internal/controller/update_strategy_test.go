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
	"encoding/json"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
	"github.com/paperclipinc/openclaw-operator/internal/resources"
)

var _ = Describe("StatefulSet update strategy", func() {
	const (
		timeout  = 30 * time.Second
		interval = 250 * time.Millisecond
		// settle is how long the StatefulSet must stay unchanged after the
		// operator converged. A desired spec that differs from the stored one
		// would make every reconcile write the StatefulSet again.
		settle = 3 * time.Second
	)

	Context("CRD validation", func() {
		dryRunCreate := func(name, spec string) (*unstructured.Unstructured, error) {
			instance := &unstructured.Unstructured{}
			Expect(instance.UnmarshalJSON([]byte(`{
				"apiVersion":"openclaw.rocks/v1alpha1",
				"kind":"OpenClawInstance",
				"metadata":{"name":"` + name + `","namespace":"default"},
				"spec":` + spec + `}`))).To(Succeed())
			return instance, k8sClient.Create(ctx, instance, client.DryRunAll)
		}

		DescribeTable("accepts both strategies and defaults to RollingUpdate", func(spec, want string) {
			instance, err := dryRunCreate("update-strategy-schema", spec)
			Expect(err).NotTo(HaveOccurred())
			got, _, err := unstructured.NestedString(instance.Object, "spec", "availability", "updateStrategy")
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(want))
		},
			Entry("availability without the field", `{"availability":{"nodeSelector":{"a":"b"}}}`, "RollingUpdate"),
			Entry("RollingUpdate", `{"availability":{"updateStrategy":"RollingUpdate"}}`, "RollingUpdate"),
			Entry("OnDelete", `{"availability":{"updateStrategy":"OnDelete"}}`, "OnDelete"),
			Entry("OnDelete with autoUpdate disabled", `{"availability":{"updateStrategy":"OnDelete"},"autoUpdate":{"enabled":false}}`, "OnDelete"),
			Entry("RollingUpdate with autoUpdate", `{"availability":{"updateStrategy":"RollingUpdate"},"autoUpdate":{"enabled":true}}`, "RollingUpdate"),
		)

		DescribeTable("rejects", func(spec, wantMessage string) {
			_, err := dryRunCreate("update-strategy-invalid", spec)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an API validation failure, got %v", err)
			Expect(err.Error()).To(ContainSubstring(wantMessage))
		},
			Entry("an unknown strategy", `{"availability":{"updateStrategy":"Recreate"}}`, "spec.availability.updateStrategy"),
			Entry("OnDelete with autoUpdate", `{"availability":{"updateStrategy":"OnDelete"},"autoUpdate":{"enabled":true}}`,
				"availability.updateStrategy OnDelete cannot be combined with autoUpdate.enabled"),
		)

		It("rejects enabling OnDelete on an instance that uses autoUpdate", func() {
			instance := &openclawv1alpha1.OpenClawInstance{
				ObjectMeta: metav1.ObjectMeta{Name: "update-strategy-autoupdate", Namespace: "default"},
				Spec: openclawv1alpha1.OpenClawInstanceSpec{
					Suspended:  true,
					AutoUpdate: openclawv1alpha1.AutoUpdateSpec{Enabled: resources.Ptr(true)},
				},
			}
			Expect(k8sClient.Create(ctx, instance)).To(Succeed())
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, instance))).To(Succeed()) })
			err := k8sClient.Patch(ctx, instance, client.RawPatch(types.MergePatchType,
				[]byte(`{"spec":{"availability":{"updateStrategy":"OnDelete"}}}`)), client.DryRunAll)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an API validation failure, got %v", err)

			By("accepting the switch together with disabling autoUpdate")
			Expect(k8sClient.Patch(ctx, instance, client.RawPatch(types.MergePatchType,
				[]byte(`{"spec":{"availability":{"updateStrategy":"OnDelete"},"autoUpdate":{"enabled":false}}}`)), client.DryRunAll)).To(Succeed())
		})
	})

	Context("reconciliation", func() {
		getSts := func(instance *openclawv1alpha1.OpenClawInstance) *appsv1.StatefulSet {
			sts := &appsv1.StatefulSet{}
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: resources.StatefulSetName(instance), Namespace: instance.Namespace}, sts)
			}, timeout, interval).Should(Succeed())
			return sts
		}

		// waitForStrategy waits until the stored StatefulSet uses the strategy
		// and then stays unchanged for the settle period, and returns it. An
		// operator that rewrites the StatefulSet on every reconcile never
		// reaches a quiet period, so the wait times out.
		waitForStrategy := func(instance *openclawv1alpha1.OpenClawInstance, want appsv1.StatefulSetUpdateStrategyType) *appsv1.StatefulSet {
			key := types.NamespacedName{Name: resources.StatefulSetName(instance), Namespace: instance.Namespace}
			sts := &appsv1.StatefulSet{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
				g.Expect(sts.Spec.UpdateStrategy.Type).To(Equal(want))
				time.Sleep(settle)
				current := &appsv1.StatefulSet{}
				g.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				g.Expect(current.ResourceVersion).To(Equal(sts.ResourceVersion), "the StatefulSet is still being rewritten")
			}, 2*timeout, interval).Should(Succeed())
			stored, err := json.Marshal(sts.Spec.UpdateStrategy)
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("%s: stored updateStrategy %s, generation %d, resourceVersion %s\n",
				instance.Name, stored, sts.Generation, sts.ResourceVersion)
			return sts
		}

		setStrategy := func(instance *openclawv1alpha1.OpenClawInstance, strategy openclawv1alpha1.UpdateStrategyType) {
			patch := []byte(`{"spec":{"availability":{"updateStrategy":"` + string(strategy) + `"}}}`)
			Expect(k8sClient.Patch(ctx, instance, client.RawPatch(types.MergePatchType, patch))).To(Succeed())
		}

		// setStsStatus stands in for the StatefulSet controller, which envtest
		// does not run: one ready pod, updated or not, for the current spec.
		setStsStatus := func(instance *openclawv1alpha1.OpenClawInstance, updated int32) {
			Eventually(func() error {
				sts := getSts(instance)
				sts.Status.ObservedGeneration = sts.Generation
				sts.Status.Replicas = 1
				sts.Status.ReadyReplicas = 1
				sts.Status.CurrentReplicas = 1 - updated
				sts.Status.UpdatedReplicas = updated
				return k8sClient.Status().Update(ctx, sts)
			}, timeout, interval).Should(Succeed())
		}

		stsReadyMessage := func(instance *openclawv1alpha1.OpenClawInstance) string {
			current := &openclawv1alpha1.OpenClawInstance{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), current); err != nil {
				return ""
			}
			cond := meta.FindStatusCondition(current.Status.Conditions, openclawv1alpha1.ConditionTypeStatefulSetReady)
			if cond == nil || cond.Status != metav1.ConditionTrue {
				return ""
			}
			return cond.Message
		}

		newInstance := func(name string) *openclawv1alpha1.OpenClawInstance {
			return &openclawv1alpha1.OpenClawInstance{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
				Spec: openclawv1alpha1.OpenClawInstanceSpec{
					Sidecars: []corev1.Container{{
						Name:    "helper",
						Image:   "docker.io/library/busybox:1.37",
						Command: []string{"sleep", "3600"},
					}},
				},
			}
		}

		It("switches RollingUpdate -> OnDelete -> RollingUpdate without touching the pod template", func() {
			instance := newInstance("update-strategy-switch")
			Expect(k8sClient.Create(ctx, instance)).To(Succeed())
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, instance))).To(Succeed()) })

			reference := newInstance("update-strategy-reference")
			Expect(k8sClient.Create(ctx, reference)).To(Succeed())
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, reference))).To(Succeed()) })

			By("rendering RollingUpdate while the field is unset")
			initial := waitForStrategy(instance, appsv1.RollingUpdateStatefulSetStrategyType)

			By("switching to OnDelete")
			setStrategy(instance, openclawv1alpha1.UpdateStrategyOnDelete)
			onDelete := waitForStrategy(instance, appsv1.OnDeleteStatefulSetStrategyType)
			Expect(onDelete.Spec.UpdateStrategy).To(Equal(appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}),
				"OnDelete is stored exactly as rendered, with no rollingUpdate block")
			Expect(apiequality.Semantic.DeepEqual(onDelete.Spec.Template, initial.Spec.Template)).To(BeTrue(),
				"switching the strategy must not change the pod template")

			By("changing the sidecar image under OnDelete")
			Eventually(func() error {
				current := &openclawv1alpha1.OpenClawInstance{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), current); err != nil {
					return err
				}
				current.Spec.Sidecars[0].Image = "docker.io/curlimages/curl:8.11.1"
				return k8sClient.Update(ctx, current)
			}, timeout, interval).Should(Succeed())
			Eventually(func(g Gomega) {
				sts := getSts(instance)
				var image string
				for i := range sts.Spec.Template.Spec.Containers {
					if sts.Spec.Template.Spec.Containers[i].Name == "helper" {
						image = sts.Spec.Template.Spec.Containers[i].Image
					}
				}
				g.Expect(image).To(Equal("docker.io/curlimages/curl:8.11.1"))
			}, timeout, interval).Should(Succeed())
			changed := waitForStrategy(instance, appsv1.OnDeleteStatefulSetStrategyType)

			By("switching back to RollingUpdate")
			setStrategy(instance, openclawv1alpha1.UpdateStrategyRollingUpdate)
			back := waitForStrategy(instance, appsv1.RollingUpdateStatefulSetStrategyType)
			Expect(apiequality.Semantic.DeepEqual(back.Spec.Template, changed.Spec.Template)).To(BeTrue(),
				"switching back must not change the pod template")

			By("comparing with an instance that never set the field")
			never := waitForStrategy(reference, appsv1.RollingUpdateStatefulSetStrategyType)
			Expect(back.Spec.UpdateStrategy).To(Equal(never.Spec.UpdateStrategy),
				"after switching back the stored strategy must match the default one")
			Expect(back.Spec.UpdateStrategy).To(Equal(initial.Spec.UpdateStrategy),
				"after switching back the stored strategy must match the one before the switch")
		})

		It("reports pods that run an older pod template under OnDelete only", func() {
			instance := newInstance("update-strategy-status")
			instance.Spec.Availability.UpdateStrategy = openclawv1alpha1.UpdateStrategyOnDelete
			Expect(k8sClient.Create(ctx, instance)).To(Succeed())
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, instance))).To(Succeed()) })
			waitForStrategy(instance, appsv1.OnDeleteStatefulSetStrategyType)

			By("a ready pod on an older revision")
			setStsStatus(instance, 0)
			Eventually(func() string { return stsReadyMessage(instance) }, timeout, interval).Should(
				Equal("StatefulSet is ready; 1 of 1 pods run an older pod template; with updateStrategy OnDelete they are replaced only when deleted"))

			By("the pod was deleted and came back on the current revision")
			setStsStatus(instance, 1)
			Eventually(func() string { return stsReadyMessage(instance) }, timeout, interval).Should(Equal("StatefulSet is ready"))

			By("the same older pod under RollingUpdate, where the StatefulSet controller replaces it")
			setStrategy(instance, openclawv1alpha1.UpdateStrategyRollingUpdate)
			waitForStrategy(instance, appsv1.RollingUpdateStatefulSetStrategyType)
			setStsStatus(instance, 0)
			Consistently(func() string { return stsReadyMessage(instance) }, settle, interval).Should(Equal("StatefulSet is ready"))
		})
	})
})
