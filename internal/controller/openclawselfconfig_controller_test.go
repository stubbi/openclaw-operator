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
	"encoding/json"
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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

// applyFault makes the applies to one instance fail until it is lifted, or
// changes something right before the first one.
type applyFault struct {
	// err is what the controller gets. Without it, applies are passed on.
	err error
	// lands lets the apply reach the API server although the controller gets
	// err, as when only the answer is lost.
	lands bool
	// before runs once, between the controller's read of the instance and its
	// first apply.
	before     func(client.ObjectKey)
	beforeOnce sync.Once
	attempts   atomic.Int32
	lifted     atomic.Bool
}

// applyFaults holds the *applyFault for an instance by its types.NamespacedName.
var applyFaults sync.Map

// faultyApplyClient fails the server-side applies to instances that have an
// entry in applyFaults. Everything else goes to the wrapped client.
type faultyApplyClient struct {
	client.Client
}

func (c faultyApplyClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	key := client.ObjectKeyFromObject(obj)
	v, ok := applyFaults.Load(key)
	if !ok || patch.Type() != types.ApplyPatchType {
		return c.Client.Patch(ctx, obj, patch, opts...)
	}
	fault := v.(*applyFault)
	if fault.before != nil {
		fault.beforeOnce.Do(func() { fault.before(key) })
	}
	if fault.err == nil || fault.lifted.Load() {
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

func writeInstanceIntoUnstructured(t *testing.T, dst *unstructured.Unstructured, src *openclawv1alpha1.OpenClawInstance) {
	t.Helper()
	raw, err := json.Marshal(src)
	if err != nil {
		t.Fatalf("marshal instance: %v", err)
	}
	var obj map[string]interface{}
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal unstructured: %v", err)
	}
	dst.Object = obj
}

func drainRecorderEvents(rec *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case ev := <-rec.Events:
			events = append(events, ev)
		default:
			return events
		}
	}
}

func TestSelfConfigRemovalDiagnostics(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := openclawv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	const quotedOwnedSkill = `skill"with\escape`
	const quotedForeignSkill = `foreign"skill\escape`

	newParent := func(skills []string, managedFields []metav1.ManagedFieldsEntry) *openclawv1alpha1.OpenClawInstance {
		return &openclawv1alpha1.OpenClawInstance{
			TypeMeta: metav1.TypeMeta{
				APIVersion: openclawv1alpha1.GroupVersion.String(),
				Kind:       "OpenClawInstance",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:          "parent",
				Namespace:     "default",
				UID:           types.UID("parent-uid-1"),
				ManagedFields: managedFields,
			},
			Spec: openclawv1alpha1.OpenClawInstanceSpec{
				Skills: skills,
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
	}

	t.Run("owned skills including quoted and escaped remove without warnings", func(t *testing.T) {
		before := newParent(
			[]string{"@anthropic/mcp-server-fetch", quotedOwnedSkill},
			[]metav1.ManagedFieldsEntry{
				buildManagedFieldsEntry(SelfConfigFieldManager, `{
					"f:spec": {
						"f:skills": {
							"v:\"@anthropic/mcp-server-fetch\"": {},
							"v:\"skill\\\"with\\\\escape\"": {}
						}
					}
				}`),
			},
		)
		after := before.DeepCopy()
		after.Spec.Skills = nil
		after.ManagedFields = nil

		sc := &openclawv1alpha1.OpenClawSelfConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "rm-owned", Namespace: "default"},
			Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
				InstanceRef:  "parent",
				RemoveSkills: []string{"@anthropic/mcp-server-fetch", quotedOwnedSkill},
			},
		}

		base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(before, sc).WithStatusSubresource(sc).Build()
		c := interceptor.NewClient(base, interceptor.Funcs{
			Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
				writeInstanceIntoUnstructured(t, obj.(*unstructured.Unstructured), after)
				return nil
			},
		})
		rec := record.NewFakeRecorder(16)
		r := &OpenClawSelfConfigReconciler{Client: c, APIReader: base, Scheme: scheme, Recorder: rec}

		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sc)}); err != nil {
			t.Fatalf("Reconcile error: %v", err)
		}

		got := &openclawv1alpha1.OpenClawSelfConfig{}
		if err := base.Get(context.Background(), client.ObjectKeyFromObject(sc), got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != openclawv1alpha1.SelfConfigPhaseApplied {
			t.Fatalf("phase = %q, want %q", got.Status.Phase, openclawv1alpha1.SelfConfigPhaseApplied)
		}
		if got.Status.Message != "changes applied successfully" {
			t.Errorf("message = %q, want %q", got.Status.Message, "changes applied successfully")
		}
		for _, ev := range drainRecorderEvents(rec) {
			if strings.Contains(ev, "SelfConfigSkippedRemoval") {
				t.Errorf("unexpected skipped-removal warning event: %s", ev)
			}
		}
	})

	t.Run("foreign-owned skills report foreign field manager", func(t *testing.T) {
		before := newParent(
			[]string{"gitops-skill", quotedForeignSkill},
			[]metav1.ManagedFieldsEntry{
				buildManagedFieldsEntry("flux-system", `{
					"f:spec": {
						"f:skills": {
							"v:\"gitops-skill\"": {},
							"v:\"foreign\\\"skill\\\\escape\"": {}
						}
					}
				}`),
			},
		)
		after := before.DeepCopy()

		sc := &openclawv1alpha1.OpenClawSelfConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "rm-foreign", Namespace: "default"},
			Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
				InstanceRef:  "parent",
				RemoveSkills: []string{"gitops-skill", quotedForeignSkill},
			},
		}

		base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(before, sc).WithStatusSubresource(sc).Build()
		c := interceptor.NewClient(base, interceptor.Funcs{
			Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
				writeInstanceIntoUnstructured(t, obj.(*unstructured.Unstructured), after)
				return nil
			},
		})
		rec := record.NewFakeRecorder(16)
		r := &OpenClawSelfConfigReconciler{Client: c, APIReader: base, Scheme: scheme, Recorder: rec}

		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sc)}); err != nil {
			t.Fatalf("Reconcile error: %v", err)
		}

		got := &openclawv1alpha1.OpenClawSelfConfig{}
		if err := base.Get(context.Background(), client.ObjectKeyFromObject(sc), got); err != nil {
			t.Fatal(err)
		}
		want1 := `cannot remove skill "gitops-skill": managed by field manager "flux-system"`
		want2 := fmt.Sprintf(`cannot remove skill %q: managed by field manager "flux-system"`, quotedForeignSkill)
		wantMsg := "changes applied with warnings: " + want1 + "; " + want2
		if got.Status.Message != wantMsg {
			t.Errorf("message = %q, want %q", got.Status.Message, wantMsg)
		}
		var skipped int
		for _, ev := range drainRecorderEvents(rec) {
			if strings.Contains(ev, "SelfConfigSkippedRemoval") {
				skipped++
			}
		}
		if skipped != 2 {
			t.Errorf("skipped-removal warning events = %d, want 2", skipped)
		}
	})

	t.Run("update-owned skill reports not managed by selfconfig", func(t *testing.T) {
		before := newParent(
			[]string{"legacy-skill"},
			[]metav1.ManagedFieldsEntry{
				{
					Manager:   "kubectl-edit",
					Operation: metav1.ManagedFieldsOperationUpdate,
					FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:skills":{"v:\"legacy-skill\"":{}}}}`)},
				},
			},
		)
		after := before.DeepCopy()

		sc := &openclawv1alpha1.OpenClawSelfConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "rm-update-owned", Namespace: "default"},
			Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
				InstanceRef:  "parent",
				RemoveSkills: []string{"legacy-skill"},
			},
		}

		base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(before, sc).WithStatusSubresource(sc).Build()
		c := interceptor.NewClient(base, interceptor.Funcs{
			Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
				writeInstanceIntoUnstructured(t, obj.(*unstructured.Unstructured), after)
				return nil
			},
		})
		rec := record.NewFakeRecorder(16)
		r := &OpenClawSelfConfigReconciler{Client: c, APIReader: base, Scheme: scheme, Recorder: rec}

		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sc)}); err != nil {
			t.Fatalf("Reconcile error: %v", err)
		}

		got := &openclawv1alpha1.OpenClawSelfConfig{}
		if err := base.Get(context.Background(), client.ObjectKeyFromObject(sc), got); err != nil {
			t.Fatal(err)
		}
		wantMsg := `changes applied with warnings: cannot remove skill "legacy-skill": not managed by openclaw-selfconfig`
		if got.Status.Message != wantMsg {
			t.Errorf("message = %q, want %q", got.Status.Message, wantMsg)
		}
	})

	t.Run("retry after lost removal response emits no ownership conflict", func(t *testing.T) {
		current := newParent(
			[]string{"agent-skill"},
			[]metav1.ManagedFieldsEntry{
				buildManagedFieldsEntry(SelfConfigFieldManager, `{
					"f:spec": {
						"f:skills": {"v:\"agent-skill\"": {}},
						"f:env": {"k:{\"name\":\"AGENT_VAR\"}": {}},
						"f:workspace": {"f:initialFiles": {"f:notes.md": {}}}
					}
				}`),
			},
		)
		current.Spec.Env = []corev1.EnvVar{{Name: "AGENT_VAR", Value: "1"}}
		current.Spec.Workspace = &openclawv1alpha1.WorkspaceSpec{
			InitialFiles: map[string]string{"notes.md": "hello"},
		}

		sc := &openclawv1alpha1.OpenClawSelfConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "rm-lost-response", Namespace: "default"},
			Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
				InstanceRef:          "parent",
				RemoveSkills:         []string{"agent-skill"},
				RemoveEnvVars:        []string{"AGENT_VAR"},
				RemoveWorkspaceFiles: []string{"notes.md"},
			},
		}

		base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(current, sc).WithStatusSubresource(sc).Build()
		var attempts int
		serverState := current.DeepCopy()
		reader := interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if inst, ok := obj.(*openclawv1alpha1.OpenClawInstance); ok {
					serverState.DeepCopyInto(inst)
					return nil
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		})
		c := interceptor.NewClient(base, interceptor.Funcs{
			Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
				attempts++
				// First attempt lands on the API server (removing all owned items)
				// and then loses its response.
				serverState.Spec.Skills = nil
				serverState.Spec.Env = nil
				serverState.Spec.Workspace = &openclawv1alpha1.WorkspaceSpec{InitialFiles: map[string]string{}}
				serverState.ManagedFields = nil
				if attempts == 1 {
					return apierrors.NewTimeoutError("no answer in time", 0)
				}
				writeInstanceIntoUnstructured(t, obj.(*unstructured.Unstructured), serverState)
				return nil
			},
		})
		rec := record.NewFakeRecorder(16)
		r := &OpenClawSelfConfigReconciler{Client: c, APIReader: reader, Scheme: scheme, Recorder: rec}
		key := client.ObjectKeyFromObject(sc)

		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); !apierrors.IsTimeout(err) {
			t.Fatalf("attempt 1 error = %v, want timeout", err)
		}
		for _, ev := range drainRecorderEvents(rec) {
			if strings.Contains(ev, "SelfConfigSkippedRemoval") {
				t.Errorf("attempt 1 emitted unexpected skipped-removal event: %s", ev)
			}
		}

		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("attempt 2 error = %v, want nil", err)
		}
		got := &openclawv1alpha1.OpenClawSelfConfig{}
		if err := base.Get(context.Background(), key, got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != openclawv1alpha1.SelfConfigPhaseApplied {
			t.Fatalf("phase = %q, want %q", got.Status.Phase, openclawv1alpha1.SelfConfigPhaseApplied)
		}
		if got.Status.Message != "changes applied successfully" {
			t.Errorf("message = %q, want %q", got.Status.Message, "changes applied successfully")
		}
		for _, ev := range drainRecorderEvents(rec) {
			if strings.Contains(ev, "SelfConfigSkippedRemoval") {
				t.Errorf("attempt 2 emitted unexpected skipped-removal event: %s", ev)
			}
		}
	})

	t.Run("mixed owned and foreign removal warns only for the foreign skill", func(t *testing.T) {
		before := newParent(
			[]string{"agent-skill", "gitops-skill"},
			[]metav1.ManagedFieldsEntry{
				buildManagedFieldsEntry(SelfConfigFieldManager, `{
					"f:spec": {
						"f:skills": {
							"v:\"agent-skill\"": {},
							"v:\"gitops-skill\"": {}
						}
					}
				}`),
				buildManagedFieldsEntry("flux-system", `{
					"f:spec": {
						"f:skills": {
							"v:\"gitops-skill\"": {}
						}
					}
				}`),
			},
		)
		// After SSA apply, openclaw-selfconfig drops both skills: agent-skill is
		// removed, while gitops-skill remains because flux-system still owns it.
		after := before.DeepCopy()
		after.Spec.Skills = []string{"gitops-skill"}
		after.ManagedFields = []metav1.ManagedFieldsEntry{
			buildManagedFieldsEntry("flux-system", `{
				"f:spec": {
					"f:skills": {
						"v:\"gitops-skill\"": {}
					}
				}
			}`),
		}

		sc := &openclawv1alpha1.OpenClawSelfConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "rm-mixed", Namespace: "default"},
			Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
				InstanceRef:  "parent",
				RemoveSkills: []string{"agent-skill", "gitops-skill"},
			},
		}

		base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(before, sc).WithStatusSubresource(sc).Build()
		c := interceptor.NewClient(base, interceptor.Funcs{
			Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
				writeInstanceIntoUnstructured(t, obj.(*unstructured.Unstructured), after)
				return nil
			},
		})
		rec := record.NewFakeRecorder(16)
		r := &OpenClawSelfConfigReconciler{Client: c, APIReader: base, Scheme: scheme, Recorder: rec}

		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sc)}); err != nil {
			t.Fatalf("Reconcile error: %v", err)
		}

		got := &openclawv1alpha1.OpenClawSelfConfig{}
		if err := base.Get(context.Background(), client.ObjectKeyFromObject(sc), got); err != nil {
			t.Fatal(err)
		}
		wantMsg := `changes applied with warnings: cannot remove skill "gitops-skill": managed by field manager "flux-system"`
		if got.Status.Message != wantMsg {
			t.Errorf("message = %q, want %q", got.Status.Message, wantMsg)
		}
		var skipped []string
		for _, ev := range drainRecorderEvents(rec) {
			if strings.Contains(ev, "SelfConfigSkippedRemoval") {
				skipped = append(skipped, ev)
			}
		}
		if len(skipped) != 1 || !strings.Contains(skipped[0], "gitops-skill") {
			t.Errorf("skipped-removal events = %v, want single event for gitops-skill", skipped)
		}
	})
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

				parentUID := instance.UID
				Expect(boundParentUID(sc)).To(Equal(parentUID), "the request should be bound to its parent before the apply")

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
				Expect(instance.UID).To(Equal(parentUID))
				Expect(sc.OwnerReferences).To(HaveLen(1))
				Expect(boundParentUID(sc)).To(Equal(parentUID))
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

		DescribeTable("should fail the request when its parent is gone, and leave the name alone",
			func(replaced bool, applyErr error) {
				fault := &applyFault{err: applyErr}
				fault.before = func(key client.ObjectKey) {
					defer GinkgoRecover()
					parent := &openclawv1alpha1.OpenClawInstance{}
					Expect(k8sClient.Get(ctx, key, parent)).To(Succeed())
					Expect(k8sClient.Delete(ctx, parent)).To(Succeed())
					Eventually(func() bool {
						return apierrors.IsNotFound(k8sClient.Get(ctx, key, &openclawv1alpha1.OpenClawInstance{}))
					}, timeout, 100*time.Millisecond).Should(BeTrue(), "the parent should be deleted")
					if replaced {
						Expect(k8sClient.Create(ctx, &openclawv1alpha1.OpenClawInstance{
							ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
							Spec:       parent.Spec,
						})).To(Succeed())
					}
				}
				instance, sc := startRequest(fault, func(instance *openclawv1alpha1.OpenClawInstance, _ *openclawv1alpha1.OpenClawSelfConfig) {
					instance.Annotations = map[string]string{AnnotationSkipBackup: "true"}
				})
				if applyErr != nil {
					Eventually(fault.attempts.Load, timeout, 10*time.Millisecond).Should(BeNumerically(">=", 1))
					fault.lifted.Store(true)
				}

				waitForTerminal(sc)
				Expect(sc.Status.Phase).To(Equal(openclawv1alpha1.SelfConfigPhaseFailed), sc.Status.Message)
				current := &openclawv1alpha1.OpenClawInstance{}
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), current)
				if !replaced {
					Expect(sc.Status.Message).To(Equal(`instance "parent" not found`))
					Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the apply should not create the instance again")
					return
				}
				Expect(sc.Status.Message).To(Equal(`instance "parent" was replaced while the request was open`))
				Expect(err).NotTo(HaveOccurred())
				Expect(current.UID).NotTo(Equal(instance.UID))
				Expect(current.Spec.Skills).To(ConsistOf("existing-skill"))
				Expect(current.Spec.Env).To(BeEmpty())
				for _, entry := range current.ManagedFields {
					Expect(entry.Manager).NotTo(Equal(SelfConfigFieldManager))
				}
			},
			Entry("deleted before the apply", false, nil),
			Entry("replaced before the apply", true, nil),
			Entry("deleted before a retry", false, apierrors.NewServiceUnavailable("try again")),
			Entry("replaced before a retry", true, apierrors.NewServiceUnavailable("try again")),
		)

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

	Context("When removing skills and checking field ownership", func() {
		waitForApplied := func(sc *openclawv1alpha1.OpenClawSelfConfig) {
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), sc)).To(Succeed())
				g.Expect(sc.Status.Phase).NotTo(BeEmpty())
			}, timeout, interval).Should(Succeed())
			Expect(sc.Status.Phase).To(Equal(openclawv1alpha1.SelfConfigPhaseApplied), sc.Status.Message)
		}

		skippedRemovalEvents := func(namespace string) []string {
			var events corev1.EventList
			Expect(k8sClient.List(ctx, &events, client.InNamespace(namespace))).To(Succeed())
			var msgs []string
			for _, ev := range events.Items {
				if ev.Reason == "SelfConfigSkippedRemoval" {
					msgs = append(msgs, ev.Message)
				}
			}
			return msgs
		}

		It("should remove SelfConfig-owned skills including quoted and escaped names without warnings", func() {
			const (
				plainSkill   = "@anthropic/mcp-server-fetch"
				escapedSkill = `skill"with\escape`
			)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-sc-rm-owned-"}}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())

			instance := &openclawv1alpha1.OpenClawInstance{
				ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: ns.Name},
				Spec: openclawv1alpha1.OpenClawInstanceSpec{
					SelfConfigure: openclawv1alpha1.SelfConfigureSpec{
						Enabled:        true,
						AllowedActions: []openclawv1alpha1.SelfConfigAction{openclawv1alpha1.SelfConfigActionSkills},
					},
				},
			}
			Expect(k8sClient.Create(ctx, instance)).To(Succeed())

			addReq := &openclawv1alpha1.OpenClawSelfConfig{
				ObjectMeta: metav1.ObjectMeta{Name: "add-skills", Namespace: ns.Name},
				Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
					InstanceRef: instance.Name,
					AddSkills:   []string{plainSkill, escapedSkill},
				},
			}
			Expect(k8sClient.Create(ctx, addReq)).To(Succeed())
			waitForApplied(addReq)

			// Verify real API-server managedFields decode both skills.
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
			owned := extractOwnedSkills(instance.GetManagedFields())
			Expect(owned).To(HaveKeyWithValue(plainSkill, true))
			Expect(owned).To(HaveKeyWithValue(escapedSkill, true))
			Expect(findSkillFieldManager(instance.GetManagedFields(), plainSkill)).To(Equal(SelfConfigFieldManager))
			Expect(findSkillFieldManager(instance.GetManagedFields(), escapedSkill)).To(Equal(SelfConfigFieldManager))

			rmReq := &openclawv1alpha1.OpenClawSelfConfig{
				ObjectMeta: metav1.ObjectMeta{Name: "remove-skills", Namespace: ns.Name},
				Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
					InstanceRef:  instance.Name,
					RemoveSkills: []string{plainSkill, escapedSkill},
				},
			}
			Expect(k8sClient.Create(ctx, rmReq)).To(Succeed())
			waitForApplied(rmReq)
			Expect(rmReq.Status.Message).To(Equal("changes applied successfully"))

			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
			Expect(instance.Spec.Skills).To(BeEmpty())
			Expect(skippedRemovalEvents(ns.Name)).To(BeEmpty())
		})

		It("should report the foreign field manager when removing foreign-owned skills", func() {
			const (
				foreignSkill        = "gitops-skill"
				foreignEscapedSkill = `foreign"skill\escape`
			)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-sc-rm-foreign-"}}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())

			instance := &openclawv1alpha1.OpenClawInstance{
				ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: ns.Name},
				Spec: openclawv1alpha1.OpenClawInstanceSpec{
					SelfConfigure: openclawv1alpha1.SelfConfigureSpec{
						Enabled:        true,
						AllowedActions: []openclawv1alpha1.SelfConfigAction{openclawv1alpha1.SelfConfigActionSkills},
					},
				},
			}
			Expect(k8sClient.Create(ctx, instance)).To(Succeed())

			foreignPatch := &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": openclawv1alpha1.GroupVersion.String(),
					"kind":       "OpenClawInstance",
					"metadata": map[string]interface{}{
						"name":      instance.Name,
						"namespace": ns.Name,
					},
					"spec": map[string]interface{}{
						"skills": []interface{}{foreignSkill, foreignEscapedSkill},
					},
				},
			}
			Expect(k8sClient.Patch(ctx, foreignPatch, client.Apply, client.FieldOwner("flux-system"), client.ForceOwnership)).To(Succeed())

			rmReq := &openclawv1alpha1.OpenClawSelfConfig{
				ObjectMeta: metav1.ObjectMeta{Name: "remove-foreign", Namespace: ns.Name},
				Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
					InstanceRef:  instance.Name,
					RemoveSkills: []string{foreignSkill, foreignEscapedSkill},
				},
			}
			Expect(k8sClient.Create(ctx, rmReq)).To(Succeed())
			waitForApplied(rmReq)

			want1 := fmt.Sprintf("cannot remove skill %q: managed by field manager %q", foreignSkill, "flux-system")
			want2 := fmt.Sprintf("cannot remove skill %q: managed by field manager %q", foreignEscapedSkill, "flux-system")
			Expect(rmReq.Status.Message).To(Equal("changes applied with warnings: " + want1 + "; " + want2))

			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
			Expect(instance.Spec.Skills).To(ConsistOf(foreignSkill, foreignEscapedSkill))
			Eventually(func() []string { return skippedRemovalEvents(ns.Name) }, timeout, interval).Should(ConsistOf(want1, want2))
		})

		It("should not claim an ownership conflict when retrying a removal whose response was lost", func() {
			const ownedSkill = "@anthropic/mcp-server-fetch"
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-sc-rm-retry-"}}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())

			instance := &openclawv1alpha1.OpenClawInstance{
				ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: ns.Name},
				Spec: openclawv1alpha1.OpenClawInstanceSpec{
					SelfConfigure: openclawv1alpha1.SelfConfigureSpec{
						Enabled: true,
						AllowedActions: []openclawv1alpha1.SelfConfigAction{
							openclawv1alpha1.SelfConfigActionSkills,
							openclawv1alpha1.SelfConfigActionEnvVars,
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, instance)).To(Succeed())

			addReq := &openclawv1alpha1.OpenClawSelfConfig{
				ObjectMeta: metav1.ObjectMeta{Name: "add-items", Namespace: ns.Name},
				Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
					InstanceRef: instance.Name,
					AddSkills:   []string{ownedSkill},
					AddEnvVars:  []openclawv1alpha1.SelfConfigEnvVar{{Name: "RETRY_VAR", Value: "1"}},
				},
			}
			Expect(k8sClient.Create(ctx, addReq)).To(Succeed())
			waitForApplied(addReq)

			fault := &applyFault{err: apierrors.NewTimeoutError("no answer in time", 0), lands: true}
			key := client.ObjectKeyFromObject(instance)
			applyFaults.Store(key, fault)
			DeferCleanup(func() { applyFaults.Delete(key) })

			rmReq := &openclawv1alpha1.OpenClawSelfConfig{
				ObjectMeta: metav1.ObjectMeta{Name: "remove-items", Namespace: ns.Name},
				Spec: openclawv1alpha1.OpenClawSelfConfigSpec{
					InstanceRef:   instance.Name,
					RemoveSkills:  []string{ownedSkill},
					RemoveEnvVars: []string{"RETRY_VAR"},
				},
			}
			Expect(k8sClient.Create(ctx, rmReq)).To(Succeed())

			Eventually(fault.attempts.Load, timeout, 100*time.Millisecond).Should(BeNumerically(">=", 3), "the removal apply should be retried")
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
			Expect(instance.Spec.Skills).To(BeEmpty())
			Expect(instance.Spec.Env).To(BeEmpty())

			fault.lifted.Store(true)
			waitForApplied(rmReq)
			Expect(rmReq.Status.Message).To(Equal("changes applied successfully"))
			Expect(skippedRemovalEvents(ns.Name)).To(BeEmpty())
		})
	})
})
