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
	"fmt"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
	"github.com/paperclipinc/openclaw-operator/internal/resources"
)

// With omitFSGroup the kubelet no longer makes the persistent Chromium
// profile volume group-writable, and Chromium runs as UID 65534, not as the
// gateway UID. init-chromium-data-owner hands the volume root to it.
//
// The profile volume here is a hostPath PV of type DirectoryOrCreate, so the
// kubelet creates its root as root:root 0755, like the root of a fresh block
// volume. Without fsGroup the kubelet changes the ownership of no volume, so
// a hostPath volume behaves like any other fresh root-owned PVC here.
var _ = Describe("Omitting fsGroup with a persistent Chromium profile (#646)", func() {
	var (
		namespace string
		pvName    string
		hostDir   string
	)

	BeforeEach(func() {
		if os.Getenv("E2E_SKIP_RESOURCE_VALIDATION") == "true" {
			Skip("Skipping resource validation in minimal mode")
		}
		suffix := time.Now().Format("20060102150405")
		namespace = "test-omit-fsgroup-chromium-" + suffix
		pvName = "e2e-chromium-root-owned-" + suffix
		hostDir = "/tmp/" + pvName
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(k8sClient.Create(ctx, ns)).Should(Succeed())
	})

	AfterEach(func() {
		_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		_ = k8sClient.Delete(ctx, &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: pvName}})
	})

	// chromiumReadyPod waits for a pod of the instance, other than notUID, whose
	// chromium sidecar is Ready, and returns it.
	chromiumReadyPod := func(podName, notUID string) *corev1.Pod {
		ready := &corev1.Pod{}
		Eventually(func(g Gomega) {
			pod := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: podName, Namespace: namespace}, pod)).To(Succeed())
			g.Expect(string(pod.UID)).NotTo(Equal(notUID), "waiting for the recreated pod")
			var chromium *corev1.ContainerStatus
			for i := range pod.Status.InitContainerStatuses {
				if pod.Status.InitContainerStatuses[i].Name == "chromium" {
					chromium = &pod.Status.InitContainerStatuses[i]
				}
			}
			g.Expect(chromium).NotTo(BeNil(), "chromium has no status yet (phase %s)", pod.Status.Phase)
			last := ""
			if t := chromium.LastTerminationState.Terminated; t != nil {
				last = fmt.Sprintf(", last exit %d (%s)", t.ExitCode, t.Reason)
			}
			g.Expect(chromium.Ready).To(BeTrue(), "chromium not Ready: restarts %d%s", chromium.RestartCount, last)
			pod.DeepCopyInto(ready)
		}, 5*time.Minute, 3*time.Second).Should(Succeed())
		return ready
	}

	// expectProfileOnVolume runs a pod on the same node that checks the
	// volume root owner and that Chromium wrote something there as 65534.
	expectProfileOnVolume := func(nodeName, name string) {
		script := `set -e
owner="$(stat -c '%u:%g' /profile)"
echo "volume root: $owner $(stat -c '%a' /profile)"
test "$owner" = "65534:1000"
for f in /profile/* /profile/.[!.]*; do
  if [ -e "$f" ] && [ "$(stat -c '%u' "$f")" = 65534 ]; then
    echo "written by 65534: $f"
    exit 0
  fi
done
echo "nothing on the volume was written by 65534"
exit 1`
		checker := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: corev1.PodSpec{
				NodeName:      nodeName,
				RestartPolicy: corev1.RestartPolicyNever,
				Containers: []corev1.Container{{
					Name:            "check",
					Image:           "docker.io/library/busybox:1.37",
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         []string{"sh", "-c", script},
					SecurityContext: &corev1.SecurityContext{RunAsUser: resources.Ptr(int64(0))},
					VolumeMounts:    []corev1.VolumeMount{{Name: "profile", MountPath: "/profile", ReadOnly: true}},
				}},
				Volumes: []corev1.Volume{{
					Name: "profile",
					VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
						Path: hostDir,
						Type: resources.Ptr(corev1.HostPathDirectory),
					}},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, checker)).To(Succeed())
		Eventually(func() corev1.PodPhase {
			p := &corev1.Pod{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, p); err != nil {
				return ""
			}
			return p.Status.Phase
		}, 2*time.Minute, 2*time.Second).Should(Equal(corev1.PodSucceeded),
			"the profile volume root must be owned by 65534:1000 and hold files Chromium wrote")
	}

	It("Should hand a fresh root-owned profile volume to Chromium and keep it across pod recreation", func() {
		instanceName := "omit-fsgroup-chromium"
		storageClass := pvName

		By("Creating a fresh root-owned volume for the Chromium profile")
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: pvName},
			Spec: corev1.PersistentVolumeSpec{
				Capacity:                      corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
				StorageClassName:              storageClass,
				ClaimRef: &corev1.ObjectReference{
					Namespace: namespace,
					Name:      instanceName + "-chromium-data",
				},
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					HostPath: &corev1.HostPathVolumeSource{
						Path: hostDir,
						Type: resources.Ptr(corev1.HostPathDirectoryOrCreate),
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, pv)).To(Succeed())

		By("Creating an instance with omitFSGroup and a persistent Chromium profile on that volume")
		instance := &openclawv1alpha1.OpenClawInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      instanceName,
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
				Chromium: openclawv1alpha1.ChromiumSpec{
					Enabled: true,
					Persistence: openclawv1alpha1.ChromiumPersistenceSpec{
						Enabled:      true,
						StorageClass: &storageClass,
						Size:         "1Gi",
					},
				},
				Security: openclawv1alpha1.SecuritySpec{
					PodSecurityContext: &openclawv1alpha1.PodSecurityContextSpec{
						OmitFSGroup: resources.Ptr(true),
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, instance)).Should(Succeed())

		podName := resources.StatefulSetName(instance) + "-0"

		By("Waiting for the chromium sidecar to be Ready")
		first := chromiumReadyPod(podName, "")
		Expect(first.Spec.SecurityContext.FSGroup).To(BeNil(), "the pod must not have fsGroup")
		var ownerInit *corev1.ContainerStatus
		for i := range first.Status.InitContainerStatuses {
			if first.Status.InitContainerStatuses[i].Name == resources.ChromiumDataOwnerInitContainerName {
				ownerInit = &first.Status.InitContainerStatuses[i]
			}
		}
		Expect(ownerInit).NotTo(BeNil(), "init-chromium-data-owner must run in this pod")
		Expect(ownerInit.State.Terminated).NotTo(BeNil())
		Expect(ownerInit.State.Terminated.ExitCode).To(BeZero())

		claim := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: instanceName + "-chromium-data", Namespace: namespace}, claim)).To(Succeed())
		Expect(claim.Spec.VolumeName).To(Equal(pvName), "the profile PVC must be bound to the root-owned volume")

		By("Checking that Chromium owns the volume root and wrote its profile there")
		expectProfileOnVolume(first.Spec.NodeName, "check-first")

		By("Recreating the pod")
		Expect(k8sClient.Delete(ctx, first)).To(Succeed())
		second := chromiumReadyPod(podName, string(first.UID))

		By("Checking the volume again after the recreation")
		expectProfileOnVolume(second.Spec.NodeName, "check-second")
	})
})
