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
	"encoding/json"
	"fmt"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
	"github.com/paperclipinc/openclaw-operator/internal/resources"
)

// With spec.availability.updateStrategy OnDelete, a pod template change (here
// only the image of a custom sidecar) must leave the running pod alone: same
// pod UID, gateway container not restarted. Switching back to RollingUpdate
// must then replace the pod with one that runs the new image, and under
// OnDelete again, deleting the pod by hand must roll it. A second instance
// with the default strategy gets the same sidecar change as a control and
// must be replaced right away.
var _ = Describe("StatefulSet update strategy (#665)", func() {
	const (
		oldSidecarImage = "docker.io/library/busybox:1.37"
		newSidecarImage = "docker.io/curlimages/curl:8.11.1"
		sidecarName     = "helper"
		gatewayName     = "openclaw"
		olderTemplate   = "run an older pod template"
	)

	var namespace string

	BeforeEach(func() {
		if os.Getenv("E2E_SKIP_RESOURCE_VALIDATION") == "true" {
			Skip("Skipping resource validation in minimal mode")
		}
		namespace = "test-update-strategy-" + time.Now().Format("20060102150405")
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).Should(Succeed())
	})

	AfterEach(func() {
		_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
	})

	newInstance := func(name string) *openclawv1alpha1.OpenClawInstance {
		return &openclawv1alpha1.OpenClawInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Namespace:   namespace,
				Annotations: map[string]string{"openclaw.rocks/skip-backup": "true"},
			},
			Spec: openclawv1alpha1.OpenClawInstanceSpec{
				Image: openclawv1alpha1.ImageSpec{
					Repository: "ghcr.io/openclaw/openclaw",
					Tag:        "latest",
				},
				// Two gateways run at once here: keep the requests small so
				// both schedule next to pods other specs left terminating, and
				// bound how long a replaced pod takes to go away.
				Resources: openclawv1alpha1.ResourcesSpec{
					Requests: openclawv1alpha1.ResourceList{CPU: "100m", Memory: "256Mi"},
				},
				TerminationGracePeriodSeconds: resources.Ptr(int64(30)),
				Sidecars: []corev1.Container{{
					Name:            sidecarName,
					Image:           oldSidecarImage,
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         []string{"sh", "-c", "trap 'exit 0' TERM; while true; do sleep 1; done"},
				}},
			},
		}
	}

	podKey := func(instance *openclawv1alpha1.OpenClawInstance) types.NamespacedName {
		return types.NamespacedName{Name: resources.StatefulSetName(instance) + "-0", Namespace: namespace}
	}

	stsKey := func(instance *openclawv1alpha1.OpenClawInstance) types.NamespacedName {
		return types.NamespacedName{Name: resources.StatefulSetName(instance), Namespace: namespace}
	}

	containerStatus := func(pod *corev1.Pod, name string) *corev1.ContainerStatus {
		for i := range pod.Status.ContainerStatuses {
			if pod.Status.ContainerStatuses[i].Name == name {
				return &pod.Status.ContainerStatuses[i]
			}
		}
		return nil
	}

	sidecarImage := func(spec *corev1.PodSpec) string {
		for i := range spec.Containers {
			if spec.Containers[i].Name == sidecarName {
				return spec.Containers[i].Image
			}
		}
		return ""
	}

	// readyPod waits for the instance pod, other than notUID, to be Ready
	// with its sidecar running, and returns it.
	readyPod := func(instance *openclawv1alpha1.OpenClawInstance, notUID types.UID) *corev1.Pod {
		ready := &corev1.Pod{}
		Eventually(func(g Gomega) {
			pod := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, podKey(instance), pod)).To(Succeed())
			g.Expect(pod.UID).NotTo(Equal(notUID), "waiting for the pod to be replaced")
			g.Expect(pod.DeletionTimestamp).To(BeNil(), "the pod is terminating")
			isReady := false
			for _, cond := range pod.Status.Conditions {
				if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
					isReady = true
				}
			}
			g.Expect(isReady).To(BeTrue(), "pod is not Ready (phase %s)", pod.Status.Phase)
			gateway := containerStatus(pod, gatewayName)
			g.Expect(gateway).NotTo(BeNil())
			g.Expect(gateway.State.Running).NotTo(BeNil(), "the gateway is not running")
			sidecar := containerStatus(pod, sidecarName)
			g.Expect(sidecar).NotTo(BeNil())
			g.Expect(sidecar.State.Running).NotTo(BeNil(), "the sidecar is not running")
			pod.DeepCopyInto(ready)
		}, 5*time.Minute, 3*time.Second).Should(Succeed())
		return ready
	}

	describePod := func(pod *corev1.Pod) string {
		gateway := containerStatus(pod, gatewayName)
		return fmt.Sprintf("uid=%s revision=%s gatewayStartedAt=%s gatewayRestarts=%d sidecarImage=%s",
			pod.UID, pod.Labels[appsv1.ControllerRevisionHashLabelKey],
			gateway.State.Running.StartedAt.UTC().Format(time.RFC3339), gateway.RestartCount,
			sidecarImage(&pod.Spec))
	}

	patchSpec := func(instance *openclawv1alpha1.OpenClawInstance, spec string) {
		Expect(k8sClient.Patch(ctx, instance, client.RawPatch(types.MergePatchType, []byte(`{"spec":`+spec+`}`)))).To(Succeed())
	}

	setSidecarImage := func(instance *openclawv1alpha1.OpenClawInstance, image string) {
		sidecars := append([]corev1.Container(nil), instance.Spec.Sidecars...)
		sidecars[0].Image = image
		raw, err := json.Marshal(sidecars)
		Expect(err).NotTo(HaveOccurred())
		patchSpec(instance, `{"sidecars":`+string(raw)+`}`)
	}

	stsReadyMessage := func(instance *openclawv1alpha1.OpenClawInstance) string {
		current := &openclawv1alpha1.OpenClawInstance{}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), current); err != nil {
			return ""
		}
		cond := meta.FindStatusCondition(current.Status.Conditions, openclawv1alpha1.ConditionTypeStatefulSetReady)
		if cond == nil {
			return ""
		}
		return cond.Message
	}

	It("Should keep the pod on a sidecar image change under OnDelete and replace it after switching back", func() {
		onDelete := newInstance("strategy-ondelete")
		onDelete.Spec.Availability.UpdateStrategy = openclawv1alpha1.UpdateStrategyOnDelete
		control := newInstance("strategy-default")
		Expect(k8sClient.Create(ctx, onDelete)).Should(Succeed())
		Expect(k8sClient.Create(ctx, control)).Should(Succeed())

		By("Waiting for both pods to be Ready")
		before := readyPod(onDelete, "")
		controlBefore := readyPod(control, "")
		gatewayBefore := containerStatus(before, gatewayName).DeepCopy()
		GinkgoWriter.Printf("OnDelete pod before the sidecar change: %s\n", describePod(before))
		GinkgoWriter.Printf("control pod before the sidecar change: %s\n", describePod(controlBefore))

		By("Changing only the sidecar image of both instances")
		changedAt := time.Now()
		setSidecarImage(onDelete, newSidecarImage)
		setSidecarImage(control, newSidecarImage)

		By("Waiting for the StatefulSet controller to observe the new template under OnDelete")
		// The strategy is checked after the pod checks below, so that the
		// same spec run against a builder that ignores the field fails on the
		// replaced pod itself.
		sts := &appsv1.StatefulSet{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, stsKey(onDelete), sts)).To(Succeed())
			g.Expect(sidecarImage(&sts.Spec.Template.Spec)).To(Equal(newSidecarImage))
			g.Expect(sts.Status.ObservedGeneration).To(Equal(sts.Generation))
			g.Expect(sts.Status.UpdateRevision).NotTo(Equal(before.Labels[appsv1.ControllerRevisionHashLabelKey]))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
		GinkgoWriter.Printf("OnDelete StatefulSet after the sidecar change: generation=%d observedGeneration=%d currentRevision=%s updateRevision=%s updatedReplicas=%d\n",
			sts.Generation, sts.Status.ObservedGeneration, sts.Status.CurrentRevision, sts.Status.UpdateRevision, sts.Status.UpdatedReplicas)

		By("Checking that the OnDelete pod and its gateway keep running unchanged")
		Consistently(func(g Gomega) {
			pod := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, podKey(onDelete), pod)).To(Succeed())
			g.Expect(pod.UID).To(Equal(before.UID), "the pod was replaced")
			g.Expect(pod.DeletionTimestamp).To(BeNil(), "the pod is being deleted")
			g.Expect(sidecarImage(&pod.Spec)).To(Equal(oldSidecarImage))
			gateway := containerStatus(pod, gatewayName)
			g.Expect(gateway).NotTo(BeNil())
			g.Expect(gateway.RestartCount).To(Equal(gatewayBefore.RestartCount), "the gateway restarted")
			g.Expect(gateway.State.Running).NotTo(BeNil(), "the gateway is not running")
			g.Expect(gateway.State.Running.StartedAt.Equal(&gatewayBefore.State.Running.StartedAt)).To(BeTrue(), "the gateway restarted")
		}, 20*time.Second, 2*time.Second).Should(Succeed())
		Expect(sts.Spec.UpdateStrategy).To(Equal(appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}))
		Eventually(func() string { return stsReadyMessage(onDelete) }, time.Minute, 2*time.Second).Should(ContainSubstring("1 of 1 pods " + olderTemplate))
		kept := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey(onDelete), kept)).To(Succeed())
		GinkgoWriter.Printf("OnDelete pod %s after the sidecar change: %s\n", time.Since(changedAt).Round(time.Second), describePod(kept))
		GinkgoWriter.Printf("OnDelete instance StatefulSetReady message: %q\n", stsReadyMessage(onDelete))

		By("Checking that the control pod was replaced with the new sidecar image")
		controlAfter := readyPod(control, controlBefore.UID)
		Expect(sidecarImage(&controlAfter.Spec)).To(Equal(newSidecarImage))
		GinkgoWriter.Printf("control pod %s after the sidecar change: %s\n", time.Since(changedAt).Round(time.Second), describePod(controlAfter))

		By("Switching the OnDelete instance back to RollingUpdate")
		switchedAt := time.Now()
		patchSpec(onDelete, `{"availability":{"updateStrategy":"RollingUpdate"}}`)
		after := readyPod(onDelete, before.UID)
		Expect(sidecarImage(&after.Spec)).To(Equal(newSidecarImage))
		GinkgoWriter.Printf("OnDelete instance pod %s after switching back: %s\n", time.Since(switchedAt).Round(time.Second), describePod(after))

		By("Checking that the StatefulSet finished the rollout")
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, stsKey(onDelete), sts)).To(Succeed())
			g.Expect(sts.Spec.UpdateStrategy.Type).To(Equal(appsv1.RollingUpdateStatefulSetStrategyType))
			g.Expect(sts.Status.UpdateRevision).To(Equal(after.Labels[appsv1.ControllerRevisionHashLabelKey]))
			g.Expect(sts.Status.CurrentRevision).To(Equal(sts.Status.UpdateRevision))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
		Eventually(func() string { return stsReadyMessage(onDelete) }, time.Minute, 2*time.Second).ShouldNot(ContainSubstring(olderTemplate))
		strategy, err := json.Marshal(sts.Spec.UpdateStrategy)
		Expect(err).NotTo(HaveOccurred())
		GinkgoWriter.Printf("OnDelete instance StatefulSet after switching back: updateStrategy=%s currentRevision=%s updateRevision=%s\n",
			strategy, sts.Status.CurrentRevision, sts.Status.UpdateRevision)

		By("Switching to OnDelete again, then changing the sidecar image back")
		patchSpec(onDelete, `{"availability":{"updateStrategy":"OnDelete"}}`)
		setSidecarImage(onDelete, oldSidecarImage)
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, stsKey(onDelete), sts)).To(Succeed())
			g.Expect(sts.Spec.UpdateStrategy.Type).To(Equal(appsv1.OnDeleteStatefulSetStrategyType))
			g.Expect(sidecarImage(&sts.Spec.Template.Spec)).To(Equal(oldSidecarImage))
			g.Expect(sts.Status.ObservedGeneration).To(Equal(sts.Generation))
			g.Expect(sts.Status.UpdateRevision).NotTo(Equal(after.Labels[appsv1.ControllerRevisionHashLabelKey]))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
		Eventually(func() string { return stsReadyMessage(onDelete) }, time.Minute, 2*time.Second).Should(ContainSubstring("1 of 1 pods " + olderTemplate))
		outdated := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey(onDelete), outdated)).To(Succeed())
		Expect(outdated.UID).To(Equal(after.UID), "the pod was replaced under OnDelete")

		By("Rolling the pod by deleting it")
		Expect(k8sClient.Delete(ctx, outdated)).To(Succeed())
		rolled := readyPod(onDelete, after.UID)
		Expect(sidecarImage(&rolled.Spec)).To(Equal(oldSidecarImage))
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, stsKey(onDelete), sts)).To(Succeed())
			g.Expect(rolled.Labels[appsv1.ControllerRevisionHashLabelKey]).To(Equal(sts.Status.UpdateRevision))
			g.Expect(sts.Status.UpdatedReplicas).To(Equal(int32(1)))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
		Eventually(func() string { return stsReadyMessage(onDelete) }, time.Minute, 2*time.Second).ShouldNot(ContainSubstring(olderTemplate))
		GinkgoWriter.Printf("OnDelete pod after deleting it by hand: %s; StatefulSet currentRevision=%s updateRevision=%s updatedReplicas=%d\n",
			describePod(rolled), sts.Status.CurrentRevision, sts.Status.UpdateRevision, sts.Status.UpdatedReplicas)

		By("Checking that the operator leaves the StatefulSet spec alone afterwards")
		generation := sts.Generation
		Consistently(func(g Gomega) {
			current := &appsv1.StatefulSet{}
			g.Expect(k8sClient.Get(ctx, stsKey(onDelete), current)).To(Succeed())
			g.Expect(current.Generation).To(Equal(generation))
		}, 10*time.Second, 2*time.Second).Should(Succeed())
	})
})
