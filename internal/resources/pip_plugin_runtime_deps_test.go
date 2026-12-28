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
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
)

// init-pip and init-plugin-runtime-deps ran one after the other in the same
// image (#666). They are one init container now. These tests pin what the two
// former containers had: their position, image, mounts, environment, security
// context, and the failure behavior of each step.

func TestBuildStatefulSet_PipPluginRuntimeDepsReplacesBothHelpers(t *testing.T) {
	sts := BuildStatefulSet(newTestInstance("pip-plugin-deps"), "", nil, nil, nil)
	initContainers := sts.Spec.Template.Spec.InitContainers
	names := initContainerNames(initContainers)

	count := 0
	for _, name := range names {
		switch name {
		case "init-pip", "init-plugin-runtime-deps":
			t.Errorf("former init container %q is still rendered: %v", name, names)
		case PipPluginRuntimeDepsInitContainerName:
			count++
		}
	}
	if count != 1 {
		t.Fatalf("%s rendered %d times, want once: %v", PipPluginRuntimeDepsInitContainerName, count, names)
	}

	// Same position as the former pair: directly after init-uv, which seeds
	// the directories it writes to, and before init-tmp-dir.
	uv, _ := findInitContainer(t, initContainers, "init-uv")
	merged, _ := findInitContainer(t, initContainers, PipPluginRuntimeDepsInitContainerName)
	tmpDir, _ := findInitContainer(t, initContainers, TmpDirInitContainerName)
	if merged != uv+1 || merged > tmpDir {
		t.Errorf("init container order = %v, want %s directly after init-uv and before %s",
			names, PipPluginRuntimeDepsInitContainerName, TmpDirInitContainerName)
	}
}

func TestBuildStatefulSet_PipPluginRuntimeDepsContainer(t *testing.T) {
	instance := newTestInstance("pip-plugin-deps-shape")
	instance.Spec.Image.Repository = "registry.example/openclaw"
	instance.Spec.Image.Tag = "2026.12.16"
	instance.Spec.Image.PullPolicy = corev1.PullAlways
	sts := BuildStatefulSet(instance, "", nil, nil, nil)
	_, c := findInitContainer(t, sts.Spec.Template.Spec.InitContainers, PipPluginRuntimeDepsInitContainerName)

	// Both former containers used the instance image and pull policy.
	if c.Image != GetImage(instance) {
		t.Errorf("image = %q, want the instance image %q", c.Image, GetImage(instance))
	}
	if c.ImagePullPolicy != corev1.PullAlways {
		t.Errorf("imagePullPolicy = %q, want the instance pull policy Always", c.ImagePullPolicy)
	}
	if want := []string{"sh", "-c", pipInitScript + pluginRuntimeDepsInitScript}; !reflect.DeepEqual(c.Command, want) {
		t.Errorf("command = %q, want sh -c <script>", c.Command)
	}

	// init-pip's HOME, so ensurepip --user writes to /data/.local.
	if want := []corev1.EnvVar{{Name: "HOME", Value: "/data"}}; !reflect.DeepEqual(c.Env, want) {
		t.Errorf("env = %+v, want %+v", c.Env, want)
	}

	// The union of the former mounts: init-pip had both, init-plugin-runtime-deps
	// had the data volume only. No subPath, nothing read-only.
	wantMounts := []corev1.VolumeMount{
		{Name: "data", MountPath: "/data"},
		{Name: "tmp", MountPath: "/tmp"},
	}
	if !reflect.DeepEqual(c.VolumeMounts, wantMounts) {
		t.Errorf("volume mounts = %+v, want %+v", c.VolumeMounts, wantMounts)
	}
	if tmp := findVolume(sts.Spec.Template.Spec.Volumes, "tmp"); tmp == nil || tmp.EmptyDir == nil {
		t.Error("the tmp volume must be an emptyDir of the pod")
	}

	if !reflect.DeepEqual(c.Resources, corev1.ResourceRequirements{}) {
		t.Errorf("resources = %+v, want none, like both former containers", c.Resources)
	}
	if c.TerminationMessagePath != corev1.TerminationMessagePathDefault || c.TerminationMessagePolicy != corev1.TerminationMessageReadFile {
		t.Error("termination message defaults should be set explicitly")
	}

	wantSC := &corev1.SecurityContext{
		AllowPrivilegeEscalation: Ptr(false),
		ReadOnlyRootFilesystem:   Ptr(true),
		RunAsNonRoot:             Ptr(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	if !reflect.DeepEqual(c.SecurityContext, wantSC) {
		t.Errorf("security context = %+v, want %+v", c.SecurityContext, wantSC)
	}
}

// The helper writes to the data volume, so it must run as the gateway UID
// whenever one is configured, exactly like init-uv before it and like both
// former containers.
func TestBuildStatefulSet_PipPluginRuntimeDepsIdentity(t *testing.T) {
	tests := []struct {
		name        string
		pod         *openclawv1alpha1.PodSecurityContextSpec
		container   *openclawv1alpha1.ContainerSecurityContextSpec
		wantUser    *int64
		wantNonRoot bool
	}{
		{name: "defaults", wantNonRoot: true},
		{
			name:        "pod UID only, the pod security context applies",
			pod:         &openclawv1alpha1.PodSecurityContextSpec{RunAsUser: Ptr(int64(1500)), RunAsGroup: Ptr(int64(1500))},
			wantNonRoot: true,
		},
		{
			name:        "omitted fsGroup",
			pod:         &openclawv1alpha1.PodSecurityContextSpec{OmitFSGroup: Ptr(true)},
			wantNonRoot: true,
		},
		{
			// init-plugin-runtime-deps followed this value; init-pip kept true
			// and ran as the same pod UID. The merged container keeps true.
			name:        "pod runAsNonRoot false without a container UID",
			pod:         &openclawv1alpha1.PodSecurityContextSpec{RunAsNonRoot: Ptr(false)},
			wantNonRoot: true,
		},
		{
			name:        "container UID",
			container:   &openclawv1alpha1.ContainerSecurityContextSpec{RunAsUser: Ptr(int64(2000))},
			wantUser:    Ptr(int64(2000)),
			wantNonRoot: true,
		},
		{
			name:        "explicit root container",
			pod:         &openclawv1alpha1.PodSecurityContextSpec{RunAsNonRoot: Ptr(false)},
			container:   &openclawv1alpha1.ContainerSecurityContextSpec{RunAsUser: Ptr(int64(0)), RunAsNonRoot: Ptr(false)},
			wantUser:    Ptr(int64(0)),
			wantNonRoot: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instance := newTestInstance("pip-plugin-deps-identity")
			instance.Spec.Security.PodSecurityContext = tt.pod
			instance.Spec.Security.ContainerSecurityContext = tt.container
			sts := BuildStatefulSet(instance, "", nil, nil, nil)
			_, c := findInitContainer(t, sts.Spec.Template.Spec.InitContainers, PipPluginRuntimeDepsInitContainerName)
			_, uv := findInitContainer(t, sts.Spec.Template.Spec.InitContainers, "init-uv")

			sc := c.SecurityContext
			if !reflect.DeepEqual(sc.RunAsUser, tt.wantUser) {
				t.Errorf("runAsUser = %v, want %v", ptrValue(sc.RunAsUser), ptrValue(tt.wantUser))
			}
			if sc.RunAsNonRoot == nil || *sc.RunAsNonRoot != tt.wantNonRoot {
				t.Errorf("runAsNonRoot = %v, want %v", ptrValue(sc.RunAsNonRoot), tt.wantNonRoot)
			}
			if !reflect.DeepEqual(sc.RunAsUser, uv.SecurityContext.RunAsUser) ||
				!reflect.DeepEqual(sc.RunAsNonRoot, uv.SecurityContext.RunAsNonRoot) {
				t.Errorf("identity (%v, %v) differs from init-uv (%v, %v), which writes the same directories",
					ptrValue(sc.RunAsUser), ptrValue(sc.RunAsNonRoot),
					ptrValue(uv.SecurityContext.RunAsUser), ptrValue(uv.SecurityContext.RunAsNonRoot))
			}
			if sc.RunAsGroup != nil || sc.Capabilities == nil || len(sc.Capabilities.Add) != 0 ||
				sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
				sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
				t.Errorf("security context %+v gained access", sc)
			}
		})
	}
}

func ptrValue[T any](p *T) any {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// The two steps keep the failure behavior of the former containers: the pip
// step tolerates every failure, and the symlink step runs under set -e after
// it, whatever the pip step did.
func TestPipPluginRuntimeDepsInitScript_StepOrder(t *testing.T) {
	s := pipInitScript + pluginRuntimeDepsInitScript
	ensurepip := strings.Index(s, `python3 -m ensurepip --upgrade --user 2>/dev/null || echo "ensurepip unavailable, skipping"`)
	fi := strings.Index(s, "\nfi\n")
	setE := strings.Index(s, "\nset -e\n")
	mkdir := strings.Index(s, "\nmkdir -p /data/plugin-runtime-deps/node_modules\n")
	ln := strings.Index(s, "\nln -sfn /app /data/plugin-runtime-deps/node_modules/openclaw")
	if ensurepip < 0 || fi < 0 || setE < 0 || mkdir < 0 || ln < 0 {
		t.Fatalf("script lacks a step:\n%s", s)
	}
	if ensurepip >= fi || fi >= setE || setE >= mkdir || mkdir >= ln {
		t.Errorf("want the pip step, then set -e, then the symlink step outside the if:\n%s", s)
	}
	if strings.Count(s, "set -e") != 1 {
		t.Errorf("set -e must appear once, after the pip step:\n%s", s)
	}
	if !strings.Contains(s, "if python3 -c '"+pipUpToDateCheck+"' >/dev/null 2>&1 && python3 -m pip --version >/dev/null 2>&1; then") {
		t.Errorf("the pip step must run pipUpToDateCheck, then pip --version, before it skips ensurepip:\n%s", s)
	}
}

// pipScriptEnv runs the rendered init-pip-plugin-runtime-deps script outside a
// container. /data becomes a temporary directory, HOME comes from the rendered
// container env with the same rewrite, and PATH holds only the tools the
// script needs plus, optionally, a fake python3 that logs every call.
type pipScriptEnv struct {
	data    string
	bin     string
	log     string
	script  string
	home    string
	pyVer   string
	bundled string
	noEnsur bool
}

// fakePython3 stands in for the image's python3. pip state lives in the user
// site directory of the fake Python version below $HOME, like a user install.
// Its "-c" answers like pipUpToDateCheck: up to date when ensurepip exists and
// the installed pip equals the bundled one. pipUpToDateCheck itself runs with
// a real python3 in TestPipUpToDateCheck.
const fakePython3 = `#!/bin/sh
site="$HOME/.local/lib/python${FAKE_PY_VERSION}/site-packages"
installed=$(cat "$site/pip-version" 2>/dev/null)
if [ -L "$FAKE_LINK" ]; then link=present; else link=absent; fi
if [ "$1" = -c ]; then
  echo "python3 -c <check> HOME=$HOME link=$link" >>"$FAKE_LOG"
  [ -z "$FAKE_NO_ENSUREPIP" ] && [ "$installed" = "$FAKE_BUNDLED_PIP" ]
  exit
fi
echo "python3 $* HOME=$HOME link=$link" >>"$FAKE_LOG"
case "$*" in
"-m pip --version")
  if [ -z "$installed" ] || [ -e "$site/pip-broken" ]; then
    echo "No module named pip" >&2
    exit 1
  fi
  echo "pip $installed from $site/pip (python $FAKE_PY_VERSION)"
  ;;
"-m ensurepip --upgrade --user")
  if [ -n "$FAKE_NO_ENSUREPIP" ]; then
    echo "No module named ensurepip" >&2
    exit 1
  fi
  mkdir -p "$site"
  echo "$FAKE_BUNDLED_PIP" >"$site/pip-version"
  rm -f "$site/pip-broken"
  echo "Successfully installed pip-$FAKE_BUNDLED_PIP"
  ;;
*)
  echo "unexpected arguments: $*" >&2
  exit 2
  ;;
esac
`

func newPipScriptEnv(t *testing.T, withPython bool) *pipScriptEnv {
	t.Helper()
	return newPipScriptEnvFor(t, newTestInstance("pip-script"), withPython)
}

func newPipScriptEnvFor(t *testing.T, instance *openclawv1alpha1.OpenClawInstance, withPython bool) *pipScriptEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	root := t.TempDir()
	e := &pipScriptEnv{
		data:    filepath.Join(root, "data"),
		bin:     filepath.Join(root, "bin"),
		log:     filepath.Join(root, "python3.log"),
		pyVer:   "3.13",
		bundled: "25.0",
	}
	for _, dir := range []string{e.data, e.bin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"mkdir", "ln", "cat", "rm", "id", "find", "chmod"} {
		p, lookErr := exec.LookPath(tool)
		if lookErr != nil {
			t.Skipf("%s not available", tool)
		}
		if err := os.Symlink(p, filepath.Join(e.bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	if withPython {
		if err := os.WriteFile(filepath.Join(e.bin, "python3"), []byte(fakePython3), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	c := buildPipPluginRuntimeDepsInitContainer(instance)
	if len(c.Command) != 3 || c.Command[0] != "sh" || c.Command[1] != "-c" {
		t.Fatalf("unexpected command: %v", c.Command)
	}
	e.script = strings.ReplaceAll(c.Command[2], "/data/", e.data+"/")
	if n := strings.Count(c.Command[2], "/data"); n == 0 || strings.Count(e.script, e.data+"/") != n {
		t.Fatalf("script has /data references the rewrite missed:\n%s", e.script)
	}
	for _, env := range c.Env {
		if env.Name == "HOME" {
			e.home = strings.Replace(env.Value, "/data", e.data, 1)
		}
	}
	if e.home != e.data {
		t.Fatalf("HOME = %q, want the data volume", e.home)
	}
	return e
}

func (e *pipScriptEnv) link() string {
	return filepath.Join(e.data, "plugin-runtime-deps", "node_modules", "openclaw")
}

func (e *pipScriptEnv) site(pyVer string) string {
	return filepath.Join(e.data, ".local", "lib", "python"+pyVer, "site-packages")
}

// run executes the script once, like one start of the container, and returns
// its output, its exit code and the python3 calls it made.
func (e *pipScriptEnv) run(t *testing.T) (out string, code int, calls []string) {
	t.Helper()
	if err := os.Remove(e.log); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "sh", "-c", e.script)
	cmd.Env = []string{
		"PATH=" + e.bin,
		"HOME=" + e.home,
		"FAKE_LOG=" + e.log,
		"FAKE_LINK=" + e.link(),
		"FAKE_PY_VERSION=" + e.pyVer,
		"FAKE_BUNDLED_PIP=" + e.bundled,
	}
	if e.noEnsur {
		cmd.Env = append(cmd.Env, "FAKE_NO_ENSUREPIP=1")
	}
	b, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		code = exitErr.ExitCode()
	default:
		t.Fatalf("running the script: %v", err)
	}
	if logged, readErr := os.ReadFile(e.log); readErr == nil {
		calls = strings.Split(strings.TrimSpace(string(logged)), "\n")
	}
	return string(b), code, calls
}

func (e *pipScriptEnv) mustRun(t *testing.T) (out string, calls []string) {
	t.Helper()
	out, code, calls := e.run(t)
	if code != 0 {
		t.Fatalf("script exited %d, want 0:\n%s", code, out)
	}
	return out, calls
}

func (e *pipScriptEnv) call(args, link string) string {
	return "python3 " + args + " HOME=" + e.data + " link=" + link
}

func (e *pipScriptEnv) assertLinkToApp(t *testing.T) {
	t.Helper()
	got, err := os.Readlink(e.link())
	if err != nil || got != "/app" {
		t.Fatalf("plugin-runtime-deps link = %q (%v), want /app", got, err)
	}
}

func (e *pipScriptEnv) installedPip(t *testing.T, pyVer string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.site(pyVer), "pip-version"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func assertCalls(t *testing.T, got, want []string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("python3 calls:\n  got  %q\n  want %q", got, want)
	}
}

// Fresh volume: pip is missing, so ensurepip runs, with HOME=/data and
// before the symlink exists, then the symlink step creates the link.
func TestPipPluginRuntimeDepsScript_FreshVolume(t *testing.T) {
	e := newPipScriptEnv(t, true)
	out, calls := e.mustRun(t)
	assertCalls(t, calls, []string{
		e.call("-c <check>", "absent"),
		e.call("-m ensurepip --upgrade --user", "absent"),
	})
	if !strings.Contains(out, "Successfully installed pip-25.0") {
		t.Errorf("output = %q, want ensurepip's output", out)
	}
	if got := e.installedPip(t, "3.13"); got != "25.0" {
		t.Errorf("installed pip = %q, want 25.0 in the user site below HOME=/data", got)
	}
	e.assertLinkToApp(t)
}

// Reused volume: pip is present and current, so ensurepip is skipped, but the
// symlink is still refreshed, here from a link an earlier image left behind.
func TestPipPluginRuntimeDepsScript_ReusedVolumeSkipsEnsurepipAndRefreshesLink(t *testing.T) {
	e := newPipScriptEnv(t, true)
	e.mustRun(t)
	if err := os.Remove(e.link()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/previous-image/app", e.link()); err != nil {
		t.Fatal(err)
	}

	out, calls := e.mustRun(t)
	assertCalls(t, calls, []string{
		e.call("-c <check>", "present"),
		e.call("-m pip --version", "present"),
	})
	if !strings.Contains(out, "pip is already up to date, skipping ensurepip") {
		t.Errorf("output = %q, want the skip message", out)
	}
	e.assertLinkToApp(t)
}

// Image change with the same Python version and a newer bundled pip: the
// check fails, so ensurepip --upgrade runs as it did on every start before.
func TestPipPluginRuntimeDepsScript_NewerBundledPipRunsEnsurepip(t *testing.T) {
	e := newPipScriptEnv(t, true)
	e.bundled = "24.0"
	e.mustRun(t)

	e.bundled = "25.0"
	_, calls := e.mustRun(t)
	assertCalls(t, calls, []string{
		e.call("-c <check>", "present"),
		e.call("-m ensurepip --upgrade --user", "present"),
	})
	if got := e.installedPip(t, "3.13"); got != "25.0" {
		t.Errorf("installed pip = %q, want the upgrade to 25.0", got)
	}
	e.assertLinkToApp(t)
}

// Image change to another Python version: its user site directory has no pip
// yet, so the check fails under the new python3 and ensurepip runs.
func TestPipPluginRuntimeDepsScript_PythonVersionChangeRunsEnsurepip(t *testing.T) {
	e := newPipScriptEnv(t, true)
	e.pyVer = "3.12"
	e.mustRun(t)

	e.pyVer = "3.13"
	_, calls := e.mustRun(t)
	assertCalls(t, calls, []string{
		e.call("-c <check>", "present"),
		e.call("-m ensurepip --upgrade --user", "present"),
	})
	if got := e.installedPip(t, "3.13"); got != "25.0" {
		t.Errorf("pip for the new Python = %q, want 25.0", got)
	}
	if got := e.installedPip(t, "3.12"); got != "25.0" {
		t.Errorf("pip of the old Python = %q, want it left alone", got)
	}
	e.assertLinkToApp(t)
}

// A pip that no longer runs is reinstalled, as before.
func TestPipPluginRuntimeDepsScript_BrokenPipRunsEnsurepip(t *testing.T) {
	e := newPipScriptEnv(t, true)
	e.mustRun(t)
	if err := os.WriteFile(filepath.Join(e.site("3.13"), "pip-broken"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	_, calls := e.mustRun(t)
	assertCalls(t, calls, []string{
		e.call("-c <check>", "present"),
		e.call("-m pip --version", "present"),
		e.call("-m ensurepip --upgrade --user", "present"),
	})
	if _, err := os.Stat(filepath.Join(e.site("3.13"), "pip-broken")); !os.IsNotExist(err) {
		t.Error("ensurepip should have repaired pip")
	}
}

// Missing ensurepip and missing python3 are not errors, as before, and the
// symlink step still runs.
func TestPipPluginRuntimeDepsScript_NoEnsurepipOrNoPython(t *testing.T) {
	for _, tt := range []struct {
		name       string
		withPython bool
		wantCalls  int
	}{
		{name: "python3 without ensurepip", withPython: true, wantCalls: 2},
		{name: "no python3 at all", withPython: false, wantCalls: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newPipScriptEnv(t, tt.withPython)
			e.noEnsur = true
			out, calls := e.mustRun(t)
			if len(calls) != tt.wantCalls {
				t.Errorf("python3 calls = %q, want %d", calls, tt.wantCalls)
			}
			if !strings.Contains(out, "ensurepip unavailable, skipping") {
				t.Errorf("output = %q, want the skip message", out)
			}
			if strings.Contains(out, "No module named") || strings.Contains(out, "not found") {
				t.Errorf("output = %q: stderr of the pip step should stay hidden, as before", out)
			}
			e.assertLinkToApp(t)
		})
	}
}

// A failure of the symlink step fails the start, as before, even though the
// pip step ran first and succeeded.
func TestPipPluginRuntimeDepsScript_FailedSymlinkStepFailsTheStart(t *testing.T) {
	for _, tt := range []struct {
		name    string
		prepare func(t *testing.T, e *pipScriptEnv)
	}{
		{
			name: "mkdir fails",
			prepare: func(t *testing.T, e *pipScriptEnv) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(e.data, "plugin-runtime-deps"), []byte("not a directory"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "ln fails",
			prepare: func(t *testing.T, e *pipScriptEnv) {
				t.Helper()
				if os.Geteuid() == 0 {
					t.Skip("root ignores directory permissions")
				}
				dir := filepath.Dir(e.link())
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, 0o555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newPipScriptEnv(t, true)
			tt.prepare(t, e)
			out, code, calls := e.run(t)
			if code == 0 {
				t.Fatalf("script exited 0, want a failure:\n%s", out)
			}
			assertCalls(t, calls, []string{
				e.call("-c <check>", "absent"),
				e.call("-m ensurepip --upgrade --user", "absent"),
			})
			if _, err := os.Lstat(e.link()); err == nil {
				t.Error("link exists although the step failed")
			}
		})
	}
}

// pythonForCheck returns a python3 that can run pipUpToDateCheck with the
// result the tests expect: 3.12 or later.
func pythonForCheck(t *testing.T) string {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	if runErr := exec.CommandContext(t.Context(), py, "-c", "import sys; sys.exit(sys.version_info < (3, 12))").Run(); runErr != nil {
		t.Skip("python3 >= 3.12 not available")
	}
	return py
}

// pipUpToDateCheck decides whether ensurepip may be skipped. It runs here with
// a real python3 against a stand-in ensurepip module and pip metadata on
// PYTHONPATH. -S keeps the host's own site-packages out of the result.
func TestPipUpToDateCheck(t *testing.T) {
	py := pythonForCheck(t)
	const bundled24 = "def version():\n    return \"24.2\"\n"
	tests := []struct {
		name      string
		installed string // pip version in the metadata; empty: no metadata
		ensurepip string // source of the stand-in ensurepip module
		check     string
		wantCode  int
	}{
		{name: "installed equals bundled", installed: "24.2", ensurepip: bundled24, wantCode: 0},
		{name: "installed newer than bundled", installed: "25.0.1", ensurepip: bundled24, wantCode: 0},
		{name: "installed older than bundled", installed: "24.0", ensurepip: bundled24, wantCode: 1},
		{name: "bundled has an extra component", installed: "24.2", ensurepip: "def version():\n    return \"24.2.1\"\n", wantCode: 1},
		{name: "unparsable installed version", installed: "25.1b1", ensurepip: bundled24, wantCode: 1},
		{name: "no pip metadata", ensurepip: bundled24, wantCode: 1},
		{name: "ensurepip cannot be imported", installed: "24.2", ensurepip: "raise ImportError(\"disabled\")\n", wantCode: 1},
		{name: "ensurepip cannot tell its version", installed: "24.2", ensurepip: "def version():\n    raise RuntimeError(\"no wheels\")\n", wantCode: 1},
		{
			// Before 3.12 ensurepip also installs setuptools. With the version
			// gate moved above the running Python, a current pip is not enough.
			name: "Python older than the gate", installed: "24.2", ensurepip: bundled24,
			check: strings.Replace(pipUpToDateCheck, "(3, 12)", "(99, 0)", 1), wantCode: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "ensurepip"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "ensurepip", "__init__.py"), []byte(tt.ensurepip), 0o644); err != nil {
				t.Fatal(err)
			}
			if tt.installed != "" {
				distInfo := filepath.Join(dir, "pip-"+tt.installed+".dist-info")
				if err := os.MkdirAll(distInfo, 0o755); err != nil {
					t.Fatal(err)
				}
				metadata := "Metadata-Version: 2.1\nName: pip\nVersion: " + tt.installed + "\n"
				if err := os.WriteFile(filepath.Join(distInfo, "METADATA"), []byte(metadata), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			check := pipUpToDateCheck
			if tt.check != "" {
				check = tt.check
			}
			cmd := exec.CommandContext(t.Context(), py, "-S", "-c", check)
			cmd.Dir = dir
			cmd.Env = []string{"PYTHONPATH=" + dir, "HOME=" + dir, "PYTHONDONTWRITEBYTECODE=1"}
			out, err := cmd.CombinedOutput()
			code := 0
			var exitErr *exec.ExitError
			switch {
			case err == nil:
			case errors.As(err, &exitErr):
				code = exitErr.ExitCode()
			default:
				t.Fatalf("running python3: %v", err)
			}
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d; output:\n%s", code, tt.wantCode, out)
			}
		})
	}
}
