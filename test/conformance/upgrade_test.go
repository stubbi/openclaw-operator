package conformance

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// upgradeTarget is an instance that runs on the previous release before the
// operator is upgraded.
type upgradeTarget struct {
	name    string
	enforce string // pod-security.kubernetes.io/enforce label of its namespace

	ns   string
	uids map[string]types.UID
	// token is the generated gateway token. Never print it.
	token map[string][]byte
}

// Upgrade path: `make conformance-install-prior` installs the previous release,
// built from its tag. This spec creates its instances there, upgrades the chart
// to the working tree with the image in CONFORMANCE_UPGRADE_IMG (set by
// `make conformance-upgrade`), and checks that the instances keep their
// objects and data and are served by the new operator.
var _ = Describe("upgrade-path matrix", Ordered, ContinueOnFailure, func() {
	const (
		instName  = "upgrade-target"
		dataDir   = "/home/openclaw/.openclaw"
		marker    = "written-before-the-upgrade"
		envName   = "CONFORMANCE_UPGRADE"
		podName   = instName + "-0"
		container = "openclaw"
	)

	// The gateway version is pinned so that only the operator changes. It is older
	// than 2026.9 because newer ones never become Ready on a root-owned data
	// volume under operators up to 0.40.0 (#607).
	manifest := `apiVersion: openclaw.rocks/v1alpha1
kind: OpenClawInstance
metadata:
  name: ` + instName + `
spec:
  image:
    repository: ghcr.io/openclaw/openclaw
    tag: 2026.7.1
  resources:
    limits:
      cpu: "2"
      memory: 2Gi
  storage:
    persistence:
      enabled: true
      size: 1Gi
`

	targets := []*upgradeTarget{
		{name: "a namespace without Pod Security enforcement"},
		{name: "a namespace enforcing restricted", enforce: "restricted"},
	}

	exec := func(t *upgradeTarget, script string) (string, error) {
		return kubectl("exec", "-n", t.ns, podName, "-c", container, "--", "sh", "-c", script)
	}

	BeforeAll(func() {
		upgradeImage := os.Getenv("CONFORMANCE_UPGRADE_IMG")
		if upgradeImage == "" {
			Skip("upgrade-path matrix needs the previous release installed first (make conformance-install-prior, then make conformance-upgrade)")
		}
		cl := newClient()

		By("checking that an earlier operator is installed")
		priorImage := operatorImage(cl)
		Expect(priorImage).NotTo(Equal(upgradeImage), "the operator already runs the image to upgrade to, so nothing would be tested")
		GinkgoWriter.Printf("upgrading the operator from %s to %s\n", priorImage, upgradeImage)

		By("creating the instances on the earlier operator")
		for _, t := range targets {
			t.ns = freshNamespace("upgrade")
			DeferCleanup(deleteNamespace, t.ns)
			if t.enforce != "" {
				out, err := kubectl("label", "namespace", t.ns, "pod-security.kubernetes.io/enforce="+t.enforce)
				Expect(err).NotTo(HaveOccurred(), "labeling the namespace: %s", out)
			}
			out, err := kubectlApply(addNamespace(manifest, t.ns))
			Expect(err).NotTo(HaveOccurred(), "applying instance: %s", out)
		}
		for _, t := range targets {
			waitForInstanceReady(suiteCtx, cl, t.ns, instName, 5*time.Minute)
			out, err := exec(t, "echo "+marker+" > "+dataDir+"/upgrade-marker")
			Expect(err).NotTo(HaveOccurred(), "writing to the data volume: %s", out)
			t.uids, t.token = ownedObjects(cl, t.ns, instName)
		}

		By("upgrading the chart to the working tree")
		out, err := run("make", "-C", "../..", "conformance-deploy", "IMG="+upgradeImage)
		Expect(err).NotTo(HaveOccurred(), "upgrading the operator: %s", out)

		// The previous operator may still be shutting down when helm returns.
		Eventually(func(g Gomega) {
			pods := &corev1.PodList{}
			g.Expect(cl.List(suiteCtx, pods, client.InNamespace(operatorNamespace), operatorLabels)).To(Succeed())
			g.Expect(pods.Items).To(HaveLen(1))
			g.Expect(pods.Items[0].Spec.Containers[0].Image).To(Equal(upgradeImage))
		}, 2*time.Minute).Should(Succeed(), "only the new operator should be running")
	})

	for _, t := range targets {
		It("keeps an instance of the previous release running in "+t.name, func() {
			cl := newClient()

			// Only the new operator can roll out this change, so a pod that has it
			// was built from the new operator's template.
			out, err := kubectl("patch", "openclawinstance", instName, "-n", t.ns, "--type=merge",
				"-p", `{"spec":{"env":[{"name":"`+envName+`","value":"done"}]}}`)
			Expect(err).NotTo(HaveOccurred(), "changing the instance: %s", out)

			Eventually(func(g Gomega) {
				sts := &appsv1.StatefulSet{}
				g.Expect(cl.Get(suiteCtx, types.NamespacedName{Namespace: t.ns, Name: instName}, sts)).To(Succeed())
				g.Expect(sts.Status.ObservedGeneration).To(Equal(sts.Generation))
				pod := &corev1.Pod{}
				g.Expect(cl.Get(suiteCtx, types.NamespacedName{Namespace: t.ns, Name: podName}, pod)).To(Succeed())
				g.Expect(pod.Labels[appsv1.ControllerRevisionHashLabelKey]).To(Equal(sts.Status.UpdateRevision))
				g.Expect(containerEnv(pod, container)).To(HaveKeyWithValue(envName, "done"))
				g.Expect(podReady(pod)).To(BeTrue(), "pod is not Ready")
			}, 10*time.Minute).Should(Succeed(), func() string {
				return readinessDiagnostics(suiteCtx, cl, t.ns, instName) + "\n" + warningEvents(t.ns)
			})
			waitForInstanceReady(suiteCtx, cl, t.ns, instName, 2*time.Minute)

			By("checking that nothing was created again")
			uids, token := ownedObjects(cl, t.ns, instName)
			Expect(uids).To(Equal(t.uids))
			for key := range t.token {
				Expect(bytes.Equal(token[key], t.token[key])).To(BeTrue(), "the gateway token changed (key %s)", key)
			}

			By("checking the data volume")
			out, err = exec(t, "cat "+dataDir+"/upgrade-marker")
			Expect(err).NotTo(HaveOccurred(), "reading data from before the upgrade: %s", out)
			Expect(strings.TrimSpace(out)).To(HaveSuffix(marker))
			out, err = exec(t, "echo x > "+dataDir+"/upgrade-write && rm "+dataDir+"/upgrade-write")
			Expect(err).NotTo(HaveOccurred(), "writing after the upgrade: %s", out)
		})
	}
})

var operatorLabels = client.MatchingLabels{"app.kubernetes.io/name": "openclaw-operator"}

func operatorImage(c client.Client) string {
	deployments := &appsv1.DeploymentList{}
	Expect(c.List(suiteCtx, deployments, client.InNamespace(operatorNamespace), operatorLabels)).To(Succeed())
	Expect(deployments.Items).To(HaveLen(1), "expected one operator Deployment in %s", operatorNamespace)
	return deployments.Items[0].Spec.Template.Spec.Containers[0].Image
}

// ownedObjects returns the UIDs of the objects an upgrade must not replace, and
// the data of the gateway token Secret.
func ownedObjects(c client.Client, ns, name string) (uids map[string]types.UID, token map[string][]byte) {
	secret := &corev1.Secret{}
	uids = map[string]types.UID{}
	for _, owned := range []struct {
		name string
		obj  client.Object
	}{
		{name, &appsv1.StatefulSet{}},
		{name, &corev1.Service{}},
		{name + "-data", &corev1.PersistentVolumeClaim{}},
		{name + "-gateway-token", secret},
	} {
		Expect(c.Get(suiteCtx, types.NamespacedName{Namespace: ns, Name: owned.name}, owned.obj)).To(Succeed())
		uids[fmt.Sprintf("%T %s", owned.obj, owned.name)] = owned.obj.GetUID()
	}
	return uids, secret.Data
}

func containerEnv(pod *corev1.Pod, container string) map[string]string {
	env := map[string]string{}
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name != container {
			continue
		}
		for _, e := range pod.Spec.Containers[i].Env {
			env[e.Name] = e.Value
		}
	}
	return env
}

func podReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// warningEvents lists why objects in the namespace could not be created or
// started, for example a pod refused at admission.
func warningEvents(ns string) string {
	out, err := kubectl("get", "events", "-n", ns, "--field-selector=type=Warning",
		"-o=custom-columns=REASON:.reason,OBJECT:.involvedObject.name,MESSAGE:.message")
	if err != nil {
		return fmt.Sprintf("events unavailable: %v", err)
	}
	return "warning events:\n" + out
}
