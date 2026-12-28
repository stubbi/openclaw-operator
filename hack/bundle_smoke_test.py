"""Start the operator the way OLM does: only with what a prepared bundle contains.

Usage: python hack/bundle_smoke_test.py BUNDLE_DIR IMAGE

Needs an empty cluster (KUBECONFIG) with IMAGE loaded. The CRDs, the Deployment
and the permissions come from the bundle; only the operator image is replaced.
The namespace is OLM's default one, not the one that config/ and the chart use.
"""

import json
from pathlib import Path
import subprocess
import sys
import time

import yaml


NAMESPACE = "operators"


def kubectl(*args, stdin=None, check=True):
    result = subprocess.run(["kubectl", *args], input=stdin, capture_output=True, text=True)
    if check and result.returncode:
        raise SystemExit(f"kubectl {' '.join(args)}: {result.stderr}")
    return result.stdout


def apply(*objects):
    kubectl("apply", "--server-side", "-f", "-", stdin=yaml.safe_dump_all(objects))


def get(*args):
    return json.loads(kubectl("get", *args, "-o", "json", "--ignore-not-found") or "{}")


def wait(what, check, seconds):
    start = time.monotonic()
    while not check():
        if time.monotonic() - start > seconds:
            raise SystemExit(f"FAILED after {seconds}s: {what}")
        time.sleep(2)
    print(f"ok after {time.monotonic() - start:.0f}s: {what}", flush=True)


def rbac(kind, namespace, permission):
    """A Role or ClusterRole with the rules of one CSV entry, bound to its account."""
    account = permission["serviceAccountName"]
    metadata = {"name": account, **({"namespace": namespace} if kind == "Role" else {})}
    group = "rbac.authorization.k8s.io"
    return [
        {"apiVersion": group + "/v1", "kind": kind, "metadata": metadata, "rules": permission["rules"]},
        {"apiVersion": group + "/v1", "kind": kind + "Binding", "metadata": metadata,
         "roleRef": {"apiGroup": group, "kind": kind, "name": account},
         "subjects": [{"kind": "ServiceAccount", "name": account, "namespace": NAMESPACE}]},
    ]


def install(bundle, image):
    [csv] = (bundle / "manifests").glob("*.clusterserviceversion.yaml")
    spec = yaml.safe_load(csv.read_text())["spec"]["install"]["spec"]
    [deployment] = spec["deployments"]
    pod = deployment["spec"]["template"]["spec"]
    pod["containers"][0]["image"] = image

    kubectl("create", "namespace", NAMESPACE)
    for crd in sorted((bundle / "manifests").glob("openclaw.rocks_*.yaml")):
        kubectl("apply", "--server-side", "-f", str(crd))
    apply(
        {"apiVersion": "v1", "kind": "ServiceAccount",
         "metadata": {"name": pod["serviceAccountName"], "namespace": NAMESPACE}},
        *[o for p in spec["clusterPermissions"] for o in rbac("ClusterRole", None, p)],
        *[o for p in spec.get("permissions", []) for o in rbac("Role", NAMESPACE, p)],
        {"apiVersion": "apps/v1", "kind": "Deployment",
         "metadata": {"name": deployment["name"], "namespace": NAMESPACE}, "spec": deployment["spec"]},
    )
    return deployment["name"]


def openclaw(kind, name, spec, namespaced=True):
    metadata = {"name": name, **({"namespace": "default"} if namespaced else {})}
    apply({"apiVersion": "openclaw.rocks/v1alpha1", "kind": kind, "metadata": metadata, "spec": spec})


def env_names():
    containers = get("statefulset", "smoke").get("spec", {}).get("template", {}).get("spec", {}).get("containers", [])
    return {e["name"] for c in containers if c["name"] == "openclaw" for e in c.get("env", [])}


def instance_ready():
    status = get("openclawinstance", "smoke").get("status", {})
    pod = get("pod", "smoke-0")
    current = get("statefulset", "smoke").get("status", {}).get("updateRevision")
    return (status.get("phase") == "Running"
            and pod.get("metadata", {}).get("labels", {}).get("controller-revision-hash") == current
            and any(c["type"] == "Ready" and c["status"] == "True" for c in pod["status"].get("conditions", [])))


def run(deployment):
    openclaw("OpenClawInstance", "smoke", {"selfConfigure": {"enabled": True, "allowedActions": ["envVars"]}})
    # The controllers start only after every watch has listed its resources.
    wait("the operator reconciles an instance", lambda: get("statefulset", "smoke"), 90)
    openclaw("OpenClawClusterDefaults", "cluster", {"env": [{"name": "FROM_DEFAULTS", "value": "1"}]}, namespaced=False)
    wait("a change of the cluster defaults reaches the instance", lambda: "FROM_DEFAULTS" in env_names(), 60)
    openclaw("OpenClawSelfConfig", "smoke", {"instanceRef": "smoke", "addEnvVars": [{"name": "FROM_SELFCONFIG", "value": "1"}]})
    wait("a self-config request reaches the instance", lambda: "FROM_SELFCONFIG" in env_names(), 60)
    wait("the instance is ready with both changes", instance_ready, 420)

    pods = get("pods", "-n", NAMESPACE)["items"]
    restarts = sum(c["restartCount"] for p in pods for c in p["status"]["containerStatuses"])
    if restarts:
        raise SystemExit(f"FAILED: the operator restarted {restarts} times")
    refused = [line for line in kubectl("logs", "-n", NAMESPACE, f"deployment/{deployment}", "--tail=-1").splitlines()
               if "is forbidden" in line]
    if refused:
        raise SystemExit("FAILED: the API server refused requests of the operator:\n" + "\n".join(refused[:10]))
    print("ok: no restarts and no refused requests")


def main():
    deployment = install(Path(sys.argv[1]), sys.argv[2])
    try:
        run(deployment)
    except SystemExit:
        for args in (["get", "pods", "-A", "-o", "wide"], ["get", "openclawinstance", "smoke", "-o", "yaml"],
                     ["logs", "-n", NAMESPACE, f"deployment/{deployment}", "--previous", "--tail=40"],
                     ["logs", "-n", NAMESPACE, f"deployment/{deployment}", "--tail=100"]):
            print(f"--- kubectl {' '.join(args)}\n{kubectl(*args, check=False)}")
        raise


if __name__ == "__main__":
    main()
