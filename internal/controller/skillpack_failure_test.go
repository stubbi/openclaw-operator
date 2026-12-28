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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
	"github.com/paperclipinc/openclaw-operator/internal/resources"
)

// gitHub stands in for the GitHub API. It refuses every request for a repository
// of "refused-owner" and the first two for any other owner, each time with a new
// request ID. After that it serves a pack with one file.
var gitHub = fakeGitHub{requests: map[string]int{}}

type fakeGitHub struct {
	mu       sync.Mutex
	requests map[string]int // by owner
}

func startFakeGitHub() string {
	server := httptest.NewServer(&gitHub)
	DeferCleanup(server.Close)
	return server.URL
}

func (f *fakeGitHub) requestsFor(owner string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[owner]
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	owner, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/repos/"), "/")
	f.mu.Lock()
	f.requests[owner]++
	call := f.requests[owner]
	f.mu.Unlock()

	if owner == "refused-owner" || call <= 2 {
		w.Header().Set("X-GitHub-Request-Id", fmt.Sprintf("REQ-%d", call))
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusForbidden)
		return
	}
	content := "skill content"
	if strings.HasSuffix(r.URL.Path, "/skillpack.json") {
		content = `{"files": {"skills/pack/SKILL.md": "SKILL.md"}}`
	}
	_ = json.NewEncoder(w).Encode(map[string]string{
		"encoding": "base64",
		"content":  base64.StdEncoding.EncodeToString([]byte(content)),
	})
}

var _ = Describe("Skill packs that GitHub refuses", func() {
	create := func(name, owner string) *openclawv1alpha1.OpenClawInstance {
		instance := &openclawv1alpha1.OpenClawInstance{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       openclawv1alpha1.OpenClawInstanceSpec{Skills: []string{"pack:" + owner + "/repo/pack@abc123"}},
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, instance))).To(Succeed()) })
		return instance
	}
	condition := func(g Gomega, instance *openclawv1alpha1.OpenClawInstance) *metav1.Condition {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
		cond := meta.FindStatusCondition(instance.Status.Conditions, openclawv1alpha1.ConditionTypeSkillPacksReady)
		g.Expect(cond).NotTo(BeNil())
		return cond
	}

	It("reports why, without a status update on every attempt", func() {
		instance := create("skillpack-refused", "refused-owner")

		Eventually(func(g Gomega) {
			cond := condition(g, instance)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Message).To(HaveSuffix(
				"unexpected status 403 for refused-owner/repo/pack/skillpack.json (GitHub API rate limit exhausted)"))
		}, 30*time.Second, 200*time.Millisecond).Should(Succeed())

		// The operator tries again every ProvisioningRequeueAfter, because no pod
		// ever becomes ready here. The first of the two attempts awaited below has
		// written its status by the time the second one starts.
		Eventually(func(g Gomega) {
			condition(g, instance)
			before, attempts := instance.ResourceVersion, gitHub.requestsFor("refused-owner")
			g.Eventually(func() int { return gitHub.requestsFor("refused-owner") }, 3*ProvisioningRequeueAfter, 50*time.Millisecond).
				Should(BeNumerically(">=", attempts+2))
			condition(g, instance)
			g.Expect(instance.ResourceVersion).To(Equal(before), "another failed attempt changed the instance")
		}, 90*time.Second).Should(Succeed())
	})

	It("installs the pack once GitHub answers", func() {
		instance := create("skillpack-delayed", "delayed-owner")

		Eventually(func(g Gomega) {
			cond := condition(g, instance)
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), cond.Message)
			workspace := &corev1.ConfigMap{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: resources.WorkspaceConfigMapName(instance), Namespace: instance.Namespace,
			}, workspace)).To(Succeed())
			g.Expect(workspace.Data).To(HaveKeyWithValue(resources.SkillPackCMKey("skills/pack/SKILL.md"), "skill content"))
		}, 60*time.Second, 200*time.Millisecond).Should(Succeed())
		Expect(gitHub.requestsFor("delayed-owner")).To(BeNumerically(">=", 4), "two refusals, the manifest and the file")
	})
})
