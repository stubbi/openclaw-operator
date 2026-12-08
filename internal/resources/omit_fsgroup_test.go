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
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
)

func TestOmitFSGroupPodSecurityContext(t *testing.T) {
	onRoot := corev1.FSGroupChangeOnRootMismatch
	for _, tc := range []struct {
		name       string
		psc        *openclawv1alpha1.PodSecurityContextSpec
		wantFS     *int64
		wantPolicy *corev1.PodFSGroupChangePolicy
	}{
		{"default", nil, Ptr(int64(1000)), nil},
		{"explicit false keeps fsGroup and policy", &openclawv1alpha1.PodSecurityContextSpec{
			OmitFSGroup: Ptr(false), FSGroup: Ptr(int64(4000)), FSGroupChangePolicy: &onRoot,
		}, Ptr(int64(4000)), &onRoot},
		{"omitted", &openclawv1alpha1.PodSecurityContextSpec{OmitFSGroup: Ptr(true)}, nil, nil},
		{"omitted ignores fsGroup and policy", &openclawv1alpha1.PodSecurityContextSpec{
			OmitFSGroup: Ptr(true), FSGroup: Ptr(int64(4000)), FSGroupChangePolicy: &onRoot,
		}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instance := newTestInstance("omit-fsgroup")
			instance.Spec.Security.PodSecurityContext = tc.psc
			psc := BuildStatefulSet(instance, "", nil, nil, nil).Spec.Template.Spec.SecurityContext
			if !reflect.DeepEqual(psc.FSGroup, tc.wantFS) {
				t.Errorf("fsGroup = %v, want %v", ptrString(psc.FSGroup), ptrString(tc.wantFS))
			}
			if !reflect.DeepEqual(psc.FSGroupChangePolicy, tc.wantPolicy) {
				t.Errorf("fsGroupChangePolicy = %v, want %v", psc.FSGroupChangePolicy, tc.wantPolicy)
			}
			// The rest of the pod identity is unchanged.
			if psc.RunAsUser == nil || *psc.RunAsUser != 1000 || psc.RunAsGroup == nil || *psc.RunAsGroup != 1000 {
				t.Errorf("runAsUser/runAsGroup changed: %v/%v", ptrString(psc.RunAsUser), ptrString(psc.RunAsGroup))
			}
			if psc.RunAsNonRoot == nil || !*psc.RunAsNonRoot {
				t.Errorf("runAsNonRoot changed: %v", psc.RunAsNonRoot)
			}
		})
	}
}

// Opting out must not change anything else in the pod template: the data
// volume still gets its owner from init-data-owner and the main container
// still gets the sticky /tmp.
func TestOmitFSGroupChangesOnlyFSGroup(t *testing.T) {
	for _, fixOwnership := range []*bool{nil, Ptr(true), Ptr(false)} {
		base := newTestInstance("omit-fsgroup-diff")
		base.Spec.Storage.FixOwnership = fixOwnership
		base.Spec.Security.PodSecurityContext = &openclawv1alpha1.PodSecurityContextSpec{
			RunAsUser: Ptr(int64(1000)), RunAsGroup: Ptr(int64(1000)), FSGroup: Ptr(int64(1000)), RunAsNonRoot: Ptr(true),
		}
		omitted := base.DeepCopy()
		omitted.Spec.Security.PodSecurityContext.OmitFSGroup = Ptr(true)

		want := BuildStatefulSet(base, "", nil, nil, nil).Spec.Template.Spec
		got := BuildStatefulSet(omitted, "", nil, nil, nil).Spec.Template.Spec
		if got.SecurityContext.FSGroup != nil {
			t.Fatalf("fixOwnership=%v: fsGroup must be unset, got %d", ptrString(fixOwnership), *got.SecurityContext.FSGroup)
		}
		want.SecurityContext.FSGroup = nil
		if !reflect.DeepEqual(want, got) {
			t.Errorf("fixOwnership=%v: omitFSGroup changed more than the pod fsGroup", ptrString(fixOwnership))
		}
	}
}

func TestOmitFSGroupKeepsOwnershipAndTmpHelpers(t *testing.T) {
	instance := newTestInstance("omit-fsgroup-helpers")
	instance.Spec.Security.PodSecurityContext = &openclawv1alpha1.PodSecurityContextSpec{OmitFSGroup: Ptr(true)}
	initContainers := BuildStatefulSet(instance, "", nil, nil, nil).Spec.Template.Spec.InitContainers
	if len(initContainers) == 0 || initContainers[0].Name != DataOwnerInitContainerName {
		t.Fatalf("init-data-owner must stay the first init container, got %v", initContainerNames(initContainers))
	}
	found := false
	for i := range initContainers {
		if initContainers[i].Name == TmpDirInitContainerName {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing %s: %v", TmpDirInitContainerName, initContainerNames(initContainers))
	}
}

func TestDataOwnerIDs(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		podUID, podGID, ctrUID *int64
		wantUID, wantGID       int64
	}{
		{"default", nil, nil, nil, 1000, 1000},
		{"pod identity", Ptr(int64(1500)), Ptr(int64(3000)), nil, 1500, 3000},
		{"container override", Ptr(int64(1500)), Ptr(int64(3000)), Ptr(int64(2000)), 2000, 3000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instance := newTestInstance("data-owner-ids")
			if tc.podUID != nil || tc.podGID != nil {
				instance.Spec.Security.PodSecurityContext = &openclawv1alpha1.PodSecurityContextSpec{RunAsUser: tc.podUID, RunAsGroup: tc.podGID}
			}
			if tc.ctrUID != nil {
				instance.Spec.Security.ContainerSecurityContext = &openclawv1alpha1.ContainerSecurityContextSpec{RunAsUser: tc.ctrUID}
			}
			uid, gid := DataOwnerIDs(instance)
			if uid != tc.wantUID || gid != tc.wantGID {
				t.Errorf("DataOwnerIDs = %d:%d, want %d:%d", uid, gid, tc.wantUID, tc.wantGID)
			}
		})
	}
}

func TestIsFSGroupOmitted(t *testing.T) {
	instance := newTestInstance("is-fsgroup-omitted")
	if IsFSGroupOmitted(instance) {
		t.Error("nil podSecurityContext must not omit fsGroup")
	}
	instance.Spec.Security.PodSecurityContext = &openclawv1alpha1.PodSecurityContextSpec{}
	if IsFSGroupOmitted(instance) {
		t.Error("unset omitFSGroup must not omit fsGroup")
	}
	instance.Spec.Security.PodSecurityContext.OmitFSGroup = Ptr(false)
	if IsFSGroupOmitted(instance) {
		t.Error("omitFSGroup=false must not omit fsGroup")
	}
	instance.Spec.Security.PodSecurityContext.OmitFSGroup = Ptr(true)
	if !IsFSGroupOmitted(instance) {
		t.Error("omitFSGroup=true must omit fsGroup")
	}
}

func ptrString[T any](p *T) any {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func initContainerNames(cs []corev1.Container) []string {
	names := make([]string, 0, len(cs))
	for i := range cs {
		names = append(names, cs[i].Name)
	}
	return names
}
