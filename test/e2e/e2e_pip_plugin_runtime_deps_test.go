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
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
	"github.com/paperclipinc/openclaw-operator/internal/resources"
)

// init-pip and init-plugin-runtime-deps ran one after the other in the
// OpenClaw image. They are one init container now (#666). It first bootstraps
// pip, which never fails the start, then points
// plugin-runtime-deps/node_modules/openclaw at /app on every start, which
// fails the start on error (#462).
//
// The specs run the operator-rendered container with the real image: in probe
// pods in a namespace that enforces the restricted Pod Security Standard,
// twice on the same volume with a stale link in between, for the default
// identity and custom UIDs, and once with a symlink step that cannot succeed;
// and in an operator-managed instance that starts twice on the same PVC and
// has to become Ready both times. Both the probe pods and the instance also
// run with spec.runtimeDeps.uv and pip set to false: init-uv is gone then and
// the container prepares the data directories instead.

const pipPluginDepsLink = "/data/plugin-runtime-deps/node_modules/openclaw"

// renderPipPluginRuntimeDeps renders the StatefulSet of instance and returns
// copies of the helper, the pod security context and the tmp volume.
func renderPipPluginRuntimeDeps(instance *openclawv1alpha1.OpenClawInstance) (helper *corev1.Container, podSC *corev1.PodSecurityContext, tmp *corev1.Volume) {
	sts := resources.BuildStatefulSet(instance, "", nil, nil, nil)
	spec := &sts.Spec.Template.Spec
	for i := range spec.InitContainers {
		if spec.InitContainers[i].Name == resources.PipPluginRuntimeDepsInitContainerName {
			helper = spec.InitContainers[i].DeepCopy()
		}
	}
	ExpectWithOffset(1, helper).NotTo(BeNil(), "%s missing from the rendered StatefulSet", resources.PipPluginRuntimeDepsInitContainerName)
	for i := range spec.Volumes {
		if spec.Volumes[i].Name == "tmp" {
			tmp = spec.Volumes[i].DeepCopy()
		}
	}
	ExpectWithOffset(1, tmp).NotTo(BeNil(), "tmp volume missing from the rendered StatefulSet")
	ExpectWithOffset(1, spec.SecurityContext).NotTo(BeNil())
	return helper, spec.SecurityContext.DeepCopy(), tmp
}

// busyboxStep runs script in busybox with the helper's identity and the data
// volume at /data, like the helper sees it.
func busyboxStep(name, script string, helper *corev1.Container) corev1.Container {
	return corev1.Container{
		Name:            name,
		Image:           "docker.io/library/busybox:1.37",
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"sh", "-c", script},
		SecurityContext: helper.SecurityContext.DeepCopy(),
		VolumeMounts:    []corev1.VolumeMount{{Name: "data", MountPath: "/data"}},
	}
}

// pipProbePod runs the init containers and then app on a fresh emptyDir data
// volume and the rendered tmp volume.
func pipProbePod(namespace string, podSC *corev1.PodSecurityContext, tmp *corev1.Volume, inits []corev1.Container, app *corev1.Container) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pip-plugin-deps-probe", Namespace: namespace},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			ActiveDeadlineSeconds:        resources.Ptr(int64(600)),
			AutomountServiceAccountToken: resources.Ptr(false),
			SecurityContext:              podSC,
			InitContainers:               inits,
			Containers:                   []corev1.Container{*app},
			Volumes: []corev1.Volume{
				{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				*tmp,
			},
		},
	}
}

// enforceRestricted makes the API server admit pods in namespace only when
// they meet the restricted Pod Security Standard, as both former helpers did.
func enforceRestricted(namespace string) {
	ns := &corev1.Namespace{}
	ExpectWithOffset(1, k8sClient.Get(ctx, types.NamespacedName{Name: namespace}, ns)).To(Succeed())
	patch := client.MergeFrom(ns.DeepCopy())
	if ns.Labels == nil {
		ns.Labels = map[string]string{}
	}
	ns.Labels["pod-security.kubernetes.io/enforce"] = "restricted"
	ExpectWithOffset(1, k8sClient.Patch(ctx, ns, patch)).To(Succeed())
}

func containerLog(namespace, pod, container string) string {
	out, err := exec.Command("kubectl", "logs", "-n", namespace, pod, "-c", container).CombinedOutput()
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "kubectl logs %s -c %s: %s", pod, container, out)
	return string(out)
}

// pipStepOutcome reads what the pip step did from the helper's log.
func pipStepOutcome(log string) string {
	switch {
	case strings.Contains(log, "pip is already up to date, skipping ensurepip"):
		return "ensurepip skipped"
	case strings.Contains(log, "ensurepip unavailable, skipping"):
		return "ensurepip unavailable"
	case strings.Contains(log, "Looking in links"):
		return "ensurepip ran"
	}
	return ""
}

func initTimings(statuses []corev1.ContainerStatus) string {
	var b strings.Builder
	for i := range statuses {
		cs := &statuses[i]
		if t := cs.State.Terminated; t != nil {
			fmt.Fprintf(&b, "  %s started=%s finished=%s exit=%d\n", cs.Name,
				t.StartedAt.UTC().Format(time.RFC3339), t.FinishedAt.UTC().Format(time.RFC3339), t.ExitCode)
		} else {
			fmt.Fprintf(&b, "  %s %s\n", cs.Name, summarizeStatuses([]corev1.ContainerStatus{*cs}))
		}
	}
	return b.String()
}

var _ = Describe("init-pip-plugin-runtime-deps (#666)", func() {
	var namespace string

	BeforeEach(func() {
		if os.Getenv("E2E_SKIP_RESOURCE_VALIDATION") == "true" {
			Skip("Skipping resource validation in minimal mode")
		}
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-pip-plugin-deps-"}}
		Expect(k8sClient.Create(ctx, ns)).Should(Succeed())
		namespace = ns.Name
	})

	AfterEach(func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		_ = k8sClient.Delete(ctx, ns)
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
			},
		}
	}

	noBootstraps := openclawv1alpha1.RuntimeDepsSpec{UV: resources.Ptr(false), Pip: resources.Ptr(false)}

	DescribeTable("Should run on a fresh and on a reused volume and refresh the link on both starts",
		func(podSpec *openclawv1alpha1.PodSecurityContextSpec, containerSpec *openclawv1alpha1.ContainerSecurityContextSpec, deps openclawv1alpha1.RuntimeDepsSpec) {
			instance := newInstance("pip-probe")
			instance.Spec.RuntimeDeps = deps
			bootstraps := resources.IsPipInstallEnabled(instance)
			instance.Spec.Security.PodSecurityContext = podSpec
			instance.Spec.Security.ContainerSecurityContext = containerSpec
			helper, podSC, tmp := renderPipPluginRuntimeDeps(instance)

			wantUID := podSC.RunAsUser
			if helper.SecurityContext.RunAsUser != nil {
				wantUID = helper.SecurityContext.RunAsUser
			}
			Expect(wantUID).NotTo(BeNil())

			first := helper.DeepCopy()
			first.Name = "first-start"
			second := helper.DeepCopy()
			second.Name = "second-start"
			// What an earlier image would leave behind on the volume, and a
			// credentials file that others can read.
			stale := busyboxStep("stale-link",
				"ln -sfn /previous-image/app "+pipPluginDepsLink+" && readlink "+pipPluginDepsLink+
					" && mkdir -p /data/credentials && echo '{}' > /data/credentials/file && chmod 0644 /data/credentials/file", helper)
			script := fmt.Sprintf(`set -eu
test "$(readlink %[1]s)" = /app
test "$(stat -c %%u %[1]s)" = "%[2]d"
test "$(stat -c %%u /data/plugin-runtime-deps)" = "%[2]d"
echo "link -> $(readlink %[1]s), owner $(stat -c %%u %[1]s)"`, pipPluginDepsLink, *wantUID)
			if !bootstraps {
				script += fmt.Sprintf(`
for dir in .local/bin .cache .config skills; do test "$(stat -c %%u /data/$dir)" = "%d"; done
test "$(stat -c %%a /data/credentials/file)" = 600
echo "data directories and credentials prepared"`, *wantUID)
			}
			verify := busyboxStep("verify", script, helper)

			enforceRestricted(namespace)
			probe := pipProbePod(namespace, podSC, tmp, []corev1.Container{*first, stale, *second}, &verify)
			Expect(k8sClient.Create(ctx, probe)).Should(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: probe.Name, Namespace: namespace}, probe)).To(Succeed())
				g.Expect(probe.Status.Phase).To(Equal(corev1.PodSucceeded), "init: %s containers: %s",
					summarizeStatuses(probe.Status.InitContainerStatuses), summarizeStatuses(probe.Status.ContainerStatuses))
			}, 10*time.Minute, 3*time.Second).Should(Succeed())

			Expect(probe.Status.InitContainerStatuses).To(HaveLen(3))
			for i := range probe.Status.InitContainerStatuses {
				cs := &probe.Status.InitContainerStatuses[i]
				Expect(cs.State.Terminated).NotTo(BeNil(), "%s did not terminate", cs.Name)
				Expect(cs.State.Terminated.ExitCode).To(BeZero(), "%s failed", cs.Name)
			}
			GinkgoWriter.Printf("probe UID %d timings:\n%s", *wantUID, initTimings(probe.Status.InitContainerStatuses))
			for _, name := range []string{"first-start", "second-start"} {
				log := containerLog(namespace, probe.Name, name)
				GinkgoWriter.Printf("%s (%s):\n%s\n", name, pipStepOutcome(log), log)
				Expect(pipStepOutcome(log) != "").To(Equal(bootstraps), "%s: output of the pip step: %q", name, log)
			}
			GinkgoWriter.Print(containerLog(namespace, probe.Name, "verify"))
		},
		Entry("with the default identity", nil, nil, openclawv1alpha1.RuntimeDepsSpec{}),
		Entry("with a custom pod UID", &openclawv1alpha1.PodSecurityContextSpec{RunAsUser: resources.Ptr(int64(1500)), RunAsGroup: resources.Ptr(int64(1500))}, nil, openclawv1alpha1.RuntimeDepsSpec{}),
		Entry("with a custom gateway UID", nil, &openclawv1alpha1.ContainerSecurityContextSpec{RunAsUser: resources.Ptr(int64(2000))}, openclawv1alpha1.RuntimeDepsSpec{}),
		Entry("with the default identity, without uv and pip", nil, nil, noBootstraps),
		Entry("with a custom gateway UID, without uv and pip", nil, &openclawv1alpha1.ContainerSecurityContextSpec{RunAsUser: resources.Ptr(int64(2000))}, noBootstraps),
	)

	It("Should fail the start when the symlink step fails, after the pip step ran", func() {
		helper, podSC, tmp := renderPipPluginRuntimeDeps(newInstance("pip-probe-fail"))
		// A file where the step needs a directory: mkdir -p fails.
		seed := busyboxStep("seed-file", "echo not-a-directory > /data/plugin-runtime-deps", helper)
		never := busyboxStep("never-started", "echo started", helper)

		enforceRestricted(namespace)
		probe := pipProbePod(namespace, podSC, tmp, []corev1.Container{seed, *helper}, &never)
		Expect(k8sClient.Create(ctx, probe)).Should(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: probe.Name, Namespace: namespace}, probe)).To(Succeed())
			g.Expect(probe.Status.Phase).To(Equal(corev1.PodFailed), "init: %s containers: %s",
				summarizeStatuses(probe.Status.InitContainerStatuses), summarizeStatuses(probe.Status.ContainerStatuses))
		}, 10*time.Minute, 3*time.Second).Should(Succeed())

		var helperStatus *corev1.ContainerStatus
		for i := range probe.Status.InitContainerStatuses {
			if probe.Status.InitContainerStatuses[i].Name == resources.PipPluginRuntimeDepsInitContainerName {
				helperStatus = &probe.Status.InitContainerStatuses[i]
			}
		}
		Expect(helperStatus).NotTo(BeNil())
		Expect(helperStatus.State.Terminated).NotTo(BeNil())
		Expect(helperStatus.State.Terminated.ExitCode).NotTo(BeZero())
		for i := range probe.Status.ContainerStatuses {
			Expect(probe.Status.ContainerStatuses[i].State.Running).To(BeNil(), "the main container must not start")
			Expect(probe.Status.ContainerStatuses[i].State.Terminated).To(BeNil(), "the main container must not start")
		}
		log := containerLog(namespace, probe.Name, resources.PipPluginRuntimeDepsInitContainerName)
		GinkgoWriter.Printf("failed helper (exit %d):\n%s\n", helperStatus.State.Terminated.ExitCode, log)
		Expect(pipStepOutcome(log)).NotTo(BeEmpty(), "the pip step should run before the symlink step")
	})

	DescribeTable("Should start an instance twice on the same volume and become Ready both times", func(deps openclawv1alpha1.RuntimeDepsSpec) {
		instance := newInstance("pip-plugin-deps")
		instance.Spec.RuntimeDeps = deps
		bootstraps := resources.IsPipInstallEnabled(instance)
		instance.Spec.Storage.Persistence.Size = "1Gi"
		Expect(k8sClient.Create(ctx, instance)).Should(Succeed())
		podName := resources.StatefulSetName(instance) + "-0"

		checkStart := func(label string, previous types.UID) types.UID {
			pod := &corev1.Pod{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: podName, Namespace: namespace}, pod)).To(Succeed())
				g.Expect(pod.UID).NotTo(Equal(previous), "still the previous pod")
				ready := false
				for _, cond := range pod.Status.Conditions {
					if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
						ready = true
					}
				}
				g.Expect(ready).To(BeTrue(), "%s start: pod not Ready, phase %s init: %s containers: %s", label, pod.Status.Phase,
					summarizeStatuses(pod.Status.InitContainerStatuses), summarizeStatuses(pod.Status.ContainerStatuses))
			}, 10*time.Minute, 5*time.Second).Should(Succeed())

			var helperStatus *corev1.ContainerStatus
			hasUV := false
			for i := range pod.Status.InitContainerStatuses {
				cs := &pod.Status.InitContainerStatuses[i]
				Expect(cs.Name).NotTo(BeElementOf("init-pip", "init-plugin-runtime-deps"))
				hasUV = hasUV || cs.Name == "init-uv"
				if cs.Name == resources.PipPluginRuntimeDepsInitContainerName {
					helperStatus = cs
				}
			}
			Expect(helperStatus).NotTo(BeNil())
			Expect(helperStatus.State.Terminated).NotTo(BeNil())
			Expect(helperStatus.State.Terminated.ExitCode).To(BeZero())
			Expect(hasUV).To(Equal(bootstraps), "init-uv in the pod")

			out, err := kubectlExec(namespace, podName, "readlink", "/home/openclaw/.openclaw/plugin-runtime-deps/node_modules/openclaw")
			Expect(err).NotTo(HaveOccurred(), "readlink: %s", out)
			Expect(strings.TrimSpace(out)).To(Equal("/app"))

			log := containerLog(namespace, podName, resources.PipPluginRuntimeDepsInitContainerName)
			GinkgoWriter.Printf("%s start, pod %s, pip step: %s\n%s\ninit timings:\n%s", label, pod.UID,
				pipStepOutcome(log), log, initTimings(pod.Status.InitContainerStatuses))
			Expect(pipStepOutcome(log) != "").To(Equal(bootstraps), "output of the pip step: %q", log)

			// The gateway can write to the directories it mounts by subPath.
			out, err = kubectlExec(namespace, podName, "sh", "-c",
				"touch ~/.local/bin/.probe ~/.cache/.probe && ls ~/.local/bin")
			Expect(err).NotTo(HaveOccurred(), "writing to the data directories: %s", out)
			Expect(strings.Contains(out, "uv")).To(Equal(bootstraps), "~/.local/bin: %s", out)
			return pod.UID
		}

		firstUID := checkStart("first", "")
		By("recreating the pod on the same PVC")
		Expect(k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace}})).To(Succeed())
		checkStart("second", firstUID)

		Expect(k8sClient.Delete(ctx, instance)).Should(Succeed())
	},
		Entry("by default", openclawv1alpha1.RuntimeDepsSpec{}),
		Entry("without uv and pip", noBootstraps),
	)
})
