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
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
)

const (
	// SelfConfigTTL is how long completed requests are kept before auto-deletion.
	SelfConfigTTL = 1 * time.Hour
)

// OpenClawSelfConfigReconciler reconciles OpenClawSelfConfig objects
type OpenClawSelfConfigReconciler struct {
	client.Client
	// APIReader reads from the API server and bypasses the manager cache. It is
	// used for the parent instance, whose state decides a terminal phase.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Recorder  record.EventRecorder
}

//+kubebuilder:rbac:groups=openclaw.rocks,resources=openclawselfconfigs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=openclaw.rocks,resources=openclawselfconfigs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=openclaw.rocks,resources=openclawselfconfigs/finalizers,verbs=update
//+kubebuilder:rbac:groups=openclaw.rocks,resources=openclawinstances,verbs=get;patch

// Reconcile processes an OpenClawSelfConfig request.
func (r *OpenClawSelfConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Fetch the SelfConfig resource
	sc := &openclawv1alpha1.OpenClawSelfConfig{}
	if err := r.Get(ctx, req.NamespacedName, sc); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Terminal phases - check TTL for cleanup
	if sc.Status.Phase == openclawv1alpha1.SelfConfigPhaseApplied ||
		sc.Status.Phase == openclawv1alpha1.SelfConfigPhaseFailed ||
		sc.Status.Phase == openclawv1alpha1.SelfConfigPhaseDenied {
		if sc.Status.CompletionTime != nil {
			age := time.Since(sc.Status.CompletionTime.Time)
			if age >= SelfConfigTTL {
				logger.Info("deleting expired self-config request", "name", sc.Name, "age", age)
				if err := r.Delete(ctx, sc); err != nil && !apierrors.IsNotFound(err) {
					return ctrl.Result{}, err
				}
				return ctrl.Result{}, nil
			}
			// Requeue for cleanup
			return ctrl.Result{RequeueAfter: SelfConfigTTL - age}, nil
		}
		return ctrl.Result{}, nil
	}

	// Fetch the parent instance from the API server, not from the manager cache.
	// Every outcome below is terminal, and requests and instances are cached
	// independently: right after the instance was created or its policy
	// changed, the cache can still miss it or hold the previous policy.
	instance := &openclawv1alpha1.OpenClawInstance{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Name: sc.Spec.InstanceRef, Namespace: sc.Namespace}, instance); err != nil {
		if apierrors.IsNotFound(err) {
			return r.setTerminalStatus(ctx, sc, openclawv1alpha1.SelfConfigPhaseFailed,
				fmt.Sprintf("instance %q not found", sc.Spec.InstanceRef))
		}
		return ctrl.Result{}, err
	}

	// A request belongs to the instance that an earlier attempt bound it to,
	// not to whichever instance has that name now.
	if uid := boundParentUID(sc); uid != "" && uid != instance.UID {
		return r.setTerminalStatus(ctx, sc, openclawv1alpha1.SelfConfigPhaseFailed,
			fmt.Sprintf("instance %q was replaced while the request was open", sc.Spec.InstanceRef))
	}

	// Validate self-configure is enabled
	if !instance.Spec.SelfConfigure.Enabled {
		return r.setTerminalStatus(ctx, sc, openclawv1alpha1.SelfConfigPhaseDenied,
			"self-configure is not enabled on the target instance")
	}

	// Determine which actions the request uses
	requestedActions := determineActions(sc)
	if len(requestedActions) == 0 {
		return r.setTerminalStatus(ctx, sc, openclawv1alpha1.SelfConfigPhaseFailed,
			"request contains no actions")
	}

	// Check against allowed actions
	denied := checkAllowedActions(requestedActions, instance.Spec.SelfConfigure.AllowedActions)
	if len(denied) > 0 {
		msg := fmt.Sprintf("denied actions: %v", denied)
		r.Recorder.Event(instance, "Warning", "SelfConfigDenied", msg)
		return r.setTerminalStatus(ctx, sc, openclawv1alpha1.SelfConfigPhaseDenied, msg)
	}

	// Build the partial spec for SSA apply
	applySpec, err := buildApplySpec(instance, sc, requestedActions)
	if err != nil {
		logger.Error(err, "failed to build apply spec")
		return r.setTerminalStatus(ctx, sc, openclawv1alpha1.SelfConfigPhaseFailed,
			fmt.Sprintf("failed to build apply spec: %v", err))
	}

	// Bind the request to this parent before the first apply. The owner
	// reference has the parent's UID, so a retry can tell a replacement with the
	// same name from the instance whose policy was checked here. It also lets the
	// garbage collector remove the request together with the instance.
	if boundParentUID(sc) == "" {
		if err = controllerutil.SetOwnerReference(instance, sc, r.Scheme); err != nil {
			return ctrl.Result{}, fmt.Errorf("setting the owner reference: %w", err)
		}
		if err = r.Update(ctx, sc); err != nil { // reconcile-guard:allow
			return ctrl.Result{}, fmt.Errorf("binding the request to its instance: %w", err)
		}
	}

	// Apply changes using Server-Side Apply with dedicated field manager.
	// Use unstructured to preserve empty slices/maps in the JSON payload,
	// which typed objects with omitempty would drop. This ensures the field
	// manager correctly releases ownership when all items are removed.
	typedObj := &openclawv1alpha1.OpenClawInstance{
		TypeMeta: metav1.TypeMeta{
			APIVersion: openclawv1alpha1.GroupVersion.String(),
			Kind:       "OpenClawInstance",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      instance.Name,
			Namespace: instance.Namespace,
			// Without the UID, an apply creates an instance that was deleted
			// since the read, and changes one that has replaced it.
			UID: instance.UID,
		},
		Spec: *applySpec,
	}

	rawMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(typedObj)
	if err != nil {
		logger.Error(err, "failed to convert apply spec to unstructured")
		return r.setTerminalStatus(ctx, sc, openclawv1alpha1.SelfConfigPhaseFailed,
			fmt.Sprintf("failed to convert apply spec: %v", err))
	}

	applyObj := &unstructured.Unstructured{Object: rawMap}

	applyErr := r.Patch(ctx, applyObj,
		client.Apply,
		client.FieldOwner(SelfConfigFieldManager),
		client.ForceOwnership,
	)

	if applyErr != nil {
		msg := fmt.Sprintf("failed to apply changes: %v", applyErr)
		if isRetryableApplyError(applyErr) {
			// Leave the request open and let the controller back off. The apply
			// may have landed although the answer got lost; a retry is still safe,
			// because it starts over from the parent as it is then.
			r.Recorder.Event(sc, "Warning", "ApplyRetry", msg)
			return ctrl.Result{}, fmt.Errorf("applying self-config changes: %w", applyErr)
		}
		logger.Error(applyErr, "failed to apply self-config changes via SSA")
		return r.setTerminalStatus(ctx, sc, openclawv1alpha1.SelfConfigPhaseFailed, msg)
	}

	// Check post-apply state for removal attempts that SSA kept because
	// another field manager still owns the item. Inspecting the applied result
	// avoids false ownership warnings when an item was already removed (for
	// example on a retry after a lost apply response) and catches items kept
	// by shared or foreign ownership.
	var warnings []string
	if len(sc.Spec.RemoveSkills) > 0 || len(sc.Spec.RemoveEnvVars) > 0 || len(sc.Spec.RemoveWorkspaceFiles) > 0 {
		appliedInstance, err := decodeAppliedInstance(applyObj)
		if err != nil {
			logger.Error(err, "failed to decode applied instance for removal diagnostics")
		} else {
			warnings = collectSkippedRemovalWarnings(sc, appliedInstance)
			for _, msg := range warnings {
				r.Recorder.Event(instance, "Warning", "SelfConfigSkippedRemoval", msg)
			}
		}
	}

	// Emit events
	r.Recorder.Event(sc, "Normal", "Applied", "self-config request applied successfully")
	r.Recorder.Event(instance, "Normal", "SelfConfigApplied",
		fmt.Sprintf("self-config request %q applied", sc.Name))

	// Build status message including any warnings about skipped removals
	statusMsg := "changes applied successfully"
	if len(warnings) > 0 {
		statusMsg = fmt.Sprintf("changes applied with warnings: %s", strings.Join(warnings, "; "))
	}

	return r.setTerminalStatus(ctx, sc, openclawv1alpha1.SelfConfigPhaseApplied, statusMsg)
}

// setTerminalStatus updates the SelfConfig status to a terminal phase.
func (r *OpenClawSelfConfigReconciler) setTerminalStatus(
	ctx context.Context,
	sc *openclawv1alpha1.OpenClawSelfConfig,
	phase openclawv1alpha1.SelfConfigPhase,
	message string,
) (ctrl.Result, error) {
	now := metav1.Now()
	sc.Status.Phase = phase
	sc.Status.Message = message
	sc.Status.CompletionTime = &now

	if err := r.Status().Update(ctx, sc); err != nil {
		return ctrl.Result{}, err
	}

	// Requeue for TTL cleanup
	return ctrl.Result{RequeueAfter: SelfConfigTTL}, nil
}

// decodeAppliedInstance converts the unstructured SSA response into a typed
// OpenClawInstance via JSON so custom unmarshalers (such as metav1.FieldsV1)
// preserve raw managedFields bytes.
func decodeAppliedInstance(obj *unstructured.Unstructured) (*openclawv1alpha1.OpenClawInstance, error) {
	raw, err := obj.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var instance openclawv1alpha1.OpenClawInstance
	if err := json.Unmarshal(raw, &instance); err != nil {
		return nil, err
	}
	return &instance, nil
}

// collectSkippedRemovalWarnings inspects the post-apply instance and returns
// ownership warning messages for requested removals that remain on the instance
// because they are not owned by the SelfConfig field manager.
func collectSkippedRemovalWarnings(
	sc *openclawv1alpha1.OpenClawSelfConfig,
	applied *openclawv1alpha1.OpenClawInstance,
) []string {
	managedFields := applied.GetManagedFields()
	var warnings []string

	if len(sc.Spec.RemoveSkills) > 0 {
		remainingSkills := make(map[string]bool, len(applied.Spec.Skills))
		for _, s := range applied.Spec.Skills {
			remainingSkills[s] = true
		}
		ownedSkills := extractOwnedSkills(managedFields)
		for _, s := range sc.Spec.RemoveSkills {
			if !remainingSkills[s] {
				continue
			}
			if msg := checkRemovalOwnership(s, "skill", ownedSkills, func(name string) string {
				return findSkillFieldManager(managedFields, name)
			}); msg != "" {
				warnings = append(warnings, msg)
			}
		}
	}

	if len(sc.Spec.RemoveEnvVars) > 0 {
		remainingEnv := make(map[string]bool, len(applied.Spec.Env))
		for _, ev := range applied.Spec.Env {
			remainingEnv[ev.Name] = true
		}
		ownedEnv := extractOwnedEnvVars(managedFields)
		for _, name := range sc.Spec.RemoveEnvVars {
			if !remainingEnv[name] {
				continue
			}
			if msg := checkRemovalOwnership(name, "env var", ownedEnv, func(name string) string {
				return findEnvVarFieldManager(managedFields, name)
			}); msg != "" {
				warnings = append(warnings, msg)
			}
		}
	}

	if len(sc.Spec.RemoveWorkspaceFiles) > 0 {
		var remainingFiles map[string]string
		if applied.Spec.Workspace != nil {
			remainingFiles = applied.Spec.Workspace.InitialFiles
		}
		ownedFiles := extractOwnedWorkspaceFiles(managedFields)
		for _, name := range sc.Spec.RemoveWorkspaceFiles {
			if _, exists := remainingFiles[name]; !exists {
				continue
			}
			if msg := checkRemovalOwnership(name, "workspace file", ownedFiles, func(name string) string {
				return findWorkspaceFileFieldManager(managedFields, name)
			}); msg != "" {
				warnings = append(warnings, msg)
			}
		}
	}

	return warnings
}

// SetupWithManager sets up the controller with the Manager.
func (r *OpenClawSelfConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&openclawv1alpha1.OpenClawSelfConfig{}).
		Complete(r)
}
