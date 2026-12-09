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
	"strings"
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

func chromiumPersistentInstance(name string) *openclawv1alpha1.OpenClawInstance {
	instance := newTestInstance(name)
	instance.Spec.Chromium.Enabled = true
	instance.Spec.Chromium.Persistence.Enabled = true
	return instance
}

// Without fsGroup the kubelet no longer makes the Chromium profile PVC
// group-writable, so init-chromium-data-owner hands its root to the Chromium
// UID. It must render only for that combination.
func TestChromiumDataOwnerInitRendering(t *testing.T) {
	for _, tc := range []struct {
		name         string
		omit         bool
		chromium     bool
		persistence  bool
		fixOwnership *bool
		want         bool
	}{
		{"default fsGroup, persistent profile", false, true, true, nil, false},
		{"omitted, persistent profile", true, true, true, nil, true},
		{"omitted, persistent profile, fixOwnership true", true, true, true, Ptr(true), true},
		{"omitted, persistent profile, fixOwnership false", true, true, true, Ptr(false), false},
		{"omitted, emptyDir profile", true, true, false, nil, false},
		{"omitted, chromium disabled", true, false, true, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instance := newTestInstance("chromium-data-owner")
			instance.Spec.Chromium.Enabled = tc.chromium
			instance.Spec.Chromium.Persistence.Enabled = tc.persistence
			instance.Spec.Storage.FixOwnership = tc.fixOwnership
			if tc.omit {
				instance.Spec.Security.PodSecurityContext = &openclawv1alpha1.PodSecurityContextSpec{OmitFSGroup: Ptr(true)}
			}
			if got := NeedsChromiumDataOwnerInit(instance); got != tc.want {
				t.Errorf("NeedsChromiumDataOwnerInit = %v, want %v", got, tc.want)
			}
			names := initContainerNames(BuildStatefulSet(instance, "", nil, nil, nil).Spec.Template.Spec.InitContainers)
			found := false
			for i, n := range names {
				if n != ChromiumDataOwnerInitContainerName {
					continue
				}
				found = true
				if i+1 >= len(names) || names[i+1] != "chromium" {
					t.Errorf("%s must run right before the chromium sidecar, got %v", ChromiumDataOwnerInitContainerName, names)
				}
			}
			if found != tc.want {
				t.Errorf("%s rendered = %v, want %v (init containers %v)", ChromiumDataOwnerInitContainerName, found, tc.want, names)
			}
		})
	}
}

func TestChromiumDataOwnerInitContainer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		psc      *openclawv1alpha1.PodSecurityContextSpec
		wantWant string
	}{
		{"default pod GID", &openclawv1alpha1.PodSecurityContextSpec{OmitFSGroup: Ptr(true)}, `want="65534:1000"`},
		{"custom pod GID", &openclawv1alpha1.PodSecurityContextSpec{
			OmitFSGroup: Ptr(true), RunAsUser: Ptr(int64(1500)), RunAsGroup: Ptr(int64(3000)),
		}, `want="65534:3000"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instance := chromiumPersistentInstance("chromium-data-owner-ctr")
			instance.Spec.Security.PodSecurityContext = tc.psc
			sts := BuildStatefulSet(instance, "", nil, nil, nil)
			var c *corev1.Container
			for i := range sts.Spec.Template.Spec.InitContainers {
				if sts.Spec.Template.Spec.InitContainers[i].Name == ChromiumDataOwnerInitContainerName {
					c = &sts.Spec.Template.Spec.InitContainers[i]
				}
			}
			if c == nil {
				t.Fatalf("missing %s", ChromiumDataOwnerInitContainerName)
			}
			if len(c.Command) != 3 || !strings.Contains(c.Command[2], tc.wantWant) {
				t.Errorf("script must target %s, got %q", tc.wantWant, c.Command)
			}
			if !strings.Contains(c.Command[2], "chown \"$want\" /chromium-data") || strings.Contains(c.Command[2], "-R") {
				t.Errorf("script must chown only the volume root, got %q", c.Command[2])
			}
			sc := c.SecurityContext
			if sc == nil || sc.RunAsUser == nil || *sc.RunAsUser != 0 || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
				sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem || sc.Capabilities == nil ||
				!reflect.DeepEqual(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) ||
				!reflect.DeepEqual(sc.Capabilities.Add, []corev1.Capability{"CHOWN"}) {
				t.Errorf("must run as root with only CAP_CHOWN and no privilege escalation, got %+v", sc)
			}
			if c.RestartPolicy != nil {
				t.Errorf("must be a regular init container, got restartPolicy %v", *c.RestartPolicy)
			}
			want := []corev1.VolumeMount{{Name: "chromium-data", MountPath: "/chromium-data"}}
			if !reflect.DeepEqual(c.VolumeMounts, want) {
				t.Errorf("volume mounts = %+v, want %+v", c.VolumeMounts, want)
			}
			// The volume it prepares is the profile PVC Chromium writes to.
			for i := range sts.Spec.Template.Spec.Volumes {
				v := &sts.Spec.Template.Spec.Volumes[i]
				if v.Name == "chromium-data" && (v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != ChromiumPVCName(instance)) {
					t.Errorf("chromium-data must be the profile PVC, got %+v", v.VolumeSource)
				}
			}
		})
	}
}

// With a persistent Chromium profile, opting out of fsGroup changes the pod
// fsGroup and adds init-chromium-data-owner right before the chromium
// sidecar, and nothing else.
func TestOmitFSGroupWithPersistentChromiumAddsOnlyTheOwnerInit(t *testing.T) {
	base := chromiumPersistentInstance("omit-fsgroup-chromium-diff")
	base.Spec.Security.PodSecurityContext = &openclawv1alpha1.PodSecurityContextSpec{
		RunAsUser: Ptr(int64(1000)), RunAsGroup: Ptr(int64(1000)), FSGroup: Ptr(int64(1000)), RunAsNonRoot: Ptr(true),
	}
	omitted := base.DeepCopy()
	omitted.Spec.Security.PodSecurityContext.OmitFSGroup = Ptr(true)

	want := BuildStatefulSet(base, "", nil, nil, nil).Spec.Template.Spec
	got := BuildStatefulSet(omitted, "", nil, nil, nil).Spec.Template.Spec
	if got.SecurityContext.FSGroup != nil {
		t.Fatalf("fsGroup must be unset, got %d", *got.SecurityContext.FSGroup)
	}
	want.SecurityContext.FSGroup = nil

	var withoutOwner []corev1.Container
	for i := range got.InitContainers {
		if got.InitContainers[i].Name != ChromiumDataOwnerInitContainerName {
			withoutOwner = append(withoutOwner, got.InitContainers[i])
		}
	}
	if len(withoutOwner) != len(got.InitContainers)-1 {
		t.Fatalf("expected exactly one %s, got %v", ChromiumDataOwnerInitContainerName, initContainerNames(got.InitContainers))
	}
	got.InitContainers = withoutOwner
	if !reflect.DeepEqual(want, got) {
		t.Errorf("omitFSGroup with a persistent Chromium profile changed more than fsGroup and the owner init container")
	}
}

// init-data-owner and init-chromium-data-owner share one builder. The
// init-data-owner script must stay byte-identical, or every existing pod
// would be replaced on upgrade.
func TestDataOwnerInitScriptUnchanged(t *testing.T) {
	const want = `set -e
want="1000:1000"
have="$(stat -c '%u:%g' /data)"
if [ "$have" = "$want" ]; then
  echo "data volume root already owned by $want"
  exit 0
fi
chown "$want" /data
echo "data volume root ownership changed: $have -> $want"`
	initContainers := BuildStatefulSet(newTestInstance("data-owner-script"), "", nil, nil, nil).Spec.Template.Spec.InitContainers
	if len(initContainers) == 0 || initContainers[0].Name != DataOwnerInitContainerName {
		t.Fatalf("init-data-owner must be the first init container, got %v", initContainerNames(initContainers))
	}
	got := initContainers[0].Command
	if len(got) != 3 || got[0] != "sh" || got[1] != "-c" || got[2] != want {
		t.Errorf("init-data-owner command changed:\n%q\nwant\n%q", got, []string{"sh", "-c", want})
	}
}
