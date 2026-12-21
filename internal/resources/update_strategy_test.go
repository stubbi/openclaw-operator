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

package resources

import (
	"bytes"
	"encoding/json"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
)

// updateStrategyInstance returns an instance with a custom sidecar, the case
// that motivated OnDelete: a sidecar image change rewrites the pod template.
func updateStrategyInstance(strategy openclawv1alpha1.UpdateStrategyType) *openclawv1alpha1.OpenClawInstance {
	instance := newTestInstance("update-strategy")
	instance.Spec.Sidecars = []corev1.Container{{
		Name:    "helper",
		Image:   "docker.io/library/busybox:1.37",
		Command: []string{"sleep", "3600"},
	}}
	instance.Spec.Availability.UpdateStrategy = strategy
	return instance
}

func TestBuildStatefulSet_UpdateStrategy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		strategy openclawv1alpha1.UpdateStrategyType
		want     appsv1.StatefulSetUpdateStrategyType
	}{
		{"unset defaults to RollingUpdate", "", appsv1.RollingUpdateStatefulSetStrategyType},
		{"RollingUpdate", openclawv1alpha1.UpdateStrategyRollingUpdate, appsv1.RollingUpdateStatefulSetStrategyType},
		{"OnDelete", openclawv1alpha1.UpdateStrategyOnDelete, appsv1.OnDeleteStatefulSetStrategyType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sts := BuildStatefulSet(updateStrategyInstance(tc.strategy), "", nil, nil, nil)
			if got := sts.Spec.UpdateStrategy.Type; got != tc.want {
				t.Errorf("updateStrategy.type = %q, want %q", got, tc.want)
			}
			// The builder never sets rollingUpdate parameters; for OnDelete the
			// API server would reject them.
			if sts.Spec.UpdateStrategy.RollingUpdate != nil {
				t.Errorf("updateStrategy.rollingUpdate = %+v, want nil", sts.Spec.UpdateStrategy.RollingUpdate)
			}
		})
	}
}

// An instance that does not set the field must render exactly what it
// rendered before the field existed, so upgrading the operator rolls nothing.
func TestBuildStatefulSet_UpdateStrategyDefaultUnchanged(t *testing.T) {
	unset, err := json.Marshal(BuildStatefulSet(updateStrategyInstance(""), "gw-secret", nil, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	explicit, err := json.Marshal(BuildStatefulSet(updateStrategyInstance(openclawv1alpha1.UpdateStrategyRollingUpdate), "gw-secret", nil, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(unset, explicit) {
		t.Errorf("an explicit RollingUpdate renders differently from an unset field:\nunset:    %s\nexplicit: %s", unset, explicit)
	}
}

// The strategy is not part of the pod template or its hashes: switching it
// must not change the template, or the switch itself would roll the pod.
func TestBuildStatefulSet_UpdateStrategyLeavesTemplateAlone(t *testing.T) {
	rolling := BuildStatefulSet(updateStrategyInstance(openclawv1alpha1.UpdateStrategyRollingUpdate), "gw-secret", nil, nil, nil)
	onDelete := BuildStatefulSet(updateStrategyInstance(openclawv1alpha1.UpdateStrategyOnDelete), "gw-secret", nil, nil, nil)
	if !apiequality.Semantic.DeepEqual(rolling.Spec.Template, onDelete.Spec.Template) {
		t.Error("the pod template differs between RollingUpdate and OnDelete")
	}
	rolling.Spec.UpdateStrategy = onDelete.Spec.UpdateStrategy
	if !apiequality.Semantic.DeepEqual(rolling, onDelete) {
		t.Error("the StatefulSets differ in more than spec.updateStrategy")
	}
}

// NormalizeStatefulSet mirrors the API server defaults. For RollingUpdate it
// adds the empty rollingUpdate block, as before. OnDelete gets no defaults
// from the API server, so it must stay without a rollingUpdate block, which
// the API server would reject.
func TestNormalizeStatefulSet_UpdateStrategy(t *testing.T) {
	rolling := BuildStatefulSet(updateStrategyInstance(openclawv1alpha1.UpdateStrategyRollingUpdate), "", nil, nil, nil)
	NormalizeStatefulSet(rolling)
	if rolling.Spec.UpdateStrategy.RollingUpdate == nil {
		t.Error("RollingUpdate: rollingUpdate = nil after NormalizeStatefulSet, want the empty block")
	}

	onDelete := BuildStatefulSet(updateStrategyInstance(openclawv1alpha1.UpdateStrategyOnDelete), "", nil, nil, nil)
	NormalizeStatefulSet(onDelete)
	want := appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	if !apiequality.Semantic.DeepEqual(onDelete.Spec.UpdateStrategy, want) {
		t.Errorf("OnDelete: updateStrategy = %+v after NormalizeStatefulSet, want %+v", onDelete.Spec.UpdateStrategy, want)
	}
}

func TestIsOnDeleteUpdateStrategy(t *testing.T) {
	for strategy, want := range map[openclawv1alpha1.UpdateStrategyType]bool{
		"": false,
		openclawv1alpha1.UpdateStrategyRollingUpdate: false,
		openclawv1alpha1.UpdateStrategyOnDelete:      true,
	} {
		if got := IsOnDeleteUpdateStrategy(updateStrategyInstance(strategy)); got != want {
			t.Errorf("IsOnDeleteUpdateStrategy(%q) = %v, want %v", strategy, got, want)
		}
	}
}
