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
	"encoding/json"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// buildManagedFieldsEntry creates a ManagedFieldsEntry with the given manager name
// and raw JSON fields, using the Apply operation.
func buildManagedFieldsEntry(manager, fieldsJSON string) metav1.ManagedFieldsEntry {
	return metav1.ManagedFieldsEntry{
		Manager:   manager,
		Operation: metav1.ManagedFieldsOperationApply,
		FieldsV1:  &metav1.FieldsV1{Raw: []byte(fieldsJSON)},
	}
}

func TestExtractOwnedSkills(t *testing.T) {
	managedFields := []metav1.ManagedFieldsEntry{
		buildManagedFieldsEntry(SelfConfigFieldManager, `{
			"f:spec": {
				"f:skills": {
					"v:\"mcp-server-fetch\"": {},
					"v:\"mcp-server-puppeteer\"": {}
				}
			}
		}`),
		buildManagedFieldsEntry("kubectl-client-side-apply", `{
			"f:spec": {
				"f:skills": {
					"v:\"bootstrap-skill\"": {}
				}
			}
		}`),
	}

	owned := extractOwnedSkills(managedFields)
	if owned == nil {
		t.Fatal("expected non-nil owned skills")
	}
	if !owned["mcp-server-fetch"] {
		t.Error("expected mcp-server-fetch to be owned")
	}
	if !owned["mcp-server-puppeteer"] {
		t.Error("expected mcp-server-puppeteer to be owned")
	}
	if owned["bootstrap-skill"] {
		t.Error("bootstrap-skill should not be owned by selfconfig")
	}
}

func TestExtractOwnedSkills_NoSelfConfigManager(t *testing.T) {
	managedFields := []metav1.ManagedFieldsEntry{
		buildManagedFieldsEntry("kubectl", `{
			"f:spec": {
				"f:skills": {
					"v:\"some-skill\"": {}
				}
			}
		}`),
	}

	owned := extractOwnedSkills(managedFields)
	if owned != nil {
		t.Errorf("expected nil, got %v", owned)
	}
}

func TestExtractOwnedSkills_NoSkillsField(t *testing.T) {
	managedFields := []metav1.ManagedFieldsEntry{
		buildManagedFieldsEntry(SelfConfigFieldManager, `{
			"f:spec": {
				"f:config": {}
			}
		}`),
	}

	owned := extractOwnedSkills(managedFields)
	if owned != nil {
		t.Errorf("expected nil, got %v", owned)
	}
}

func TestExtractOwnedEnvVars(t *testing.T) {
	managedFields := []metav1.ManagedFieldsEntry{
		buildManagedFieldsEntry(SelfConfigFieldManager, `{
			"f:spec": {
				"f:env": {
					"k:{\"name\":\"MY_VAR\"}": {},
					"k:{\"name\":\"OTHER_VAR\"}": {}
				}
			}
		}`),
	}

	owned := extractOwnedEnvVars(managedFields)
	if owned == nil {
		t.Fatal("expected non-nil owned env vars")
	}
	if !owned["MY_VAR"] {
		t.Error("expected MY_VAR to be owned")
	}
	if !owned["OTHER_VAR"] {
		t.Error("expected OTHER_VAR to be owned")
	}
}

func TestExtractOwnedEnvVars_NoManager(t *testing.T) {
	owned := extractOwnedEnvVars(nil)
	if owned != nil {
		t.Errorf("expected nil, got %v", owned)
	}
}

func TestExtractOwnedWorkspaceFiles(t *testing.T) {
	managedFields := []metav1.ManagedFieldsEntry{
		buildManagedFieldsEntry(SelfConfigFieldManager, `{
			"f:spec": {
				"f:workspace": {
					"f:initialFiles": {
						"f:notes.md": {},
						"f:plan.txt": {}
					}
				}
			}
		}`),
	}

	owned := extractOwnedWorkspaceFiles(managedFields)
	if owned == nil {
		t.Fatal("expected non-nil owned workspace files")
	}
	if !owned["notes.md"] {
		t.Error("expected notes.md to be owned")
	}
	if !owned["plan.txt"] {
		t.Error("expected plan.txt to be owned")
	}
}

func TestExtractOwnedWorkspaceFiles_NoManager(t *testing.T) {
	owned := extractOwnedWorkspaceFiles(nil)
	if owned != nil {
		t.Errorf("expected nil, got %v", owned)
	}
}

func TestFindSkillFieldManager(t *testing.T) {
	managedFields := []metav1.ManagedFieldsEntry{
		buildManagedFieldsEntry(SelfConfigFieldManager, `{
			"f:spec": {
				"f:skills": {
					"v:\"selfconfig-skill\"": {}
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
	}

	manager := findSkillFieldManager(managedFields, "gitops-skill")
	if manager != "flux-system" {
		t.Errorf("expected flux-system, got %q", manager)
	}

	manager = findSkillFieldManager(managedFields, "selfconfig-skill")
	if manager != SelfConfigFieldManager {
		t.Errorf("expected %s, got %q", SelfConfigFieldManager, manager)
	}

	manager = findSkillFieldManager(managedFields, "unknown-skill")
	if manager != "" {
		t.Errorf("expected empty, got %q", manager)
	}
}

func TestFindEnvVarFieldManager(t *testing.T) {
	managedFields := []metav1.ManagedFieldsEntry{
		buildManagedFieldsEntry("argocd", `{
			"f:spec": {
				"f:env": {
					"k:{\"name\":\"ARGO_VAR\"}": {}
				}
			}
		}`),
		buildManagedFieldsEntry(SelfConfigFieldManager, `{
			"f:spec": {
				"f:env": {
					"k:{\"name\":\"SELF_VAR\"}": {}
				}
			}
		}`),
	}

	manager := findEnvVarFieldManager(managedFields, "ARGO_VAR")
	if manager != "argocd" {
		t.Errorf("expected argocd, got %q", manager)
	}

	manager = findEnvVarFieldManager(managedFields, "SELF_VAR")
	if manager != SelfConfigFieldManager {
		t.Errorf("expected %s, got %q", SelfConfigFieldManager, manager)
	}

	manager = findEnvVarFieldManager(managedFields, "UNKNOWN")
	if manager != "" {
		t.Errorf("expected empty, got %q", manager)
	}
}

func TestFindWorkspaceFileFieldManager(t *testing.T) {
	managedFields := []metav1.ManagedFieldsEntry{
		buildManagedFieldsEntry("flux-system", `{
			"f:spec": {
				"f:workspace": {
					"f:initialFiles": {
						"f:gitops-file.md": {}
					}
				}
			}
		}`),
		buildManagedFieldsEntry(SelfConfigFieldManager, `{
			"f:spec": {
				"f:workspace": {
					"f:initialFiles": {
						"f:agent-file.md": {}
					}
				}
			}
		}`),
	}

	manager := findWorkspaceFileFieldManager(managedFields, "gitops-file.md")
	if manager != "flux-system" {
		t.Errorf("expected flux-system, got %q", manager)
	}

	manager = findWorkspaceFileFieldManager(managedFields, "agent-file.md")
	if manager != SelfConfigFieldManager {
		t.Errorf("expected %s, got %q", SelfConfigFieldManager, manager)
	}

	manager = findWorkspaceFileFieldManager(managedFields, "unknown.md")
	if manager != "" {
		t.Errorf("expected empty, got %q", manager)
	}
}

func TestFindFieldManagerByKey_SkipsUpdateEntries(t *testing.T) {
	managedFields := []metav1.ManagedFieldsEntry{
		{
			Manager:   "kubectl-edit",
			Operation: metav1.ManagedFieldsOperationUpdate,
			FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:skills":{"v:\"update-skill\"":{}}}}`)},
		},
		buildManagedFieldsEntry("flux-system", `{"f:spec":{"f:skills":{"v:\"apply-skill\"":{}}}}`),
	}

	manager := findSkillFieldManager(managedFields, "update-skill")
	if manager != "" {
		t.Errorf("expected empty (Update entry should be skipped), got %q", manager)
	}

	manager = findSkillFieldManager(managedFields, "apply-skill")
	if manager != "flux-system" {
		t.Errorf("expected flux-system, got %q", manager)
	}
}

// TestFindSkillFieldManager_QuotedSetKeys verifies skill ownership lookups against
// managedFields in the shape the API server actually writes: SSA set keys for string
// items are JSON-encoded, e.g. v:"skill-name".
func TestFindSkillFieldManager_QuotedSetKeys(t *testing.T) {
	// Realistic managedFields as returned by the API server for an instance that
	// selfconfig applied skills to, plus a foreign Apply manager and a kubectl Update entry.
	serverManagedFields := []metav1.ManagedFieldsEntry{
		{
			Manager:   "kubectl-edit",
			Operation: metav1.ManagedFieldsOperationUpdate,
			FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:skills":{"v:\"edited-by-hand\"":{}}}}`)},
		},
		{
			Manager:   SelfConfigFieldManager,
			Operation: metav1.ManagedFieldsOperationApply,
			FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:skills":{` +
				`"v:\"mcp-server-fetch\"":{},` +
				`"v:\"mcp-server-puppeteer\"":{}` +
				`}}}`)},
		},
		{
			Manager:   "flux-system",
			Operation: metav1.ManagedFieldsOperationApply,
			FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:skills":{` +
				`"v:\"gitops-skill\"":{}` +
				`}}}`)},
		},
	}

	t.Run("owned skill is found under selfconfig with quoted key", func(t *testing.T) {
		if got := findSkillFieldManager(serverManagedFields, "mcp-server-fetch"); got != SelfConfigFieldManager {
			t.Errorf("expected %s, got %q", SelfConfigFieldManager, got)
		}
	})

	t.Run("owned skills extracted from quoted keys", func(t *testing.T) {
		owned := extractOwnedSkills(serverManagedFields)
		if !owned["mcp-server-fetch"] || !owned["mcp-server-puppeteer"] {
			t.Errorf("expected selfconfig-owned skills, got %v", owned)
		}
		if owned["gitops-skill"] {
			t.Error("gitops-skill is foreign-owned and must not be reported as owned by selfconfig")
		}
		if owned["edited-by-hand"] {
			t.Error("Update-operation entries must not be reported as owned by selfconfig")
		}
	})

	t.Run("foreign-owned skill reports its real manager", func(t *testing.T) {
		if got := findSkillFieldManager(serverManagedFields, "gitops-skill"); got != "flux-system" {
			t.Errorf("expected flux-system, got %q", got)
		}
	})

	t.Run("successful removal leaves no owner and no conflict", func(t *testing.T) {
		// After SSA removes a skill, its set key is gone from every Apply entry.
		// A retry after a lost response sees exactly this state, and the lookup
		// must not claim any manager owns the skill.
		afterRemoval := []metav1.ManagedFieldsEntry{
			{
				Manager:   SelfConfigFieldManager,
				Operation: metav1.ManagedFieldsOperationApply,
				FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:skills":{` +
					`"v:\"mcp-server-puppeteer\"":{}` +
					`}}}`)},
			},
		}
		if got := findSkillFieldManager(afterRemoval, "mcp-server-fetch"); got != "" {
			t.Errorf("expected no owner for removed skill, got %q", got)
		}
		if owned := extractOwnedSkills(afterRemoval); owned["mcp-server-fetch"] {
			t.Error("removed skill must not be reported as owned by selfconfig")
		}
	})

	// Escaped names: the set key is the JSON encoding of the skill name, so the
	// expected key below is what the API server writes for each name.
	escapedTests := []struct {
		name   string
		skill  string
		setKey string
	}{
		{"embedded double quote", `skill "quoted"`, `"skill \"quoted\""`},
		{"embedded backslash", `back\slash`, `"back\\slash"`},
		{"quote and backslash", `a\"b`, `"a\\\"b"`},
		{"html-sensitive characters", `a<b>&c`, `"a\u003cb\u003e\u0026c"`},
	}

	for _, tt := range escapedTests {
		t.Run("escaped name: "+tt.name, func(t *testing.T) {
			fieldsJSON, err := json.Marshal(map[string]interface{}{
				"f:spec": map[string]interface{}{
					"f:skills": map[string]interface{}{
						"v:" + tt.setKey: map[string]interface{}{},
					},
				},
			})
			if err != nil {
				t.Fatalf("marshal fields: %v", err)
			}
			mf := []metav1.ManagedFieldsEntry{
				buildManagedFieldsEntry(SelfConfigFieldManager, string(fieldsJSON)),
			}

			if got := findSkillFieldManager(mf, tt.skill); got != SelfConfigFieldManager {
				t.Errorf("findSkillFieldManager(%q) = %q, want %s", tt.skill, got, SelfConfigFieldManager)
			}
			if owned := extractOwnedSkills(mf); !owned[tt.skill] {
				t.Errorf("extractOwnedSkills did not return %q: %v", tt.skill, owned)
			}
		})
	}
}

func TestExtractNameFromMapKey(t *testing.T) {
	tests := []struct {
		key  string
		want string
	}{
		{`k:{"name":"MY_VAR"}`, "MY_VAR"},
		{`k:{"name":""}`, ""},
		{`k:invalid`, ""},
	}

	for _, tt := range tests {
		got := extractNameFromMapKey(tt.key)
		if got != tt.want {
			t.Errorf("extractNameFromMapKey(%q) = %q, want %q", tt.key, got, tt.want)
		}
	}
}
