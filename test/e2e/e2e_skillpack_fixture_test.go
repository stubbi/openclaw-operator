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
	"regexp"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
)

// The skill pack specs install test/testdata/skill-packs/test-skill from GitHub,
// through the real API. CI sets E2E_SKILL_PACK_REPO and E2E_SKILL_PACK_REF to the
// repository and commit it checked out. Without them, the specs use the commit
// that last changed the pack.
const (
	testSkillPackPath    = "test/testdata/skill-packs/test-skill"
	defaultSkillPackRepo = "stubbi/openclaw-operator"
	defaultSkillPackRef  = "077dfa6b52ec71c312a1e9338788b331d2cfd27a"

	// skillPackTimeout leaves room for several attempts: the operator tries again
	// every 10 seconds until the pod is ready.
	skillPackTimeout = 2 * time.Minute
)

var (
	repositoryPattern = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)
	commitPattern     = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// skillPackReference returns the "pack:" entry for the test pack in repo at ref.
// It accepts only a full commit SHA, because a branch or tag can move.
func skillPackReference(repo, ref string) (string, error) {
	if repo == "" && ref == "" {
		repo, ref = defaultSkillPackRepo, defaultSkillPackRef
	}
	if !repositoryPattern.MatchString(repo) {
		return "", fmt.Errorf("E2E_SKILL_PACK_REPO %q is not owner/repo", repo)
	}
	if !commitPattern.MatchString(ref) {
		return "", fmt.Errorf("E2E_SKILL_PACK_REF %q is not a full commit SHA", ref)
	}
	return fmt.Sprintf("pack:%s/%s@%s", repo, testSkillPackPath, ref), nil
}

func TestSkillPackReference(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	for _, tt := range []struct {
		name, repo, ref, want string
	}{
		{"default", "", "", "pack:stubbi/openclaw-operator/" + testSkillPackPath + "@" + defaultSkillPackRef},
		{"checked out by CI", "someone/their.fork", sha, "pack:someone/their.fork/" + testSkillPackPath + "@" + sha},
		{"branch", "stubbi/openclaw-operator", "main", ""},
		{"tag", "stubbi/openclaw-operator", "v0.40.0", ""},
		{"short SHA", "stubbi/openclaw-operator", sha[:7], ""},
		{"no commit", "stubbi/openclaw-operator", "", ""},
		{"no repository", "", sha, ""},
		{"no owner", "openclaw-operator", sha, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := skillPackReference(tt.repo, tt.ref)
			if got != tt.want || (err != nil) != (tt.want == "") {
				t.Errorf("skillPackReference(%q, %q) = %q, %v; want %q", tt.repo, tt.ref, got, err, tt.want)
			}
		})
	}
}

func testSkillPack() string {
	GinkgoHelper()
	reference, err := skillPackReference(os.Getenv("E2E_SKILL_PACK_REPO"), os.Getenv("E2E_SKILL_PACK_REF"))
	Expect(err).NotTo(HaveOccurred())
	return reference
}

// waitForSkillPacks waits until the operator has installed the instance's packs.
// The other resources of an instance also exist when that failed.
func waitForSkillPacks(instance *openclawv1alpha1.OpenClawInstance) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		current := &openclawv1alpha1.OpenClawInstance{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), current)).To(Succeed())
		cond := meta.FindStatusCondition(current.Status.Conditions, openclawv1alpha1.ConditionTypeSkillPacksReady)
		g.Expect(cond).NotTo(BeNil(), "no SkillPacksReady condition yet")
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), cond.Message)
	}, skillPackTimeout, 2*time.Second).Should(Succeed(), "skill packs should be installed")
}

// reportFailedInstances writes the conditions of the instances in a namespace and
// its warning events to the output of a failed spec. Call it before the namespace
// is deleted.
func reportFailedInstances(namespace string) {
	if !CurrentSpecReport().Failed() {
		return
	}
	instances := &openclawv1alpha1.OpenClawInstanceList{}
	if err := k8sClient.List(ctx, instances, client.InNamespace(namespace)); err != nil {
		GinkgoWriter.Printf("instances of %s unavailable: %v\n", namespace, err)
	}
	for i := range instances.Items {
		for _, cond := range instances.Items[i].Status.Conditions {
			GinkgoWriter.Printf("%s: %s=%s %s: %s\n",
				instances.Items[i].Name, cond.Type, cond.Status, cond.Reason, cond.Message)
		}
	}
	events := &corev1.EventList{}
	if err := k8sClient.List(ctx, events, client.InNamespace(namespace)); err != nil {
		GinkgoWriter.Printf("events of %s unavailable: %v\n", namespace, err)
	}
	for i := range events.Items {
		if event := &events.Items[i]; event.Type == corev1.EventTypeWarning {
			GinkgoWriter.Printf("warning event (%dx) %s for %s: %s\n",
				event.Count, event.Reason, event.InvolvedObject.Name, event.Message)
		}
	}
}
