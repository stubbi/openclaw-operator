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
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
)

const (
	// uncachedInstancePrefix names instances that never reach the cache of the
	// suite's SelfConfig controller.
	uncachedInstancePrefix = "uncached-"
	// staleInstancePrefix names instances whose cached copy predates
	// spec.selfConfigure.
	staleInstancePrefix = "stale-"
)

// laggingCacheClient stands in for a manager cache that has not caught up with
// the API server. The real cache lags for milliseconds and only sometimes, so
// a spec that needs the lag names its instance with one of the prefixes above.
// All other reads and writes go to the manager's client.
type laggingCacheClient struct {
	client.Client
}

func (c laggingCacheClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	instance, ok := obj.(*openclawv1alpha1.OpenClawInstance)
	if ok && strings.HasPrefix(key.Name, uncachedInstancePrefix) {
		return apierrors.NewNotFound(openclawv1alpha1.GroupVersion.WithResource("openclawinstances").GroupResource(), key.Name)
	}
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if ok && strings.HasPrefix(key.Name, staleInstancePrefix) {
		instance.Spec.SelfConfigure = openclawv1alpha1.SelfConfigureSpec{}
	}
	return nil
}

// applyFault makes the applies to one instance fail until it is lifted.
type applyFault struct {
	// err is what the controller gets.
	err error
	// lands lets the apply reach the API server although the controller gets
	// err, as when only the answer is lost.
	lands    bool
	attempts atomic.Int32
	lifted   atomic.Bool
}

// applyFaults holds the *applyFault for an instance by its types.NamespacedName.
var applyFaults sync.Map

// faultyApplyClient fails the server-side applies to instances that have an
// entry in applyFaults. Everything else goes to the wrapped client.
type faultyApplyClient struct {
	client.Client
}

func (c faultyApplyClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	v, ok := applyFaults.Load(client.ObjectKeyFromObject(obj))
	if !ok || patch.Type() != types.ApplyPatchType {
		return c.Client.Patch(ctx, obj, patch, opts...)
	}
	fault := v.(*applyFault)
	if fault.lifted.Load() {
		return c.Client.Patch(ctx, obj, patch, opts...)
	}
	if fault.lands {
		if err := c.Client.Patch(ctx, obj, patch, opts...); err != nil {
			return err
		}
	}
	fault.attempts.Add(1)
	return fault.err
}

// TestSelfConfigParentReadErrorIsNotTerminal covers a parent read that fails
// without an answer: the request must stay open and be retried.
func TestSelfConfigParentReadErrorIsNotTerminal(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := openclawv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	sc := &openclawv1alpha1.OpenClawSelfConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "req", Namespace: "default"},
		Spec:       openclawv1alpha1.OpenClawSelfConfigSpec{InstanceRef: "parent", AddSkills: []string{"some-skill"}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sc).WithStatusSubresource(sc).Build()
	unavailable := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return apierrors.NewServiceUnavailable("try again")
		},
	})
	r := &OpenClawSelfConfigReconciler{Client: c, APIReader: unavailable, Scheme: scheme, Recorder: record.NewFakeRecorder(8)}

	key := client.ObjectKeyFromObject(sc)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); !apierrors.IsServiceUnavailable(err) {
		t.Fatalf("Reconcile error = %v, want the read error so that the request is retried", err)
	}
	got := &openclawv1alpha1.OpenClawSelfConfig{}
	if err := c.Get(context.Background(), key, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != "" || got.Status.CompletionTime != nil {
		t.Errorf("status = %+v, want no phase and no completion time", got.Status)
	}
}

var _ = Describe("OpenClawSelfConfig Controller", func() {
	const (
		timeout  = 60 * time.Second
		interval = 1 * time.Second
	)

	Context("When processing a valid self-config request", func() {
		var (
			instanceName string
			ns           *corev1.Namespace
		)

		BeforeEach(func() {
			instanceName = "sc-test-" + time.Now().Format("20060102150405")
			ns = &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc-" + time.Now().Format("150405"),
				},
			}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())

			// Create parent instance with self-configure enabled
			instance := &openclawv1alpha1.OpenClawInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:      instanceName,
					Namespace: ns.Name,
				},
				Spec: openclawv1alpha1.OpenClawInstanceSpec{
					SelfConfigure: openclawv1alpha1.SelfConfigureSpec{
						Enabled: true,
						AllowedActions: []openclawv1alpha1.SelfConfigAction{
							openclawv1alpha1.SelfConfigActionSkills,
							openclawv1alpha1.SelfConfigActionEnvVars,
						},
					},
					Skills: []string{"existing-skill"},
				},
			}
			Expect(k8sClient.Create(ctx, instance)).To(Succeed())
		})

		It("should apply skill changes and transition to Applied", func() {
			sc := &openclawv1alpha1.OpenClawSelfConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "add-skill-req",
					Namespace: ns.Name,
				},
				Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
					InstanceRef: instanceName,
					AddSkills:   []string{"@anthropic/mcp-server-fetch"},
				},
			}
			Expect(k8sClient.Create(ctx, sc)).To(Succeed())

			// Wait for Applied phase
			Eventually(func() openclawv1alpha1.SelfConfigPhase {
				fetched := &openclawv1alpha1.OpenClawSelfConfig{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "add-skill-req", Namespace: ns.Name}, fetched)
				if err != nil {
					return ""
				}
				if fetched.Status.Phase == openclawv1alpha1.SelfConfigPhaseFailed {
					failure := StopTrying("self-config request reached terminal Failed phase").
						Attach("status.message", fetched.Status.Message)
					var events corev1.EventList
					if listErr := k8sClient.List(ctx, &events, client.InNamespace(ns.Name)); listErr != nil {
						failure.Attach("event list error", listErr).Now()
					}
					eventMessages := make([]string, 0, len(events.Items))
					for _, event := range events.Items {
						eventMessages = append(eventMessages, event.InvolvedObject.Name+": "+event.Reason+": "+event.Message)
					}
					failure.Attach("namespace events", eventMessages).Now()
				}
				return fetched.Status.Phase
			}, timeout, interval).Should(Equal(openclawv1alpha1.SelfConfigPhaseApplied))

			// Verify skill was added to parent instance
			instance := &openclawv1alpha1.OpenClawInstance{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: instanceName, Namespace: ns.Name}, instance)).To(Succeed())
			Expect(instance.Spec.Skills).To(ContainElement("@anthropic/mcp-server-fetch"))
			Expect(instance.Spec.Skills).To(ContainElement("existing-skill"))
		})

		It("should deny disallowed action categories", func() {
			sc := &openclawv1alpha1.OpenClawSelfConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "denied-config-req",
					Namespace: ns.Name,
				},
				Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
					InstanceRef: instanceName,
					ConfigPatch: &openclawv1alpha1.RawConfig{
						RawExtension: runtime.RawExtension{Raw: []byte(`{"key":"value"}`)},
					},
				},
			}
			Expect(k8sClient.Create(ctx, sc)).To(Succeed())

			// Wait for Denied phase (config not in allowedActions)
			Eventually(func() openclawv1alpha1.SelfConfigPhase {
				fetched := &openclawv1alpha1.OpenClawSelfConfig{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "denied-config-req", Namespace: ns.Name}, fetched)
				if err != nil {
					return ""
				}
				return fetched.Status.Phase
			}, timeout, interval).Should(Equal(openclawv1alpha1.SelfConfigPhaseDenied))
		})
	})

	Context("When self-configure is disabled", func() {
		It("should deny all requests", func() {
			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc-disabled-" + time.Now().Format("150405"),
				},
			}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())

			// Create instance without self-configure
			instance := &openclawv1alpha1.OpenClawInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "no-sc-instance",
					Namespace: ns.Name,
				},
				Spec: openclawv1alpha1.OpenClawInstanceSpec{},
			}
			Expect(k8sClient.Create(ctx, instance)).To(Succeed())

			sc := &openclawv1alpha1.OpenClawSelfConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "denied-sc-req",
					Namespace: ns.Name,
				},
				Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
					InstanceRef: "no-sc-instance",
					AddSkills:   []string{"some-skill"},
				},
			}
			Expect(k8sClient.Create(ctx, sc)).To(Succeed())

			Eventually(func() openclawv1alpha1.SelfConfigPhase {
				fetched := &openclawv1alpha1.OpenClawSelfConfig{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "denied-sc-req", Namespace: ns.Name}, fetched)
				if err != nil {
					return ""
				}
				return fetched.Status.Phase
			}, timeout, interval).Should(Equal(openclawv1alpha1.SelfConfigPhaseDenied))
		})
	})

	// Requests and instances reach the manager cache independently, so a request
	// can be reconciled before the cache has caught up with its parent.
	Context("When the manager cache lags behind the parent instance", func() {
		DescribeTable("should decide on the instance as the API server has it",
			func(instanceName string) {
				ns := &corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{GenerateName: "test-sc-lag-"},
				}
				Expect(k8sClient.Create(ctx, ns)).To(Succeed())

				instance := &openclawv1alpha1.OpenClawInstance{
					ObjectMeta: metav1.ObjectMeta{
						Name:      instanceName,
						Namespace: ns.Name,
					},
					Spec: openclawv1alpha1.OpenClawInstanceSpec{
						SelfConfigure: openclawv1alpha1.SelfConfigureSpec{
							Enabled:        true,
							AllowedActions: []openclawv1alpha1.SelfConfigAction{openclawv1alpha1.SelfConfigActionSkills},
						},
					},
				}
				Expect(k8sClient.Create(ctx, instance)).To(Succeed())

				sc := &openclawv1alpha1.OpenClawSelfConfig{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "early-req",
						Namespace: ns.Name,
					},
					Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
						InstanceRef: instanceName,
						AddSkills:   []string{"@anthropic/mcp-server-fetch"},
					},
				}
				Expect(k8sClient.Create(ctx, sc)).To(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), sc)).To(Succeed())
					g.Expect(sc.Status.Phase).NotTo(BeEmpty())
				}, timeout, interval).Should(Succeed())
				Expect(sc.Status.Phase).To(Equal(openclawv1alpha1.SelfConfigPhaseApplied), sc.Status.Message)

				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
				Expect(instance.Spec.Skills).To(ContainElement("@anthropic/mcp-server-fetch"))
			},
			Entry("the cache does not have the instance yet", uncachedInstancePrefix+"parent"),
			Entry("the cache has the instance without its selfConfigure policy", staleInstancePrefix+"parent"),
		)
	})

	Context("When the API server does not take the change", func() {
		const newSkill = "@anthropic/mcp-server-fetch"

		type changeFunc = func(*openclawv1alpha1.OpenClawInstance, *openclawv1alpha1.OpenClawSelfConfig)

		// startRequest creates an instance, its fault, and a request for it.
		startRequest := func(fault *applyFault, change changeFunc) (*openclawv1alpha1.OpenClawInstance, *openclawv1alpha1.OpenClawSelfConfig) {
			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "test-sc-apply-"},
			}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())

			instance := &openclawv1alpha1.OpenClawInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "parent",
					Namespace: ns.Name,
				},
				Spec: openclawv1alpha1.OpenClawInstanceSpec{
					Skills: []string{"existing-skill"},
					SelfConfigure: openclawv1alpha1.SelfConfigureSpec{
						Enabled: true,
						AllowedActions: []openclawv1alpha1.SelfConfigAction{
							openclawv1alpha1.SelfConfigActionSkills,
							openclawv1alpha1.SelfConfigActionEnvVars,
							openclawv1alpha1.SelfConfigActionWorkspaceFiles,
						},
					},
				},
			}
			sc := &openclawv1alpha1.OpenClawSelfConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "req",
					Namespace: ns.Name,
				},
				Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
					InstanceRef: instance.Name,
					AddSkills:   []string{newSkill},
					AddEnvVars:  []openclawv1alpha1.SelfConfigEnvVar{{Name: "MY_VAR", Value: "my-value"}},
				},
			}
			if change != nil {
				change(instance, sc)
			}
			if fault != nil {
				key := client.ObjectKeyFromObject(instance)
				applyFaults.Store(key, fault)
				DeferCleanup(func() { applyFaults.Delete(key) })
			}
			Expect(k8sClient.Create(ctx, instance)).To(Succeed())
			Expect(k8sClient.Create(ctx, sc)).To(Succeed())
			return instance, sc
		}

		// expectOpen waits for the third attempt, so that at least two
		// reconciles have finished, and checks that the request is still open.
		expectOpen := func(fault *applyFault, sc *openclawv1alpha1.OpenClawSelfConfig) {
			Eventually(fault.attempts.Load, timeout, 100*time.Millisecond).Should(BeNumerically(">=", 3), "the apply should be retried")
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), sc)).To(Succeed())
			Expect(sc.Status.Phase).To(BeEmpty(), sc.Status.Message)
			Expect(sc.Status.CompletionTime).To(BeNil())
		}

		waitForTerminal := func(sc *openclawv1alpha1.OpenClawSelfConfig) {
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), sc)).To(Succeed())
				g.Expect(sc.Status.Phase).NotTo(BeEmpty())
			}, timeout, interval).Should(Succeed())
			Expect(sc.Status.CompletionTime).NotTo(BeNil())
		}

		DescribeTable("should keep the request open and apply the change once when the API server recovers",
			func(err error, lands bool) {
				fault := &applyFault{err: err, lands: lands}
				instance, sc := startRequest(fault, nil)
				expectOpen(fault, sc)

				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
				if lands {
					Expect(instance.Spec.Skills).To(ConsistOf("existing-skill", newSkill))
				} else {
					Expect(instance.Spec.Skills).To(ConsistOf("existing-skill"))
				}
				generation := instance.Generation

				fault.lifted.Store(true)
				waitForTerminal(sc)
				Expect(sc.Status.Phase).To(Equal(openclawv1alpha1.SelfConfigPhaseApplied), sc.Status.Message)
				Expect(sc.Status.Message).To(Equal("changes applied successfully"))

				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
				Expect(instance.Spec.Skills).To(ConsistOf("existing-skill", newSkill))
				Expect(instance.Spec.Env).To(ConsistOf(corev1.EnvVar{Name: "MY_VAR", Value: "my-value"}))
				if lands {
					Expect(instance.Generation).To(Equal(generation), "a repeated apply should not change the instance")
				}
			},
			Entry("unavailable", apierrors.NewServiceUnavailable("try again"), false),
			Entry("throttling", apierrors.NewTooManyRequests("slow down", 1), false),
			Entry("no answer, not applied", fmt.Errorf("patch: %w", syscall.ECONNREFUSED), false),
			Entry("timeout, but the change was applied", apierrors.NewTimeoutError("no answer in time", 0), true),
		)

		It("should check the policy again before a retry", func() {
			fault := &applyFault{err: apierrors.NewServiceUnavailable("try again")}
			instance, sc := startRequest(fault, nil)
			expectOpen(fault, sc)

			Eventually(func() error {
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), instance); err != nil {
					return err
				}
				instance.Spec.SelfConfigure.Enabled = false
				return k8sClient.Update(ctx, instance)
			}, timeout, interval).Should(Succeed())
			fault.lifted.Store(true)

			waitForTerminal(sc)
			Expect(sc.Status.Phase).To(Equal(openclawv1alpha1.SelfConfigPhaseDenied), sc.Status.Message)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
			Expect(instance.Spec.Skills).To(ConsistOf("existing-skill"))
		})

		DescribeTable("should fail a change that the API server rejects",
			func(change changeFunc, message string) {
				instance, sc := startRequest(nil, change)
				waitForTerminal(sc)
				Expect(sc.Status.Phase).To(Equal(openclawv1alpha1.SelfConfigPhaseFailed))
				Expect(sc.Status.Message).To(And(HavePrefix("failed to apply changes: "), ContainSubstring(message)))
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
				Expect(instance.Spec.Skills).NotTo(ContainElement(newSkill))
			},
			Entry("more skills than the CRD allows", func(instance *openclawv1alpha1.OpenClawInstance, _ *openclawv1alpha1.OpenClawSelfConfig) {
				instance.Spec.Skills = nil
				for i := range 20 {
					instance.Spec.Skills = append(instance.Spec.Skills, fmt.Sprintf("skill-%d", i))
				}
			}, "spec.skills"),
			// Each object fits into etcd (1.5 MiB by default), both files together do not.
			Entry("an instance too large to store", func(instance *openclawv1alpha1.OpenClawInstance, sc *openclawv1alpha1.OpenClawSelfConfig) {
				file := strings.Repeat("x", 900*1024)
				instance.Spec.Workspace = &openclawv1alpha1.WorkspaceSpec{InitialFiles: map[string]string{"a.md": file}}
				sc.Spec.AddWorkspaceFiles = map[string]string{"b.md": file}
			}, etcdRequestTooLarge),
		)
	})

	Context("When instance does not exist", func() {
		It("should fail with instance not found", func() {
			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc-noinstance-" + time.Now().Format("150405"),
				},
			}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())

			sc := &openclawv1alpha1.OpenClawSelfConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "orphan-req",
					Namespace: ns.Name,
				},
				Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
					InstanceRef: "nonexistent",
					AddSkills:   []string{"some-skill"},
				},
			}
			Expect(k8sClient.Create(ctx, sc)).To(Succeed())

			Eventually(func() openclawv1alpha1.SelfConfigPhase {
				fetched := &openclawv1alpha1.OpenClawSelfConfig{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "orphan-req", Namespace: ns.Name}, fetched)
				if err != nil {
					return ""
				}
				return fetched.Status.Phase
			}, timeout, interval).Should(Equal(openclawv1alpha1.SelfConfigPhaseFailed))

			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), sc)).To(Succeed())
			Expect(sc.Status.Message).To(Equal(`instance "nonexistent" not found`))
		})
	})
})
