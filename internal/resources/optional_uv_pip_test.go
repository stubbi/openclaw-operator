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
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
)

// spec.runtimeDeps.uv and spec.runtimeDeps.pip turn the two bootstraps off
// (#666). What else ran in the same containers has to stay: the data
// directories, the credentials permissions and the plugin runtime link.

func optionalBootstrapInstance(uv, pip *bool) *openclawv1alpha1.OpenClawInstance {
	instance := newTestInstance("optional-bootstraps")
	instance.Spec.RuntimeDeps.UV = uv
	instance.Spec.RuntimeDeps.Pip = pip
	return instance
}

func TestBuildStatefulSet_OptionalUVAndPip(t *testing.T) {
	tests := []struct {
		name       string
		uv, pip    *bool
		wantUV     bool
		wantScript string
	}{
		{"both unset", nil, nil, true, pipInitScript + pluginRuntimeDepsInitScript},
		{"both true", Ptr(true), Ptr(true), true, pipInitScript + pluginRuntimeDepsInitScript},
		{"uv false", Ptr(false), nil, false, dataDirsInitScript + pipInitScript + pluginRuntimeDepsInitScript},
		{"pip false", nil, Ptr(false), true, pluginRuntimeDepsInitScript},
		{"both false", Ptr(false), Ptr(false), false, dataDirsInitScript + pluginRuntimeDepsInitScript},
	}
	base := BuildStatefulSet(optionalBootstrapInstance(nil, nil), "", nil, nil, nil)
	_, baseHelper := findInitContainer(t, base.Spec.Template.Spec.InitContainers, PipPluginRuntimeDepsInitContainerName)
	baseNames := initContainerNames(base.Spec.Template.Spec.InitContainers)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instance := optionalBootstrapInstance(tt.uv, tt.pip)
			sts := BuildStatefulSet(instance, "", nil, nil, nil)
			initContainers := sts.Spec.Template.Spec.InitContainers

			var wantNames []string
			for _, name := range baseNames {
				if name != "init-uv" || tt.wantUV {
					wantNames = append(wantNames, name)
				}
			}
			if got := initContainerNames(initContainers); !reflect.DeepEqual(got, wantNames) {
				t.Errorf("init containers = %v, want %v", got, wantNames)
			}
			if !tt.wantUV {
				for i := range initContainers {
					if initContainers[i].Image == GetUVImage(instance) {
						t.Errorf("%s still pulls the uv image", initContainers[i].Name)
					}
				}
			}

			// Only the script changes: same image, mounts, environment and
			// security context.
			_, helper := findInitContainer(t, initContainers, PipPluginRuntimeDepsInitContainerName)
			want := baseHelper.DeepCopy()
			want.Command = []string{"sh", "-c", tt.wantScript}
			if !reflect.DeepEqual(helper, want) {
				t.Errorf("%s = %+v, want %+v", helper.Name, helper, want)
			}
		})
	}
}

// python: true installs Python with the uv image and copies uv, so it does not
// depend on init-uv.
func TestBuildStatefulSet_UVDisabledKeepsPython(t *testing.T) {
	instance := optionalBootstrapInstance(Ptr(false), nil)
	instance.Spec.RuntimeDeps.Python = true
	sts := BuildStatefulSet(instance, "", nil, nil, nil)
	helper, _ := findInitContainer(t, sts.Spec.Template.Spec.InitContainers, PipPluginRuntimeDepsInitContainerName)
	python, c := findInitContainer(t, sts.Spec.Template.Spec.InitContainers, "init-python")
	if python < helper {
		t.Errorf("init-python runs at %d, before the data directories are prepared at %d", python, helper)
	}
	if c.Image != GetUVImage(instance) {
		t.Errorf("init-python image = %q, want the uv image %q", c.Image, GetUVImage(instance))
	}
}

// ENVIRONMENT.md must not promise a tool that the operator does not install.
func TestBuildWorkspaceConfigMap_OptionalUVAndPip(t *testing.T) {
	const checkUV, checkPip = "`command -v uv`", "python3 -m pip --version"
	tests := []struct {
		name              string
		uv, pip           *bool
		python            bool
		wantUV, wantCheck []string
	}{
		{name: "both unset", wantUV: []string{environmentUVLine}},
		{name: "uv false", uv: Ptr(false), wantCheck: []string{checkUV}},
		{name: "uv false with python", uv: Ptr(false), python: true, wantUV: []string{environmentUVLine}},
		{name: "pip false", pip: Ptr(false), wantUV: []string{environmentUVLine}, wantCheck: []string{checkPip}},
		{name: "both false", uv: Ptr(false), pip: Ptr(false), wantCheck: []string{checkUV, checkPip}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instance := optionalBootstrapInstance(tt.uv, tt.pip)
			instance.Spec.RuntimeDeps.Python = tt.python
			instance.Spec.Workspace = &openclawv1alpha1.WorkspaceSpec{
				AdditionalWorkspaces: []openclawv1alpha1.AdditionalWorkspace{{Name: "second"}},
			}
			cm := BuildWorkspaceConfigMap(instance, nil, nil, nil)
			content := cm.Data["ENVIRONMENT.md"]
			if got := cm.Data[AdditionalWorkspaceCMKey("second", "ENVIRONMENT.md")]; got != content {
				t.Error("the additional workspace has another ENVIRONMENT.md")
			}
			want := slices.Concat(tt.wantUV, tt.wantCheck)
			var got []string
			for _, text := range []string{environmentUVLine, checkUV, checkPip} {
				if strings.Contains(content, text) {
					got = append(got, text)
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("ENVIRONMENT.md mentions %q, want %q", got, want)
			}
			if tt.uv == nil && tt.pip == nil && content != EnvironmentSkillContent {
				t.Error("the default ENVIRONMENT.md changed")
			}
		})
	}
}

func TestApplyClusterDefaults_RuntimeDepsUVAndPipPrecedence(t *testing.T) {
	tests := []struct {
		name               string
		instance, defaults *bool
		want               bool
	}{
		{"both unset", nil, nil, true},
		{"cluster default false", nil, Ptr(false), false},
		{"cluster default true", nil, Ptr(true), true},
		{"instance true wins", Ptr(true), Ptr(false), true},
		{"instance false wins", Ptr(false), Ptr(true), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defaults := newClusterDefaults(&openclawv1alpha1.OpenClawClusterDefaultsSpec{
				RuntimeDeps: openclawv1alpha1.RuntimeDepsSpec{UV: tt.defaults, Pip: tt.defaults},
			})
			out := ApplyClusterDefaults(optionalBootstrapInstance(tt.instance, tt.instance), defaults)
			if got := IsUVInstallEnabled(out); got != tt.want {
				t.Errorf("uv enabled = %v, want %v", got, tt.want)
			}
			if got := IsPipInstallEnabled(out); got != tt.want {
				t.Errorf("pip enabled = %v, want %v", got, tt.want)
			}
			if tt.defaults != nil && (out.Spec.RuntimeDeps.UV == tt.defaults || out.Spec.RuntimeDeps.Pip == tt.defaults) {
				t.Error("the inherited value must be copied")
			}
		})
	}
}

// With both off, the remaining container still does what init-uv did for the
// data volume, on a fresh and on a reused volume, and never calls python3.
func TestPipPluginRuntimeDepsScript_UVAndPipDisabled(t *testing.T) {
	e := newPipScriptEnvFor(t, optionalBootstrapInstance(Ptr(false), Ptr(false)), true)
	out, calls := e.mustRun(t)
	if out != "" || calls != nil {
		t.Errorf("output %q, python3 calls %q, want none", out, calls)
	}
	for _, dir := range []string{".local/bin", ".cache", ".config", "skills"} {
		if info, err := os.Stat(filepath.Join(e.data, dir)); err != nil || !info.IsDir() {
			t.Errorf("%s was not created: %v", dir, err)
		}
	}
	e.assertLinkToApp(t)

	// Reused volume: credentials with group and world access, and the link of
	// an earlier image.
	secret := filepath.Join(e.data, "credentials", "channel.json")
	if err := os.MkdirAll(filepath.Dir(secret), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.link()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/previous-image/app", e.link()); err != nil {
		t.Fatal(err)
	}
	e.mustRun(t)
	e.assertLinkToApp(t)
	for path, want := range map[string]os.FileMode{filepath.Dir(secret): 0o700, secret: 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s has mode %o, want %o", filepath.Base(path), got, want)
		}
	}
}

// With only uv off, the directories come first, and the pip step still
// tolerates a failure although the directory step runs under set -e.
func TestPipPluginRuntimeDepsScript_UVDisabledKeepsPipOptional(t *testing.T) {
	e := newPipScriptEnvFor(t, optionalBootstrapInstance(Ptr(false), nil), true)
	e.noEnsur = true
	out, calls := e.mustRun(t)
	assertCalls(t, calls, []string{
		e.call("-c <check>", "absent"),
		e.call("-m ensurepip --upgrade --user", "absent"),
	})
	if !strings.Contains(out, "ensurepip unavailable, skipping") {
		t.Errorf("output = %q, want the skip message", out)
	}
	e.assertLinkToApp(t)
}

// A data directory that cannot be created stops the start, as in init-uv.
func TestPipPluginRuntimeDepsScript_UVDisabledFailsWithoutDataDirs(t *testing.T) {
	e := newPipScriptEnvFor(t, optionalBootstrapInstance(Ptr(false), nil), true)
	if err := os.WriteFile(filepath.Join(e.data, "skills"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, code, calls := e.run(t)
	if code == 0 || calls != nil {
		t.Errorf("exit code %d, python3 calls %q, want a failure before the pip step:\n%s", code, calls, out)
	}
	if _, err := os.Lstat(e.link()); !os.IsNotExist(err) {
		t.Errorf("the link step ran after the failure: %v", err)
	}
}
