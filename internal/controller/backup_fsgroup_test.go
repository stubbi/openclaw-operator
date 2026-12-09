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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
	"github.com/paperclipinc/openclaw-operator/internal/resources"
)

func fsGroupTestInstance(psc *openclawv1alpha1.PodSecurityContextSpec, csc *openclawv1alpha1.ContainerSecurityContextSpec) *openclawv1alpha1.OpenClawInstance {
	instance := &openclawv1alpha1.OpenClawInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "myinst", Namespace: "oc-tenant-t1"},
	}
	instance.Spec.Security.PodSecurityContext = psc
	instance.Spec.Security.ContainerSecurityContext = csc
	return instance
}

func TestBackupJobPodSecurityContextDefaultKeepsFSGroup(t *testing.T) {
	for name, instance := range map[string]*openclawv1alpha1.OpenClawInstance{
		"no pod security context": fsGroupTestInstance(nil, nil),
		"omitFSGroup unset":       fsGroupTestInstance(&openclawv1alpha1.PodSecurityContextSpec{RunAsUser: int64Ptr(1500)}, nil),
		"omitFSGroup false":       fsGroupTestInstance(&openclawv1alpha1.PodSecurityContextSpec{OmitFSGroup: resources.Ptr(false)}, nil),
	} {
		t.Run(name, func(t *testing.T) {
			sc := backupJobPodSecurityContext(instance)
			if sc.FSGroup == nil || *sc.FSGroup != 1000 || *sc.RunAsUser != 1000 || *sc.RunAsGroup != 1000 {
				t.Fatalf("backup pods must keep the historical 1000/1000/fsGroup 1000, got %+v", sc)
			}
			if sc.FSGroupChangePolicy != nil {
				t.Fatalf("no policy on the instance must mean no policy on the backup pod, got %v", *sc.FSGroupChangePolicy)
			}
		})
	}
}

// With OnRootMismatch on the instance, a backup pod without it would still
// walk the whole volume on every run.
func TestBackupJobPodSecurityContextFollowsFSGroupChangePolicy(t *testing.T) {
	policy := corev1.FSGroupChangeOnRootMismatch
	instance := fsGroupTestInstance(&openclawv1alpha1.PodSecurityContextSpec{FSGroupChangePolicy: &policy}, nil)
	sc := backupJobPodSecurityContext(instance)
	if sc.FSGroupChangePolicy == nil || *sc.FSGroupChangePolicy != corev1.FSGroupChangeOnRootMismatch {
		t.Fatalf("backup pods must follow the instance's fsGroupChangePolicy, got %v", sc.FSGroupChangePolicy)
	}
	if sc.FSGroup == nil || *sc.FSGroup != 1000 {
		t.Fatalf("fsGroup must stay 1000, got %v", sc.FSGroup)
	}
	// The returned policy must not alias the instance's field.
	*sc.FSGroupChangePolicy = corev1.FSGroupChangeAlways
	if policy != corev1.FSGroupChangeOnRootMismatch {
		t.Fatal("backup pod policy aliases the instance spec")
	}

	creds := &s3Credentials{Bucket: "b", KeyID: "k", AppKey: "a", Endpoint: "https://s3.example.invalid", Provider: "Other"}
	cron := buildBackupCronJob(instance, creds, "myinst-s3-credentials")
	if p := cron.Spec.JobTemplate.Spec.Template.Spec.SecurityContext.FSGroupChangePolicy; p == nil || *p != corev1.FSGroupChangeOnRootMismatch {
		t.Fatalf("periodic backup must follow the instance's fsGroupChangePolicy, got %v", p)
	}
}

func TestBackupJobPodSecurityContextOmittedRunsAsDataOwner(t *testing.T) {
	for _, tc := range []struct {
		name             string
		psc              *openclawv1alpha1.PodSecurityContextSpec
		csc              *openclawv1alpha1.ContainerSecurityContextSpec
		wantUID, wantGID int64
	}{
		{"defaults", &openclawv1alpha1.PodSecurityContextSpec{OmitFSGroup: resources.Ptr(true)}, nil, 1000, 1000},
		{"pod identity", &openclawv1alpha1.PodSecurityContextSpec{
			OmitFSGroup: resources.Ptr(true), RunAsUser: int64Ptr(1500), RunAsGroup: int64Ptr(3000),
		}, nil, 1500, 3000},
		{"container override", &openclawv1alpha1.PodSecurityContextSpec{
			OmitFSGroup: resources.Ptr(true), RunAsUser: int64Ptr(1500), RunAsGroup: int64Ptr(3000),
		}, &openclawv1alpha1.ContainerSecurityContextSpec{RunAsUser: int64Ptr(2000)}, 2000, 3000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := backupJobPodSecurityContext(fsGroupTestInstance(tc.psc, tc.csc))
			if sc.FSGroup != nil {
				t.Fatalf("fsGroup must be unset, got %d", *sc.FSGroup)
			}
			if sc.FSGroupChangePolicy != nil {
				t.Fatalf("fsGroupChangePolicy must be unset, got %v", *sc.FSGroupChangePolicy)
			}
			if *sc.RunAsUser != tc.wantUID || *sc.RunAsGroup != tc.wantGID {
				t.Fatalf("backup pods must run as the data owner %d:%d, got %d:%d", tc.wantUID, tc.wantGID, *sc.RunAsUser, *sc.RunAsGroup)
			}
		})
	}
}

func TestPeriodicBackupCronJobFollowsOmitFSGroup(t *testing.T) {
	creds := &s3Credentials{Bucket: "b", KeyID: "k", AppKey: "a", Endpoint: "https://s3.example.invalid", Provider: "Other"}

	def := buildBackupCronJob(fsGroupTestInstance(nil, nil), creds, "myinst-s3-credentials")
	if sc := def.Spec.JobTemplate.Spec.Template.Spec.SecurityContext; sc.FSGroup == nil || *sc.FSGroup != 1000 {
		t.Fatalf("default periodic backup must keep fsGroup 1000, got %+v", sc)
	}

	omitted := buildBackupCronJob(fsGroupTestInstance(&openclawv1alpha1.PodSecurityContextSpec{
		OmitFSGroup: resources.Ptr(true), RunAsUser: int64Ptr(1500), RunAsGroup: int64Ptr(3000),
	}, nil), creds, "myinst-s3-credentials")
	sc := omitted.Spec.JobTemplate.Spec.Template.Spec.SecurityContext
	if sc.FSGroup != nil {
		t.Fatalf("periodic backup must not set fsGroup when the instance omits it: the kubelet would walk the live volume, got %d", *sc.FSGroup)
	}
	if *sc.RunAsUser != 1500 || *sc.RunAsGroup != 3000 {
		t.Fatalf("periodic backup must run as the data owner 1500:3000, got %d:%d", *sc.RunAsUser, *sc.RunAsGroup)
	}
}

// Restore Jobs write to a volume whose root may still be owned by root (a new
// PVC is restored before init-data-owner ever runs), so they keep fsGroup.
func TestRestoreJobKeepsFSGroup(t *testing.T) {
	creds := &s3Credentials{Bucket: "b", KeyID: "k", AppKey: "a", Endpoint: "https://s3.example.invalid", Provider: "Other"}
	job := buildRcloneJob("myinst-restore", "oc-tenant-t1", "myinst-data", "backups/t/myinst/x", nil, creds, false, nil, nil, "", "myinst-s3-credentials", &openclawv1alpha1.BackupSpec{})
	if sc := job.Spec.Template.Spec.SecurityContext; sc.FSGroup == nil || *sc.FSGroup != 1000 {
		t.Fatalf("restore Job must keep fsGroup 1000, got %+v", sc)
	}
}
