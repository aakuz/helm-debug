<p align="center">
  <img src="logo.png" alt="helm-debug" width="600">
</p>

# helm-debug

Read-only CLI for debugging Helm releases. It reads release records straight from the cluster
storage (the `sh.helm.release.v1.*` Secrets or ConfigMaps) and compares them with live objects,
without running Helm operations and without changing anything in the cluster.

- **`resources`** – which objects a release revision declares (hooks included), whether they exist
  and whether they carry the ownership metadata Helm needs to manage them.
- **`drift`** – which declared fields differ between the latest stored manifest and live objects.
- **`crds`** – CRDs a release revision ships compared with the cluster, since Helm never upgrades `crds/`.
- **`diff`** – rendered manifest and user-values differences between two revisions.
- **`find`** – which release(s) declare a given object.
- **`history`** – revisions with status, chart/app version and the stored failure reason; without a release name, a newest-first timeline of all releases in a namespace or the cluster.
- **`stuck`** – releases stuck pending, uninstalling or with no deployed revision, and the command that fixes each.
- **`health`** – readiness of the objects `helm --wait` waits for (workloads, Pods, PVCs, LoadBalancer Services, and Jobs with `--wait-for-jobs`), what is still waiting, crashing pods and recent warning events.
- **`images`** – declared images of a release revision compared with the images and digests the running pods use, and pods that are not on the latest template yet.
- **`webhooks`** – validating and mutating admission webhooks that intercept a release revision's objects, with failure policy, ready endpoints and CA expiry, and the ones that fail closed and would block Helm.
- **`can-i`** – whether the current user (or the one given by `--as`) has every verb Helm needs to install, upgrade or uninstall a release revision, per resource and namespace, and which verbs are denied.
- **`lost-found`** – objects that claim a Helm release which no longer exists in the cluster.
- **`hooks`** – hooks of a release revision (event, weight, delete policy, last run), leftover hook Jobs and Pods, running hooks, warning events and logs of hook pods.
- **`tests`** – result of the `helm test` hooks of a release revision (Pods and Jobs): succeeded, failed, running or not run, duration, exit code, warning events and logs; `--wait` follows a test run started elsewhere.
- **`list`** – releases with their latest revision, status and chart, like `helm list`.
- **`audit`** – revision counts and record sizes per release, and releases whose objects are all gone from the cluster.
- **`values`** – user-supplied or computed values of a release revision, as a values file.
- **`flux status`** – a Flux HelmRelease's conditions next to the history of the Helm release it manages, with remediation (retries, what happens after a failure), chart sources, `valuesFrom` and `dependsOn` checks.
- **`manifests`** – the stored rendered manifest of a release revision, optionally with hooks or split into one file per object.
- **`notes`** – the stored NOTES.txt of a release revision, like `helm get notes`.
- **`storage`** – records of a release Helm cannot see (missing or wrong labels, undecodable, left in the other driver), and the record that makes `helm upgrade` fail with `release: already exists`.
- **`snapshot`** – writes a read-only bundle of a release (records, history, values, manifests, resources, drift, health, hooks, Flux and Argo state, events, pods with their events and full logs) to a directory or a `.tgz`, for post-mortems and backups before a fix.
- **`lint`** – render a local chart and show the rendered YAML around every template error and invalid document.
- **`deprecated`** – apiVersions in a release revision that are removed or deprecated at a target Kubernetes version.
- **`argo resources`** – resources an ArgoCD Application tracks, with sync, health, live state and Argo tracking metadata.

The tool is strictly read-only. When it finds a problem it prints the `kubectl`/`helm` command
that fixes it, but never runs it. Output is a table by default, or `-o json|yaml` for scripts
and CI; table output is highlighted in a terminal (see [Output and colors](#output-and-colors)).

The only files it writes are local output that you ask for: `snapshot`, `values --output-file`,
`manifests --output-dir` and `health --logs-dir`. It never writes to the cluster.

## Quick start

```bash
helm-debug stuck -A                    # which releases are locked, and how to unlock them
helm-debug history backend -n prod     # what happened to a release, and why the last upgrade failed
helm-debug diff backend 1 2 -n prod    # what changed between two revisions
helm-debug resources backend -n prod   # do the declared objects exist, and does Helm own them
helm-debug drift backend -n prod       # did someone edit the objects by hand
helm-debug health backend -n prod      # are the workloads rolled out and are pods crashing
helm-debug find deploy/backend -A      # which release owns this object
```

[Helm troubleshooting with helm-debug](docs/TROUBLESHOOTING.md) maps about 620 common Helm
debugging questions to the commands that answer them, and links the issues that plan the rest.

It works on Linux, macOS and Windows and can be run three ways:

| Invocation | Binary |
|---|---|
| `helm-debug …` | `helm-debug` |
| `kubectl helm-debug …` | `kubectl-helm_debug` on `PATH` |
| `helm debug …` | Helm plugin |

> Helm-record commands do not apply to ArgoCD apps: ArgoCD renders charts with `helm template` and
> keeps no release records, so there is nothing for them to read. Use `argo resources` for ArgoCD
> Applications. The other commands target releases installed by the Helm CLI or Flux helm-controller.

## Install

### Binaries

Download the archive for your platform from the
[latest release](https://github.com/aakuz/helm-debug/releases/latest). It contains both
`helm-debug` and `kubectl-helm_debug` (`.exe` on Windows). Put them on your `PATH`.

From source (Go 1.27+):

```bash
go install github.com/aakuz/helm-debug/cmd/helm-debug@latest
```

To also use it as a kubectl plugin, copy or link the same binary as `kubectl-helm_debug`.

### Helm plugin

Pick the tarball for your OS and architecture (`linux|darwin|windows` × `amd64|arm64`):

```bash
# Helm 4 (plugins are not signed yet, so verification has to be skipped)
helm plugin install --verify=false \
  https://github.com/aakuz/helm-debug/releases/latest/download/helm-debug-plugin-darwin-arm64.tgz

# Helm 3
helm plugin install \
  https://github.com/aakuz/helm-debug/releases/latest/download/helm-debug-plugin-linux-amd64.tgz
```

Remove with `helm plugin uninstall debug`.

### Docker

A multi-arch image (`linux/amd64`, `linux/arm64`) is published to `ghcr.io/aakuz/helm-debug` on every release,
tagged `vX.Y.Z` and `latest`. It is built `FROM scratch` and holds only the static binary and the CA bundle, and
runs as the non-root user `65532`. It works with a read-only root filesystem.

```bash
# kubeconfig mounted from the host (HOME is /, so the default path is /.kube/config)
docker run --rm -v ~/.kube:/.kube:ro ghcr.io/aakuz/helm-debug:latest list -A
docker run --rm -v ~/.kube:/.kube:ro ghcr.io/aakuz/helm-debug:latest history backend -n prod

# in-cluster: the service account is picked up automatically, no kubeconfig needed
kubectl run helm-debug --rm -it --restart=Never --image=ghcr.io/aakuz/helm-debug:latest -- list -A
```

The image runs as uid 65532, so a kubeconfig that is readable only by you (mode 600) cannot be read from the
mount; run the container as yourself with `docker run --user "$(id -u)" ...` or mount a copy.

The service account of an in-cluster pod needs the read access described in [RBAC](#rbac).
Cloud kubeconfigs that call a helper binary (`aws`, `gcloud`, …) do not work in the image, since it holds no other
executables; use a token-based kubeconfig or the in-cluster mode there.

## Usage

All commands accept the usual kubectl flags (`--context`, `--kubeconfig`, `-n`, …) plus:

| Flag | Meaning |
|---|---|
| `-o, --output table\|json\|yaml` | Output format (default `table`) |
| `--storage secret\|configmap` | Helm storage driver (default `$HELM_DRIVER`, else `secret`) |
| `--concurrency N` | Parallel API requests (default 8) |
| `-v, --verbose` | Debug logging to stderr (also `HELM_DEBUG=true`) |
| `--show-secrets` | Show Secret `data` values in `drift`, `diff` and `lint` instead of masking them (default off) |

When run as `helm debug`, Helm passes its global flags (`-n`, `--kube-context`, `--kubeconfig`,
`--kube-token`, …) through `HELM_*` environment variables. `helm-debug` picks them up as defaults
in every mode, and explicit flags take precedence.

### resources

```console
$ helm-debug resources backend -n prod
Release prod/backend revision 2 (deployed)

KIND         NAMESPACE  NAME             HOOK         STATUS        OWNERSHIP
ClusterRole  -          backend-reader   -            present       ok
ConfigMap    shared     backend-config   -            present       mismatch (prod/frontend managed-by=Helm)
Deployment   prod       backend          -            present       ok
Service      prod       backend          -            present       missing
Widget       -          backend-widget   -            unknown-kind  -
Job          prod       backend-migrate  pre-upgrade  absent        -

error: Widget/backend-widget: no matches for kind "Widget" in version "example.com/v1"

Suggested fixes (let Helm adopt the objects):
  kubectl -n shared annotate ConfigMap/backend-config meta.helm.sh/release-name=backend meta.helm.sh/release-namespace=prod --overwrite
  …
```

`--revision N` inspects an older revision. Hooks are listed, but their absence is not treated as a
problem because hooks are usually deleted by their delete policy.

Objects with a `deletionTimestamp` are shown as `terminating`. Below the table, a `Terminating objects:`
block explains the finalizers each one still carries: well-known ones say what they wait for, others
name the controller and the Deployments that run it (finalizers of built-in
`kubernetes.io`/`k8s.io` controllers are not looked up). A `Clearing finalizers` block prints (never runs)
the `kubectl patch` commands that remove them, with a warning that this skips the controller's cleanup;
objects held only by well-known finalizers get none, since the fix is to resolve what they wait for.
Terminating objects make the exit code 2, except hooks. Listing Deployments needs optional `list` on
`deployments.apps` in all namespaces; without it the line says `not checked` and the command still succeeds.

```console
$ helm-debug resources app -n prod
Release prod/app revision 1 (deployed)

KIND                   NAMESPACE  NAME            HOOK  STATUS       OWNERSHIP
ConfigMap              prod       config          -     present      ok
Deployment             prod       api             -     terminating  ok
PersistentVolumeClaim  prod       data            -     terminating  ok
Service                prod       web             -     terminating  ok
Widget                 -          backend-widget  -     terminating  ok

Terminating objects:
  Deployment prod/api: deletion requested 10m ago
    (no finalizers - waiting for the API server or the garbage collector)
  PersistentVolumeClaim prod/data: deletion requested 3h ago
    kubernetes.io/pvc-protection: waits for: no Pod to use the PersistentVolumeClaim any more
  Service prod/web: deletion requested 5m ago
    helm.toolkit.fluxcd.io/finalizer: set by controller helm.toolkit.fluxcd.io; Deployments named helm*: flux-system/helm-controller
  Widget backend-widget: deletion requested 2d ago
    example.com/cleanup: set by controller example.com; Deployments named example*: none - the controller may be uninstalled

Clearing finalizers (last resort - removing a finalizer skips the controller's cleanup; first check that the controller is gone):
  kubectl -n prod patch Service/web --type=merge -p '{"metadata":{"finalizers":null}}'
  kubectl patch Widget/backend-widget --type=merge -p '{"metadata":{"finalizers":null}}'
```

### drift

```console
$ helm-debug drift backend -n prod
Release prod/backend revision 2

KIND        NAMESPACE  NAME     STATUS   CHANGED FIELDS
Deployment  prod       backend  drifted  /spec/replicas

--- Deployment prod/backend (drifted)
@@ -4,4 +4,4 @@
   name: backend
   namespace: prod
 spec:
-  replicas: 2
+  replicas: 3
```

Compares the latest stored manifest with live objects using read-only GET requests. Missing
objects and changed or removed declared fields count as drift. Changed fields are reported as
JSON pointers, and each drifted object is followed by a unified diff of the declared (expected)
fields against the live ones, built with the same rules as the comparison below (live-only fields
do not show up). Secret `data` values are masked as in `diff` (`<masked>`, `<masked:old>` for the
declared value, `<masked:new>` for the live one) unless `--show-secrets` is set. `-o json` and
`-o yaml` expose the resource statuses, changed paths and a `diff` string for each drifted row.

`drift --values` prints, instead of the table, a values-like YAML of the live values at the drifted
paths: one document per drifted object, separated by `---` and preceded by a `# Kind namespace/name`
comment, with a `# removed: /path` comment for fields missing from the live object. A drifted path
inside a list includes the whole live list. Secret values print as `<masked>` unless
`--show-secrets` is set, in which case they appear base64-encoded as stored (`stringData` is folded
into `data`). Absent objects and lookup errors appear as `# absent:` / `# error:` comments. The
output is not mapped to chart values keys: the manifest is already rendered, so you map the fields
to your values by hand. The flag is ignored with `-o json` or `-o yaml`, which already carry the
data. The exit code is unchanged.

Status and server-managed metadata (such as `managedFields`, `resourceVersion`, UID and timestamps)
are ignored. Fields present only on live objects are ignored to avoid reporting API defaults and
controller additions. ConfigMap/Secret payload maps (`data` and ConfigMap `binaryData`) are
compared in full, including added keys. Other additions outside the declared fields are not
detected. Kubernetes resource quantities in standard workload and storage fields are compared by
value (for example, `100m` CPU equals `0.1`). Lists are compared in order, including their length;
list reordering can be reported as drift. Secret
`stringData` is compared against its stored `data` representation. Hooks are excluded because Helm
commonly deletes them after execution. This compares stored intent, not a newly rendered chart.

A drifted object whose drifted paths touch an immutable field (see `diff`) also gets an `immutable`
object (`fields`, `reference`, `command`, `note`), and the same `Immutable fields` block is printed
after the table, with a header saying that the live value differs from the release. The status stays
`drifted`. Only declared fields count, so values added or defaulted by controllers never trigger it.

Exit code is 0 when in sync, 2 for drift, and 1 for lookup or manifest errors (including unknown
kinds). An execution error takes precedence over drift when both occur.

`--ignore KIND:POINTER` skips a field on both the declared and the live object, so it never counts as
drift. It is repeatable; `KIND` must match the object's kind exactly (case-sensitive), `*` matches any
kind, and `POINTER` is an RFC 6901 JSON pointer that starts with `/` (`~1` is `/`, `~0` is `~`). Quote
the value in the shell, because of `*`. A numeric list index removes the element at that position on each side, so when the declared and live lists differ in order or length (for example an injected sidecar container) it can skip different elements; prefer pointers to map keys. An invalid value fails before any cluster call. Ignored fields
never appear in the changed fields, the diff, the `Immutable fields` block or `--values`.

```console
$ helm-debug drift web -n prod --ignore 'Deployment:/spec/replicas' --ignore '*:/metadata/annotations/sidecar.istio.io~1status'
Release prod/web revision 4

KIND        NAMESPACE  NAME  STATUS   CHANGED FIELDS
Deployment  prod       web   drifted  /spec/template/spec/image

Ignored fields:
  Deployment prod/web /spec/replicas (--ignore)
  Deployment prod/web /metadata/annotations/sidecar.istio.io~1status (--ignore)
```

Replicas of a Deployment or StatefulSet targeted by a HorizontalPodAutoscaler are ignored
automatically: `drift` lists the HPAs in each namespace of those workloads (`autoscaling/v2`) and
matches `scaleTargetRef` by kind and name. The HPA owns `spec.replicas`, so a mismatch is not drift:

```console
$ helm-debug drift web -n prod
Release prod/web revision 4

KIND        NAMESPACE  NAME  STATUS     CHANGED FIELDS
Deployment  prod       web   in-sync

Ignored fields:
  Deployment prod/web /spec/replicas (managed by HPA web)
```

If the HPA list is forbidden or fails, `drift` still runs with no automatic ignore, the exit code is
unchanged, and a warning is printed (`warning: cannot list HorizontalPodAutoscalers in prod: ...;
spec.replicas of scaled workloads is compared`). Listing HPAs needs `list` on
`horizontalpodautoscalers` in `autoscaling`. A row lists a rule only when its pointer exists on the
declared or the live object. With `-o json` or `-o yaml`, each row carries an `ignored` list of
`path` and `reason`, and the result carries top-level `warnings`.

### crds

```console
$ helm-debug crds api -n prod
Release prod/api revision 3

NAME                 SOURCE                 STATUS    CHART VERSIONS  CLUSTER VERSIONS  STORED      CONVERSION
certs.example.com    api/crds/certs.yaml    in-sync   v1*             v1*               v1          Webhook cert-manager/cert-manager-webhook
gadgets.example.com  api/crds/gadgets.yaml  in-sync   (v1beta1),v1*   (v1beta1),v1*     v1beta1,v1  None
things.example.com   templates              absent    v1*             -                 -           -
widgets.example.com  api/crds/widgets.yaml  outdated  v1,v2*          v1*               v1          None

* storage version, (v) not served

--- CustomResourceDefinition widgets.example.com (outdated)
@@ -10,10 +10,4 @@
       openAPIV3Schema:
         type: object
     served: true
-    storage: false
-  - name: v2
-    schema:
-      openAPIV3Schema:
-        type: object
-    served: true
     storage: true

note: widgets.example.com: storage version is v1 in the cluster, v2 in the chart
```

Helm installs the files under a chart's `crds/` directory only on first install and never upgrades
them, so after a chart upgrade the cluster CRD can lack fields or versions the controller expects.
This compares the CRDs of a release revision (from `crds/` and from `templates/`) with the cluster,
by spec only, as `drift` does (the conversion webhook `caBundle` is ignored as well). Each CRD is `in-sync`, `outdated` (followed by a diff of the chart's
and the cluster's spec), `absent` (not in the cluster) or `error` (lookup failed). The table shows the
versions on both sides (`*` marks the storage version, parentheses a version that is not served), the
versions stored objects were written in, and the conversion strategy.

Notes cover two things a spec diff does not make obvious: a stored version the chart's CRD drops (the
API server rejects the CRD until the objects are migrated and the version is removed from
`status.storedVersions`), and a storage version that differs between cluster and chart. Notes do not
change the exit code. `--revision N` inspects an older revision (default latest); `-o json` and
`-o yaml` return the same data. Subchart `crds/` files are not checked, because stored release records
do not keep subcharts. Exits with 2 when a CRD is absent or outdated and 1 on lookup errors.

### diff

```console
$ helm-debug diff backend 1 2 -n prod
Release prod/backend revisions 1 -> 2

Manifest:
KIND        NAMESPACE  NAME     STATUS
Deployment  -          backend  changed

--- Deployment backend (changed)
@@ -3,4 +3,4 @@
 metadata:
   name: backend
 spec:
-  replicas: 2
+  replicas: 3

Values:
@@ -1,2 +1,2 @@
 image: backend
-replicas: 2
+replicas: 3
```

Compares the stored manifests and the user-supplied values (`helm get values`) of two revisions.
Objects are matched by apiVersion, kind, namespace and name and reported as `added`, `removed` or
`changed`, with a unified-style diff of each object's YAML. Hooks are excluded, as in `drift`.
Secret `data` and `stringData` values are masked unless `--show-secrets` is set: unchanged values
print as `<masked>`, and a value that changed prints as `<masked:old>` and `<masked:new>`. User
values are shown as stored, so do not keep secrets in them. `-o json` and `-o yaml` return the objects with their status and diff text,
and the values diff. Only storage records are read, never live objects.

An object whose change touches a field Kubernetes rejects in place gets the status `immutable`
instead of `changed`. Below the table, an `Immutable fields` block lists the fields, the API reference
and a `kubectl` command that would recreate the object (with `--cascade=orphan` for StatefulSets, which
keeps the Pods and claims). The command is printed, never run. So `diff RELEASE CURRENT TARGET` shows
whether a rollback will fail with `field is immutable`. Covered fields: Deployment, ReplicaSet and
DaemonSet `selector`; StatefulSet `podManagementPolicy`, `selector`, `serviceName`, `volumeClaimTemplates`;
Job `completionMode`, `podFailurePolicy`, `selector`, `template`; Service `clusterIP`, `clusterIPs`; PersistentVolumeClaim
`accessModes`, `dataSource`, `dataSourceRef`, `selector`, `storageClassName`, `volumeMode`, `volumeName`; StorageClass
`parameters`, `provisioner`, `reclaimPolicy`, `volumeBindingMode`; RoleBinding and ClusterRoleBinding `roleRef`.

```console
$ helm-debug diff api 1 2 -n prod
KIND         NAMESPACE  NAME     STATUS
Deployment   prod       api      changed
Job          prod       migrate  immutable
Service      prod       db       immutable
StatefulSet  prod       db       immutable

Immutable fields (Kubernetes rejects the change in place: "field is immutable"):
  Job prod/migrate: /spec/template
    reference: https://kubernetes.io/docs/reference/kubernetes-api/workload-resources/job-v1/#JobSpec
    to apply it (not run): kubectl -n prod delete job/migrate
      also deletes its Pods, so the workload is down until the next upgrade or rollback recreates it
  Service prod/db: /spec/clusterIP
    reference: https://kubernetes.io/docs/reference/kubernetes-api/service-resources/service-v1/#ServiceSpec
    to apply it (not run): kubectl -n prod delete service/db
      the next upgrade or rollback recreates it
  StatefulSet prod/db: /spec/serviceName, /spec/volumeClaimTemplates
    reference: https://kubernetes.io/docs/reference/kubernetes-api/workload-resources/stateful-set-v1/#StatefulSetSpec
    to apply it (not run): kubectl -n prod delete statefulset/db --cascade=orphan
      keeps the Pods and PersistentVolumeClaims; the recreated StatefulSet adopts the Pods only if its selector still matches them, and existing claims keep their old spec
```

Exit code is 0 whether or not the revisions differ; unknown revisions and other errors exit 1.

### find

```console
$ helm-debug find deployment/backend -n prod
Live object prod/Deployment/backend: present, annotated with release prod/backend

RELEASE NAMESPACE  RELEASE  REVISION  STATUS    UPDATED              OBJECT NAMESPACE  HOOK
prod               backend  2         deployed  2026-10-18 04:00:00  prod              -
```

The command first reads the `meta.helm.sh/release-*` annotations of the live object and checks
that the annotated release really declares it. If that gives no answer, it scans release records
in all namespaces: object metadata is listed page by page, and only the latest revision of each
release is decoded, unless you pass `--all-revisions`. `KIND` accepts kinds, plurals and short
names (`deploy`, `svc`, `cm`). `-A` matches the object in any namespace.

### list

```console
$ helm-debug list -A
NAME     NAMESPACE  REVISION  UPDATED              STATUS    CHART          APP VERSION
backend  prod       3         2026-10-18 05:00:00  failed    backend-1.3.0  2.0
web      prod       2         2026-10-18 04:00:00  deployed  web-1.2.0      2.0
```

Works like `helm list` but reads the release records straight from the cluster, so it also works when Helm
cannot run. Releases are sorted by name; `-A` lists all namespaces. Only deployed and failed releases are shown
by default, `--all` adds superseded, uninstalled and pending ones, so a release stuck in `pending-*` needs `--all`.

### history

```console
$ helm-debug history backend -n prod
REVISION  UPDATED              STATUS      CHART          APP VERSION  DESCRIPTION
2         2026-10-18 04:00:00  deployed    backend-1.2.0  2.0          -
3         2026-10-18 05:00:00  failed      backend-1.3.0  2.0          Upgrade "backend" failed: timed out waiting for the condition
```

Revisions are listed in Helm's order: oldest first, the latest at the bottom. `--max N` keeps the N latest.
`find --all-revisions` uses the same order.

Without a release name, `history` prints the revisions of all releases in the namespace (`-n`) or in all
namespaces (`-A`) as one timeline, newest first, so what changed last is at the top. `--since DURATION` keeps
revisions updated within the period, `--status` (repeatable) keeps the given statuses, and `--max N` keeps the N
newest after the other filters. `-A`, `--since` and `--status` cannot be combined with a release name. For example,
`helm-debug history -A --since 2h --status failed` lists the failed revisions of the last two hours across the cluster.

```console
$ helm-debug history -A
NAMESPACE  RELEASE  REVISION  UPDATED              STATUS      CHART      APP VERSION  DESCRIPTION
prod       web      2         2026-10-18 11:00:00  failed      web-1.2.0  2.0          Upgrade "web" failed: timed out waiting for the condition
dev        api      1         2026-10-18 10:00:00  deployed    api-1.1.0  2.0          -
prod       web      1         2026-10-18 09:00:00  superseded  web-1.1.0  2.0          -
```

### stuck

```console
$ helm-debug stuck -A
NAMESPACE  RELEASE  REVISION  STATUS                AGE  FIX
dev        fresh    1         pending-install       9h   helm uninstall fresh -n dev
prod       backend  3         pending-upgrade       7h   helm rollback backend 2 -n prod
prod       cache    4         uninstalling          2h   helm uninstall cache -n prod
prod       search   3         no-deployed-revision  1d   helm rollback search 2 -n prod
prod       legacy   1         no-deployed-revision  3d   kubectl delete secret -n prod -l owner=helm,name=legacy
```

`stuck` checks the latest revision of every release and reports these states:

- `pending-install`, `pending-upgrade`, `pending-rollback`: an operation stopped before it finished.
  The fix is `helm rollback` to the last good revision, or `helm uninstall` after a failed first install.
- `uninstalling`: `helm uninstall` started and did not finish, usually because a hook or a finalizer
  blocks it. The fix is `helm uninstall NAME -n NS` again. If a hook hangs, `helm uninstall NAME -n NS --no-hooks`
  skips the hooks; `helm-debug resources NAME` shows the objects still `terminating` and their finalizers.
- `no-deployed-revision`: no revision of the release is `deployed`, so `helm upgrade` fails with
  `has no deployed releases`. Nothing is running, so this state is reported at any age. The fix is the first
  of these that applies:
  1. A `superseded` revision exists: `helm rollback NAME REV -n NS` to the highest one. Rollback restores that
     revision's config, which may be older than the one that last ran, so `helm upgrade` works again.
  2. The latest revision is `uninstalled` (the release was uninstalled with `--keep-history`): `helm uninstall
     --keep-history` already deleted the release's objects, and only objects annotated `helm.sh/resource-policy: keep`
     survive. Deleting the kept records only drops the stored history so the name can be reused. Delete them with
     `helm uninstall NAME -n NS`, or with `kubectl delete secret -n STORAGE_NS -l owner=helm,name=NAME` (or
     `configmap` with `--storage configmap`). Only `resource-policy: keep` leftovers need `helm-debug lost-found`.
     `STORAGE_NS` is the namespace where the records are stored, which can
     differ from the release namespace.
  3. Otherwise, for example when every revision failed: `helm uninstall NAME -n NS`, which removes the release
     and the objects it manages.

Releases whose latest revision is `pending-*` or `uninstalling` are skipped if the state began less than
`--older-than` ago (default `5m`), because the operation may still be running. `--older-than` does not apply to
`no-deployed-revision`. A release with a failed latest revision is not reported while an older revision is still
`deployed`, because Helm keeps that revision active. `stuck` exits with 2 when it reports a release.

### lost-found

```console
$ helm-debug lost-found -A
RELEASE NAMESPACE  RELEASE  KIND         NAMESPACE  NAME
dev                orphan   ConfigMap    dev        orphan-cfg
prod               gone     ClusterRole  -          gone-reader
prod               gone     Deployment   prod       gone
```

Matches every object labeled `app.kubernetes.io/managed-by=Helm` and annotated with
`meta.helm.sh/release-name` against the release records of all namespaces. Namespaced kinds
are checked in the current namespace, or everywhere with `-A`; cluster-scoped objects (ClusterRole, …)
are attributed to the namespace of the release they claim and shown only for that namespace. Objects
without the release annotation are skipped, since the release they belong to cannot be named.
Kinds that cannot be listed (for example for lack of permissions) are reported as warnings.

The scan makes one request per resource kind, so in a terminal it shows a `Scanning N/M resource kinds`
status line on stderr. The line is erased when the scan ends and is not printed when stderr is
redirected.

### hooks

```console
$ helm-debug hooks backend -n prod --logs 5
Release prod/backend revision 2

NAME             KIND  EVENT        WEIGHT  DELETE-POLICY   PHASE    LAST RUN  STATUS   DETAILS
backend-migrate  Job   pre-upgrade  5       hook-succeeded  Running  2m ago    running  active 1, failed 2

Warning events (last hour):
LAST SEEN  OBJECT                     REASON   COUNT  MESSAGE
30s        Pod/backend-migrate-x7k2p  BackOff  4      Back-off restarting failed container migrate

Logs of backend-migrate-x7k2p (container migrate):
  running migrations
  error: relation "users" already exists
```

`--revision N` inspects an older revision. A hook Job or Pod is an orphan when it still exists although
its last run finished and its delete policy (`hook-succeeded` or `hook-failed`) asks for removal after
that outcome. Objects kept by policy or by Helm's default `before-hook-creation` are not orphans.

A hook Job or Pod that has not finished has status `running`: it is the hook Helm is waiting on. DETAILS
shows the active and failed pod counts of a hook Job. Warning events of the last hour about the hook Jobs,
their pods and hook Pods are listed, as in `health`. `--logs N` prints the last N log lines of every
started container of the hook pods (previous run for a restarted container), with the same output as
`health --logs`. When a hook object is absent, DETAILS says whether its delete policy explains it: removed
by `hook-succeeded` after success or `hook-failed` after failure, the hook has not run, or not explained
(`before-hook-creation` only deletes it when the hook runs again). Running or failed hooks, events and
absent objects do not change the exit code; it is 2 only for orphans or lookup errors.

### tests

```console
$ helm-debug tests backend -n prod --logs 5
Release prod/backend revision 2

NAME                KIND  RESULT     DURATION  EXIT  DETAILS
backend-smoke-test  Pod   failed     12s       1
backend-db-test     Job   succeeded  40s       0     active 0, failed 1

Logs of backend-smoke-test-q4v8z (container smoke):
  connecting to backend:8080
  GET /healthz returned 500
```

`tests` shows the test hooks (`helm.sh/hook: test`, and `test-success` from Helm 2) of a revision that
`helm test` runs. Only Pods and Jobs are listed. For each test:

- RESULT is `succeeded`, `failed`, `running`, `not run`, or `error` when the object cannot be looked up.
- DURATION runs from the first pod start to the last container end, or to now while the test runs.
- EXIT is the exit code of the regular containers of the pod: the first non-zero code, else 0. For a Job it
  is the newest pod, since a Job retries with new pods.
- DETAILS shows the active and failed pod counts of a Job. A deleted test says `deleted; result from the
  release record`, and a test that never ran says `not created`.

A test whose object was removed, for example by its delete policy, shows the result Helm recorded for its
last run. Warning events of the last hour about the test objects and their pods are listed below the
table. `--logs N` (0 to 1000) adds the last N lines of every started container of the test pods, cleaned
like the logs of `health`.

The command cannot tell an earlier run from a new one. A test that finished before counts as finished until
`helm test` replaces its pod.

`--wait` (`-w`) follows a test run that `helm test` started elsewhere. It polls every `--interval` (default
`2s`) until no test is running or waiting to be run. It prints `[HH:MM:SS +AGE] running` or `finished`, and
the table at the first poll and whenever the state changes:

```console
$ helm-debug tests backend -n prod -w --timeout 10m
[10:02:11 +0s] running
Release prod/backend revision 3

NAME                KIND  RESULT   DURATION  EXIT  DETAILS
backend-smoke-test  Pod   running  4s

[10:02:40 +29s] finished
Release prod/backend revision 3

NAME                KIND  RESULT     DURATION  EXIT  DETAILS
backend-smoke-test  Pod   succeeded  12s       0
```

Add `--tail` (it needs `--logs`) to print only the log lines that were not shown before. When `--timeout`
(default `5m`) passes first, the command prints a line such as `[12:05:00 +5m] timed out after 5m0s, 1 test(s) not finished`
after a blank line and exits with 2. A `not run` test is waited for too, so start `--wait` after `helm test` has begun. If `helm test`
never runs, the wait ends at the timeout. With `-o json` or `-o yaml`, `--wait` prints only the final state.

Exit codes: 0 when every test succeeded or none was run (`not run` alone is not a problem), 2 when a test
failed, is still running or cannot be looked up (or `--wait` timed out), and 1 for errors that stop the
command, such as an unknown release. `tests` only reads. It never runs a test.

| Flag | Meaning |
|---|---|
| `-r, --revision N` | Release revision to inspect (default latest) |
| `--logs N` | Last N log lines of every started container of the test pods (0 to 1000, default off) |
| `-w, --wait` | Poll until no test is running or waiting to be run |
| `--tail` | With `--wait` and `--logs`: print only new log lines |
| `--timeout D` | With `--wait`: give up after D (default `5m`) and exit with 2 |
| `--interval D` | With `--wait`: time between polls (default `2s`) |

`--tail` needs both `--wait` and `--logs`, and `--timeout` and `--interval` need `--wait`.

With `-o json` each test is an object with `name`, `kind`, `namespace`, `result`, `phase` (the phase Helm
recorded), `status`, `durationSeconds`, `exitCode`, `active`, `failed`, `error` and `logs`. The top level
has `release`, `namespace`, `revision`, `tests`, and `events` and `eventsError` for the warning events.
Empty fields are left out.

```json
{
  "release": "backend",
  "namespace": "prod",
  "revision": 2,
  "tests": [
    {
      "name": "backend-smoke-test",
      "kind": "Pod",
      "namespace": "prod",
      "result": "failed",
      "phase": "Failed",
      "status": "present",
      "durationSeconds": 12,
      "exitCode": 1
    }
  ]
}
```

### values

```console
$ helm-debug values backend -n prod --revision 2 --output-file values.yaml
```

Prints the user-supplied values of a revision (default latest) as plain YAML, ready for
`helm upgrade -f` or `helm template -f`. `--all` prints the computed values, the chart defaults
merged with the user values. `-o json` prints JSON and `--output-file PATH` writes the values to a
file (mode 0600) instead of stdout. Values may contain secrets, so a warning is printed to stderr;
they are never logged, not even with `--verbose`.

`--unknown` reports user-supplied keys that neither the chart defaults nor `values.schema.json` define,
which finds typos and keys removed by a newer chart. Each one shows the closest known key at the same
level as a hint. Keys under `global`, and anything under a map the chart leaves open (an empty `{}` or
null default, or a schema with `additionalProperties`), are not reported. Subchart keys are listed as
not checked, since subchart defaults are not stored in the release record. The check is offline and
cannot prove that a template reads a key. Only key paths are printed, never values. `-o json|yaml` works;
`--all` and `--output-file` do not. Exit code is 2 when unknown keys are found.

```console
$ helm-debug values api -n prod --unknown
KEY            HINT
image.tagg     image.tag
replicaCont    replicaCount

not checked: postgresql (subchart defaults are not stored in the release record)
note: offline check; a key the chart defines may still be unused by its templates
```

### flux status

```bash
helm-debug flux status podinfo -n flux
```

Resolves a Flux HelmRelease to the Helm release it manages: `spec.releaseName`, else `[targetNamespace-]name`
shortened the way helm-controller does when it is longer than 53 characters. The release records are read from
`spec.storageNamespace`, else from the HelmRelease namespace, so `-n` is the HelmRelease namespace. The output
shows the HelmRelease conditions followed by the revision history, and prints the unlock command when the latest
revision is pending.

It also shows what helm-controller does after the last failure (`Remediation` and `Next`: failure counters, retries,
strategy, `remediateLastFailure`), follows the chart source chain (`chartRef`, or the HelmChart generated from
`spec.chart`, then its HelmRepository, GitRepository, Bucket or OCIRepository), checks that each `valuesFrom`
ConfigMap or Secret exists and has its key (values are never printed), and checks that each `dependsOn`
HelmRelease exists and is Ready, including dependency cycles. The `readyExpr` of a `dependsOn` entry is not
evaluated. Each check is a row of a SOURCE, VALUES FROM or DEPENDS ON table. A missing CRD, object or key is a
failed row, not a command error; a missing optional `valuesFrom` entry passes.

```text
HelmRelease:       flux/podinfo
Release:           apps-podinfo
Release namespace: apps
Storage namespace: flux

TYPE         STATUS  REASON                   MESSAGE
Ready        True    ReconciliationSucceeded  Helm upgrade succeeded
Released     True    UpgradeSucceeded         Helm upgrade succeeded
Reconciling  False   ReconciliationSucceeded  Helm upgrade succeeded

Last attempt:      upgrade 1.2.0
Remediation:       upgrade failures 0/3, install failures 0/0, strategy rollback, remediateLastFailure true
Next:              none

SOURCE                              READY  REVISION  MESSAGE
HelmChart flux-system/flux-podinfo  True   1.2.0
HelmRepository flux-system/podinfo  True   7d2a9f0c

VALUES FROM                         KEY          STATUS  MESSAGE
ConfigMap flux/podinfo-values       values.yaml  ok

DEPENDS ON  READY  MESSAGE
flux/redis  True

REVISION  UPDATED              STATUS      CHART               APP VERSION  DESCRIPTION
1         2026-10-18 03:00:00  superseded  apps-podinfo-1.1.0  2.0          -
2         2026-10-18 04:00:00  deployed    apps-podinfo-1.2.0  2.0          -
```

### manifests

```console
$ helm-debug manifests backend -n prod --revision 2 --hooks --output-dir ./manifests
```

Prints the manifest Helm stored for a revision (default latest) as multi-document YAML, exactly as
rendered and installed, like `helm get manifest`. It is the stored manifest, not live state; use
`drift` to compare with the cluster. `--hooks` appends the hook manifests, each with its `# Source:`
line, like `helm get hooks`. `--output-dir DIR` writes one file per object named
`<kind>-<namespace>-<name>.yaml` (the namespace part is left out when the manifest does not set one;
documents without kind or name become `document-N.yaml`), with mode 0600, and prints the written
paths. `-o` does not apply: output is always YAML. When a Secret is included, a warning is printed to
stderr, since Secret data is only base64-encoded. Exits with 1 if the release or revision does not exist.

### notes

```console
$ helm-debug notes backend -n prod --revision 2
```

Prints the NOTES.txt Helm stored for a revision (default latest) as plain text, like `helm get notes`
but without its `NOTES:` header. `-o json` and `-o yaml` print `{release, namespace, revision, notes}`.
Notes are chart-controlled text, so terminal escape sequences, control characters (except newline and
tab) and Unicode format characters are removed in every output format. Empty notes print nothing and
exit 0. Exits with 1 if the release or revision does not exist.

### storage

```console
$ helm-debug storage web -n prod
```

Finds the storage records of a release by object name `sh.helm.release.v1.RELEASE.vN` in both the secret and configmap drivers, not by labels, and reports per record what is wrong: missing or wrong name, owner, version or status labels; a key that disagrees with its label or body; duplicate version labels; undecodable records; records stored by the driver Helm does not use. `--storage` or `HELM_DRIVER` selects the driver Helm uses, and the output says which one set it. It names the next key `v<latest+1>` and, when that record already exists, prints its labels, creation time and size: that record is the cause of `UPGRADE FAILED: release: already exists` ([helm/helm#13101](https://github.com/helm/helm/issues/13101)). It prints `kubectl delete` and `kubectl label --overwrite` fixes and never runs them. `-o json` and `-o yaml` return the same data. Exits with 2 when a problem is found and 1 when the release has no record in either driver. An empty result does not rule out a concurrent upgrade, which leaves no trace in storage: see `stuck`.

```text
Release web in namespace prod, storage driver secret (default)
Helm sees revisions up to 4; the next upgrade writes sh.helm.release.v1.web.v5, which already exists: this record causes "release: already exists".
  labels: createdAt=1792306800, name=web, status=pending-upgrade, version=5  created: 2026-10-18 07:00:00  size: 124 bytes

DRIVER  OBJECT                     REVISION  STATUS           VISIBLE  CREATED              SIZE  PROBLEMS
secret  sh.helm.release.v1.web.v1  1         superseded       yes      2026-10-18 03:00:00  120   -
secret  sh.helm.release.v1.web.v2  2         superseded       yes      2026-10-18 04:00:00  120   -
secret  sh.helm.release.v1.web.v3  3         superseded       yes      2026-10-18 05:00:00  120   -
secret  sh.helm.release.v1.web.v4  4         deployed         yes      2026-10-18 06:00:00  120   -
secret  sh.helm.release.v1.web.v5  5         pending-upgrade  no       2026-10-18 07:00:00  124   next revision: Helm writes this key on the next upgrade; missing label owner

Fixes (not run):
  kubectl delete secret sh.helm.release.v1.web.v5 -n prod
```

### snapshot

```console
$ helm-debug snapshot api -n prod
Warning: the snapshot contains release records and values, which may contain secrets; it is written with mode 0600
PART        STATUS   DETAIL
records     ok
history     ok
values      ok
values-all  ok
manifests   ok
resources   ok
drift       error    <error text>
health      ok
hooks       ok
flux        skipped  the HelmRelease CRD (helm.toolkit.fluxcd.io) is not installed in the cluster
argo        skipped  the Application CRD (argoproj.io) is not installed in the cluster
events      ok
pods        ok
logs        ok

Snapshot written to api-snapshot-20261130T100000Z
```

`snapshot` collects the evidence of a release in one place without changing the cluster. It runs the
`history`, `values`, `manifests`, `resources`, `drift`, `health`, `hooks`, `flux status` and `argo resources`
commands for the release and stores their output, and adds the release records, the Warning events of the
release namespaces, the pods of its workloads (CronJob pods through the Jobs the CronJob owns) with their events and their full logs. Each part is independent:
a failing part is marked `error` in the table and in `meta.json`, gets a `<part>.error.txt` file, and the
snapshot continues. Problems that the commands report (drift, unhealthy pods) are recorded as normal output.
A part is `skipped` when Flux or ArgoCD is not installed or the object is not found; a skipped part writes no file.
`flux.json` and `argo.json` look only for a HelmRelease or an Application named RELEASE in the release namespace.
A HelmRelease in `flux-system` or an Application in `argocd` is reported as `skipped`, so run
`flux status NAME -n NS` or `argo resources APP -n NS` yourself for those.

By default it writes `./<release>-snapshot-<UTC time>`, a directory that must not exist or must be empty. Its mode
is set to 0700 even when an empty directory already existed. `--output-dir DIR` chooses the directory. `--archive FILE.tgz` writes a gzip-compressed tar with a single
top directory and nothing else on disk; the file must not exist. The two flags are mutually exclusive. `-o json`
or `-o yaml` prints the `meta.json` document instead of the table. Exit code is 0 when the snapshot is written,
even if some parts failed, and 1 when the release does not exist or the snapshot cannot be written.

```text
api-snapshot-20261130T100000Z/
├── meta.json                 helm-debug version, time, release, namespace, revision, storage, context, server, user, parts
├── records/
│   └── sh.helm.release.v1.api.v3.yaml   release Secrets or ConfigMaps, ready for kubectl create -f
├── history.json
├── values.json               user-supplied values
├── values-all.json           values --all
├── manifests.yaml            stored manifest with hooks
├── resources.json
├── drift.json
├── health.json
├── hooks.json
├── flux.json
├── argo.json
├── events.json               Warning events of the release namespaces
├── pods/
│   └── prod/
│       ├── api-6c8f9d7b5-x2k4p.json
│       └── api-6c8f9d7b5-x2k4p.events.json
├── logs/
│   └── prod/
│       └── api-6c8f9d7b5-x2k4p/
│           ├── api.log
│           └── api.previous.log   the log before the last restart, if the container restarted
└── drift.error.txt           a failed part; the other parts are still written
```

Failed log reads are recorded as `logs/<ns>/<pod>/<container>[.previous].log.error.txt`.

Logs are read from the start and stop at 1 MiB per container, so a long log keeps its beginning and loses its end.
A truncated log ends with the line `[helm-debug: log truncated at 1 MiB; the end of the log is missing]`. For the
end of a log, use `health --logs N` or `kubectl logs --tail`.

The files hold release records and values, which can contain secrets: Secret data in the records is only
base64-encoded, and values may hold passwords. Keep the snapshot private and do not attach it to tickets or
shared CI artifacts. To use it in CI, store the archive only when the upgrade fails:

```bash
helm upgrade api ./chart -n prod || { helm-debug snapshot api --archive snapshot.tgz; exit 1; }
```

The `exit 1` is needed because `snapshot` exits 0 once the archive is written, so without it the failed upgrade
would turn the CI job green.

With `--atomic`, Helm has already rolled back (or, for a first install, removed) the release when the
`||` branch runs; a removed release makes `snapshot` exit 1, so take the snapshot before the upgrade in that case.

To put the release records back, unpack the archive and run `kubectl create -f records/`. Do not use
`kubectl apply -f`: client-side apply stores the whole object in an annotation limited to 256 KiB, so it fails for
typical release records. `kubectl apply --server-side -f records/` also works. The records are
Helm's release storage; the snapshot does not hold the other live objects of the release.

### lint

```bash
helm-debug lint ./mychart
helm-debug lint mychart-1.2.0.tgz -f prod.yaml --set image.tag=1.2 -n prod -o json
```

Renders a chart (directory or `.tgz`) client-side with the Helm SDK, like `helm template`, and reports every
problem in one run: templates that fail to render, rendered documents that are not valid YAML, and documents
with an empty `apiVersion`, `kind` or `metadata.name`. Each problem is shown with the rendered lines around it.
Line numbers count from the start of the rendered file. For an empty field the line shown is the rendered one,
not the template line that produced it. As in `helm lint`, only `.yaml` and `.yml` output is checked, so
`NOTES.txt` is skipped.

```console
$ helm-debug lint ./demo
demo/templates/req.yaml: execution error at (demo/templates/req.yaml:1:3): image.tag is required

demo/templates/cm.yaml:6: error converting YAML to JSON: yaml: line 6: did not find expected key
  1 | apiVersion: v1
  2 | kind: ConfigMap
  3 | metadata:
  4 |   name: release-name-default
  5 | data:
> 6 |   a: b
  7 |  bad: b

2 problem(s) found in chart demo
```

The cluster is never contacted: `lookup` returns empty and `.Capabilities` holds Helm's defaults, so templates
that depend on live objects or the server version may render differently at install time. Secret `data` and
`stringData` values in the context lines are masked unless `--show-secrets` is set; messages of `fail` and
`required` are printed as the template wrote them. Values that do not match `values.schema.json` are an
execution error (exit 1), since no template is rendered. Values come from local `-f`
files and `--set` only; repo and OCI chart references are not supported yet (see #17).
The release namespace is taken from `--namespace` (default `default`), and `--release-name` defaults to `release-name`.
Exits with 0 when no problems are found, 2 when problems are found, and 1 when the chart or values cannot be loaded.

### deprecated

```console
$ helm-debug deprecated backend -n prod --target-version 1.32
Release prod/backend revision 3, target Kubernetes 1.32

KIND     NAME     APIVERSION          HOOK  STATUS   REMOVED-IN  REPLACEMENT
Ingress  backend  extensions/v1beta1        removed  1.22        networking.k8s.io/v1
```

Scans the manifest and hooks of a revision (`--revision N`, default latest) for apiVersions removed in the
target version, like helm-mapkubeapis but read-only. The target defaults to the cluster's server version, so
pass `--target-version` to check an upgrade before it happens. Statuses: `removed` (gone at the target
version, per a built-in table of the Kubernetes deprecation guide), `deprecated` (still served at the
target version) and `not-served` (a built-in apiVersion the connected cluster no longer serves, whether or
not it is in the table; kinds from CRD groups are not checked against the cluster).

### audit

```console
$ helm-debug audit -A
NAMESPACE  RELEASE  STATUS    REVISIONS  LARGEST   TOTAL     FINDINGS
dev        scratch  deployed  1          3.1KiB    3.1KiB    orphaned
prod       backend  deployed  34         812.0KiB  9.8MiB    revisions,record-size
prod       web      deployed  4          40.2KiB   120.5KiB
```

Lists every release (`-A` for all namespaces) with its revision count and the size of its release
records. A record counts towards the 1 MiB Kubernetes object limit, so a release is flagged when
it has more than `--max-revisions` revisions (default `20`), when its largest record exceeds
`--max-record-size` (default `800Ki`), or when it is `orphaned`: its latest revision declares objects
and none of them exist. Hooks are ignored, and releases that are pending (an operation may still be creating their objects) or
uninstalled with kept history are never orphaned. A lookup that fails (for example for lack of permissions, or a kind the cluster does not know)
does not prove the objects are gone, so it never flags a release.

Record sizes come from listing the full records in pages of 50, so `-A` on a big cluster transfers
all release data once.

### health

```console
$ helm-debug health web -n prod
Release prod/web revision 1 (deployed)

KIND         NAMESPACE  NAME  READY  STATUS     DETAILS
Deployment   prod       web   1/3    unhealthy  1 of 3 available
StatefulSet  prod       db    1/2    unhealthy  1 of 2 ready

WAITING FOR: Deployment/web, StatefulSet/db

Pods with problems:
POD      PHASE    REASON            RESTARTS
web-aaa  Running  CrashLoopBackOff  7
web-bbb  Pending  ImagePullBackOff  0

Warning events (last hour):
LAST SEEN  OBJECT               REASON        COUNT  MESSAGE
5m         ReplicaSet/web-5d8f  FailedCreate  1      exceeded quota
10m        Pod/web-aaa          BackOff       12     Back-off restarting failed container
```

Checks the objects declared by a release revision that `helm --wait` waits for, with the readiness
rules of Helm's `ReadyChecker` (`--wait=legacy` in Helm 4; the default `--wait=watcher` uses kstatus),
in Helm's install order: Deployments, StatefulSets, DaemonSets, Pods, PersistentVolumeClaims and Services of type
`LoadBalancer`. Jobs are checked only with `--wait-for-jobs`, the same flag as Helm's. Hooks and other kinds
are ignored. For a Deployment, the rollout is incomplete when the controller has not observed the
current generation, replicas are not yet updated or available, old replicas are still pending
termination, or the rollout reports `ProgressDeadlineExceeded`. For a StatefulSet, it is incomplete
when the generation is not observed, replicas are not ready, or the replicas at or above the
`rollingUpdate.partition` are not all updated (the update check is skipped for `OnDelete`).

A DaemonSet is rolled out when its generation is observed, all updated pods are scheduled, and ready pods are at least the desired count minus `maxUnavailable`. A Pod is ready when its `Ready` condition is true. A PersistentVolumeClaim is ready when its phase is `Bound`. A Service is checked only when its manifest type is `LoadBalancer`; it is ready when it has an ingress IP or hostname, or `externalIPs`. A Job is checked only with `--wait-for-jobs`; it is ready when its succeeded pods reach `completions`, and failed when its failures exceed `backoffLimit`. The READY column is blank for PVCs and Services.

Pods are found through the workload's label selector and listed under "Pods with problems" only
when they failed, or a container is waiting with `CrashLoopBackOff`, `ImagePullBackOff`,
`ErrImagePull`, `InvalidImageName`, `CreateContainerConfigError`, `CreateContainerError` or
`RunContainerError`. Restarts are summed over init and regular containers. Warning events from the
last hour are shown for the checked objects, their ReplicaSets and their pods.

The objects that are not healthy are named on a `WAITING FOR:` line after the table, as `Kind/name` pairs: what `helm --wait` would still be waiting for. The line is omitted when everything is healthy. `-o json` and `-o yaml` carry the same names as `waitingFor`, omitted when empty. A revision that declares none of these objects prints `no objects that helm --wait waits for in this release revision`.

With `--wait-for-jobs` the Jobs are checked as well:

```console
$ helm-debug health app -n prod --wait-for-jobs
Release prod/app revision 1 (deployed)

KIND                   NAMESPACE  NAME     READY  STATUS     DETAILS
PersistentVolumeClaim  prod       data     -      unhealthy  phase Pending
Service                prod       lb       -      unhealthy  no load balancer address yet
DaemonSet              prod       agent    1/3    unhealthy  1 of 3 ready
Pod                    prod       debug    0/1    unhealthy  not ready
Job                    prod       migrate  0/1    unhealthy  failed: 3 failures exceed backoffLimit 2

WAITING FOR: PersistentVolumeClaim/data, Service/lb, DaemonSet/agent, Pod/debug, Job/migrate

Warning events (last hour):
LAST SEEN  OBJECT                      REASON                  COUNT  MESSAGE
2m         PersistentVolumeClaim/data  ProvisioningFailed      4      storageclass.storage.k8s.io "fast" not found
5m         Service/lb                  SyncLoadBalancerFailed  2      Error syncing load balancer: quota exceeded
10m        Pod/debug                   FailedScheduling        5      0/3 nodes are available: 3 Insufficient cpu.
```

`--revision N` (`-r`) inspects an older revision. `-o json` and `-o yaml` return the same data,
including the events. The command is read-only: it only GETs the checked objects, LISTs pods and events
in their namespaces, and reads the release records like the other commands.

Exit code is 0 when the release status is not a problem status, every workload is rolled out and no pod
is listed. It is 2 when the release status is `pending-install`, `pending-upgrade`, `pending-rollback`,
`uninstalling` or `failed` (its workloads may not reflect the latest revision yet, so the table prints
a `warning: release is <status>` line), when a checked object is not healthy, or a workload could not be
read (status `error`), or when a pod with problems is listed or a log line matches `--fail-on-log`. Warning and Normal events alone do not cause 2. Errors
that stop the command (for example, no such release or no access to the release records) exit 1.

Within one snapshot the output comes in this order: the release line, the objects table, the WAITING FOR line, the pods with
problems, the log matches of `--fail-on-log`, the warning events, the Normal events (with `--events all`) and, last, the logs, which are the longest part.

`--logs N` (default `0`, off) adds the last N log lines of the containers that explain a problem, and
`--all-logs M` (default `0`, off) adds the last M lines of every started container of every pod, init
containers included, healthy pods included. N and M must be between 0 and 1000, otherwise the command
fails. The two are independent and can be combined: the container that explains a problem in a pod that
needs attention (listed under "Pods with problems", or not Ready in an unhealthy workload) gets N lines,
and every other started container gets M lines. With `--all-logs` alone, the pods that need attention get
M lines too; with `--logs` alone, only the pods that need attention are read. Logs are read through the
`pods/log` subresource, a read-only GET capped at 1 MiB per container, one pod at a time per workload, so
both flags need the same `get` on `pods/log`. A container that has restarted and is currently waiting
(for example `CrashLoopBackOff`) shows the log of its previous run; a container that is running or has
just exited shows its current log. Containers that never started (`ImagePullBackOff`, `ErrImagePull`,
`InvalidImageName`, `CreateContainerConfigError`) have no log and are skipped. Each log is printed under
`Logs of POD (container NAME[, previous run]):`, indented by two spaces. A failed log request prints
`warning: unavailable: <error>` and does not change the exit code. Log lines are untrusted container
output: terminal escape sequences (CSI, OSC, DCS, SOS, PM and APC strings) and control characters (except
tab) are removed, Unicode format characters (bidi overrides, zero-width characters) are removed, invalid
UTF-8 is replaced, and lines longer than 500 characters are cut with an ellipsis. The same cleaning
applies to log read error texts and to warning event reasons and messages. In `-o json` and `-o yaml` the
logs are a `logs` array per workload (`pod`, `container`, `previous`, `lines`, `error`), and problem pods
gain a `container` field.

`--wait` (`-w`) polls until the release is healthy: the release status is not a problem status, every
checked object is healthy and no pod is listed, which is the condition under which exit code 0 is returned
without it. `--interval` (default `2s`) is the time between polls and `--timeout` (default `5m`) the
total wait; both must be positive, and passing either without `--wait` is an error (`--timeout requires
--wait`). In table mode the state is printed on the first poll and again whenever it changes: a status or
count change, a restart count change, a new or changed problem pod, a new kind of warning event, or a
changed log line when `--logs` or `--all-logs` is set. A repeat of a known warning event (higher count or
newer time, same object, reason and message) does not print a new snapshot. Each print starts with a
`[HH:MM:SS +ELAPSED] healthy|unhealthy` line, and polls without a change print nothing. On success the
command exits 0. When the timeout passes first it prints `timed out after DURATION, the release is still
unhealthy` and exits 2. Ctrl-C stops the command like any other tool (the shell reports 130). Errors
reading the release record (unknown release, storage errors) abort the wait with exit 1; per-workload
lookup errors are retried until the timeout. With `-o json` or `-o yaml` nothing is streamed; only the
final snapshot is printed.

`--tail` (with `--wait`, and with `--logs` or `--all-logs`; otherwise the command fails with `--tail requires
--wait` or `--tail requires --logs or --all-logs`) follows the logs like `tail -f`. The first poll prints the
logs in full. Later polls print only the log lines that were not shown before, under headings such as
`Logs of POD (container NAME, previous run, new lines):`. A log stream is one run of one container of a pod,
identified by namespace, pod, container, previous-run flag, container ID and restart count. Only a stream that
continues a log already shown gets the `new lines` label. A restart starts a new stream, so its log is printed
in full under a heading without `new lines`, even when it reads exactly like the log of the crashed run before
(a deterministic crash loop). A stream that is absent from a poll (the pod was deleted or replaced) is
forgotten, so a pod that comes back, even with the same name, is shown in full again. A poll where only the
logs changed prints just the `[HH:MM:SS +ELAPSED] healthy|unhealthy` line and the new lines, without repeating
the table; a poll where the state changed prints the state without the logs, followed by the new lines; a poll
with nothing new prints nothing. Without `--tail` every update repeats the whole tail. New lines are found by
matching the end of the previously shown window with the start of the new one; when they do not overlap, the
whole new window is printed. Known limits: the match uses no timestamps, so identical lines cannot be told
apart, and lines that repeat the old window exactly (for example a repeated heartbeat) can be hidden; when more
lines arrive between two polls than the window holds (`--logs` or `--all-logs` N), the lines in between are not
shown. In tail mode a read error is shown once, and again only when its text changes. With `-o json` or
`-o yaml`, `--tail` has no effect: the final snapshot carries the full tail.

```console
$ helm-debug health backend -n prod --wait --logs 5
[12:00:00 +0s] unhealthy
Release prod/backend revision 2 (deployed)

KIND        NAMESPACE  NAME     READY  STATUS     DETAILS
Deployment  prod       backend  1/3    unhealthy  1 of 3 available

WAITING FOR: Deployment/backend

Pods with problems:
POD          PHASE    REASON            RESTARTS
backend-aaa  Running  CrashLoopBackOff  7

Logs of backend-aaa (container main, previous run):
  starting
  panic: no database

...

[12:00:04 +4s] healthy
Release prod/backend revision 2 (deployed)

KIND        NAMESPACE  NAME     READY  STATUS   DETAILS
Deployment  prod       backend  3/3    healthy  -
```

With `--tail` the first poll prints the logs in full, and each later poll prints only the new lines:

```console
$ helm-debug health backend -n prod -w --logs 10 --tail
[12:00:00 +0s] unhealthy
Release prod/backend revision 1 (deployed)

KIND        NAMESPACE  NAME     READY  STATUS     DETAILS
Deployment  prod       backend  1/3    unhealthy  1 of 3 available

WAITING FOR: Deployment/backend

Pods with problems:
POD          PHASE    REASON            RESTARTS
backend-aaa  Running  CrashLoopBackOff  7

Logs of backend-aaa (container main, previous run):
  starting
  panic: no database

[12:00:02 +2s] unhealthy

Logs of backend-aaa (container main, previous run, new lines):
  retry 1

...
```

`--fail-on-log REGEXP` (repeatable, Go RE2 syntax) treats a log line as a problem when it matches any
pattern. It needs `--logs` or `--all-logs`, and an invalid regexp is rejected before the cluster is contacted.
Only the lines that `--logs` and `--all-logs` read are matched: with `--logs` alone, only the pods that need
attention are checked, so use `--all-logs` to check every started container. Lines are matched after the
cleaning described above, and lines longer than 500 characters are cut before matching. Log read errors are
not matched. A matching line is listed under `Log matches:` (columns POD, CONTAINER and LINE), after the pods
with problems and before the warning events. The same line in one container is listed once. Any match makes
the exit code 2, even when every workload is healthy. With `--wait`, every poll is checked, and the first match
ends the wait at once with exit code 2, not at `--timeout`:

```console
$ helm-debug health backend -n prod --all-logs 20 --fail-on-log 'FATAL|panic:'
Release prod/backend revision 2 (deployed)

KIND        NAMESPACE  NAME     READY  STATUS   DETAILS
Deployment  prod       backend  3/3    healthy  -

Log matches:
POD          CONTAINER  LINE
backend-bbb  main       panic: no database

...
```

With `-o json` or `-o yaml` the matches are a `logMatches` array of `pod`, `container` and `line`, omitted
when empty. The check is read-only and needs the same `get` on `pods/log` as `--logs`.

`--logs-dir DIR` (needs `--logs` or `--all-logs`; works with or without `--wait`) also saves the logs that
those flags select. Each container goes to `DIR/NAMESPACE/POD/CONTAINER.log`, and the previous run of a
restarted container goes to `CONTAINER.previous.log`. DIR and the sub-directories are created when missing.
The printed output and the JSON and YAML do not change: they still show the last N lines. The file holds the
whole log, cleaned like the printed lines but not cut at 500 characters. Every poll rewrites the files, so
after the wait each file holds the latest full log. A file stays after its pod is gone, and a container whose
log could not be read gets no file. A write error ends the command with exit code 1.

Names that are empty, `.`, `..` or contain `/` or `\` are refused, and so is an existing symlink on the path,
so nothing is written outside DIR. Directories are created with mode 0700 and files with mode 0600. Reading whole logs costs more API traffic
and memory than `--logs N`, so it suits CI, where the directory can be kept as a job artifact:

```bash
helm-debug health backend -n prod -w --all-logs 20 --logs-dir logs/
```

```text
logs/
└── prod/
    ├── backend-aaa/
    │   ├── main.log
    │   └── main.previous.log
    └── backend-bbb/
        └── main.log
```

`--events warning|all` chooses the events that are shown. The default, `warning`, shows only the Warning events. `all` also shows the Normal events of the last hour about the same objects: the workloads, their ReplicaSets and their pods. Normal events show progress, such as a long image pull or a pod that waits for a node. Any other value is an error (`--events must be warning or all`).

In a snapshot the Normal events come after the warning events, in a `Normal events (last hour):` table with the columns LAST SEEN, OBJECT, REASON, COUNT and MESSAGE, newest first. In `-o json` and `-o yaml` they are a `normalEvents` array (object, reason, message, count and lastSeen), omitted when empty. The warnings stay in `events`. Normal events are cleaned like warnings, and a message longer than 500 characters is cut.

Normal events never change the exit code. `--wait` does not count them as a change either, so they never reprint the table. With `--wait --tail --events all`, each poll prints the events that are new since the previous poll, Warning and Normal, oldest first, in an `Events:` block after the state and the logs. TIME is the last-seen time of the event. An event that happens again, with a later last-seen time, is printed again. A bare count change is not. A poll with only new events prints the state line and the block. `--tail` works with `--events all` alone, no `--logs` needed. In this mode events are shown only in the `Events:` block, not in the state table, and the first poll's block holds every event of the last hour:

```console
$ helm-debug health backend -n prod -w --tail --events all
...
Events:
TIME      TYPE     OBJECT               REASON     MESSAGE
12:00:01  Normal   Pod/backend-7c9d-x2  Scheduled  Successfully assigned prod/backend-7c9d-x2 to node-1
12:00:02  Normal   Pod/backend-7c9d-x2  Pulling    Pulling image "backend:2.1"
```

`--annotations azure|github|gitlab` (table output only) prints the problems again as error annotations, so the CI shows them on the job or build page. Without the flag the output does not change. The annotations come after all the normal output, and only when the command exits with code 2. There is one per problem, in this order: the release status, each workload that is not healthy, each pod with problems, the `--wait` timeout, and each `--fail-on-log` match. The exit code does not change.

- `azure` prints `##vso[task.logissue type=error]MESSAGE` for Azure Pipelines.
- `github` prints `::error title=helm-debug::MESSAGE` for GitHub Actions.
- `gitlab` has no annotation syntax. It prints a collapsible section `helm_debug_problems` with the header `helm-debug: N problem(s)` and one `ERROR: MESSAGE` line per problem.

Any other value is an error (`--annotations must be azure, github or gitlab`). With `-o json` or `-o yaml` the command fails (`--annotations requires table output`), because CI agents read the commands from stdout, and stdout must stay a valid document.

Every message is cleaned first, like the other output: escape sequences and control characters are removed, so a pod reason or a log line cannot start a new line. Then it is escaped for the CI. The escaping covers the annotation lines only. The normal output before them is not escaped. It still shows log lines (`--logs`, `--all-logs`), the Log matches table and pod reasons as they are. Both Azure Pipelines and GitHub Actions run workflow commands found in the normal output: the Azure agent looks for `##vso[` anywhere in a line, and the GitHub runner trims leading whitespace before looking for `::`, so an indented log line such as `  ::add-mask::x` or `  ::stop-commands::x` is a command too. On both, do not print logs of untrusted workloads until issue #79 (sanitize all cluster-derived text) is done.

```console
$ helm-debug health backend -n prod -w --timeout 10m --annotations github
...
[12:10:00 +10m] timed out after 10m0s, the release is still unhealthy
::error title=helm-debug::Deployment prod/backend is unhealthy: 1 of 3 available
::error title=helm-debug::pod prod/backend-aaa: CrashLoopBackOff (container main, 7 restarts)
::error title=helm-debug::timed out after 10m0s waiting for release prod/backend
```

### images

```console
$ helm-debug images api -n prod
Release prod/api revision 3

WORKLOAD          CONTAINER  DECLARED            RUNNING                          PODS  NOTES
Deployment/api    app        nginx:1.25          nginx:1.25@sha256:0123456789ab   3
Deployment/api    app                            nginx:1.24@sha256:ba9876543210   1     mismatch, 1 not rolled out
StatefulSet/db    pg         postgres            postgres@sha256:aaaaaaaaaaaa     2     no tag
DaemonSet/agent   -          -                   -                                -     absent
```

`images RELEASE [--revision N]` compares the containers and init containers declared by a release revision
(hooks excluded) with the images the pods of the live workloads run. Deployments, StatefulSets, DaemonSets,
ReplicaSets, Jobs and Pods are checked; CronJobs are not, since their pods belong to Jobs created later. Pods in
phase Succeeded or Failed (e.g. evicted pods of an old ReplicaSet) are ignored for Deployments, StatefulSets,
DaemonSets and ReplicaSets; Jobs and bare Pods still count them. Running pods are grouped by the image in the pod
spec and the digest from `imageID`, one line per group with its pod count. A pod that lacks a declared container
(e.g. one added in the new revision while old pods still run) is counted as `(missing)` and is a mismatch.
Images are compared after normalisation: `nginx:1.25` equals `docker.io/library/nginx:1.25`, no tag means
`latest`, and the registry host is compared case-insensitively. A group is a mismatch when its image differs from
the declared one, or when the declared image pins a digest (`@sha256:…`) and the running digest differs.
A pod is not rolled out when a StatefulSet pod's `controller-revision-hash` is not the StatefulSet's
`updateRevision`, or a Deployment pod's `pod-template-hash`
is not that of the Deployment's newest ReplicaSet. DaemonSets, ReplicaSets, Jobs and bare Pods are not checked for this.
`latest tag`, `no tag` and `digests differ` (one tag running with two digests) are flagged in NOTES only and
do not change the exit code. `-o json|yaml` prints the same data per container and group.

Exit code 2 when a workload is absent or cannot be read, a container's image mismatches, or a pod is not rolled
out. Errors such as an unknown release or a bad revision exit with 1.

### webhooks

```console
$ helm-debug webhooks api -n prod
Release: api (namespace prod, revision 3)

TYPE        WEBHOOK                                                          POLICY  TIMEOUT  SERVICE                                               READY  CA EXPIRES  OBJECTS  NOTE
mutating    kyverno-resource-mutating-webhook-cfg/mutate.kyverno.svc-ignore  Ignore  10s      kyverno/kyverno-svc:443                               3      2027-03-14  1        matchConditions not evaluated
validating  ingress-nginx-admission/validate.nginx.ingress.kubernetes.io     Fail    10s      ingress-nginx/ingress-nginx-controller-admission:443  0      2027-01-01  1        fails closed: no ready endpoints; installed by this release
```

`webhooks RELEASE [--revision N]` lists the admission webhooks that intercept the objects of a release revision
(manifest and hooks). A webhook matches an object by its rules (operations CREATE, UPDATE, DELETE, API group,
resource and scope), its `namespaceSelector` (against the labels of the object's Namespace) and its
`objectSelector` (against the labels in the manifest). It is listed when it matches an object, or when the
release installs its configuration. READY counts the ready endpoints behind its Service (`-` when unknown, and
for `url` webhooks); CA EXPIRES is the expiry of its `caBundle`.

A webhook fails closed when its failure policy is `Fail` and its Service is missing, has no ready endpoints, or
its CA bundle has expired: every create, update or delete it matches is then rejected. Webhooks with a `url` have
no endpoints to check: they fail closed only on an expired CA bundle. `-o json|yaml` prints the same data; `--revision`/`-r` checks a
stored older revision (default latest), not the live objects.

Limits: `matchConditions` (CEL) are not evaluated, so such a webhook is assumed to match (NOTE says so). The
version is ignored when matching unless the webhook's `matchPolicy` is `Exact`. A Forbidden on namespaces,
services or endpointslices is a NOTE (`namespace labels unreadable, assumed to match`, `service unreadable`),
not an error.

Exit code 2 when a webhook fails closed. Errors such as an unknown release or a bad revision exit with 1.

### can-i

```console
$ helm-debug can-i api -n prod --as system:serviceaccount:ci:deployer
Release: api (namespace prod, revision 3)
As: system:serviceaccount:ci:deployer

RESOURCE                                NAMESPACE  SCOPE       KINDS        DENIED
clusterroles.rbac.authorization.k8s.io  -          cluster     ClusterRole  create,patch,delete
deployments.apps                        prod       namespaced  Deployment   -
secrets                                 prod       namespaced  (records)    -

note: lookup calls in templates read objects that are not in the manifest; they are not checked
```

`can-i RELEASE [--revision N]` checks the verbs Helm needs for a release revision (default latest). For every
object of the revision (manifest and hooks) it checks `get`, `create`, `patch` and `delete`. For the release
records (Secrets, or ConfigMaps with `--storage configmap`) in the namespace they are read from (`-n`) it checks `get`, `list`,
`create`, `update` and `delete`. Each row is one resource in one namespace, with the kinds it covers. A kind the
cluster does not serve is resolved from the CustomResourceDefinition the release ships; otherwise the resource
name is guessed and a note says so.

To check another user, use the global `--as` and `--as-group` flags: the whole client then acts as that user.
Impersonation itself needs the `impersonate` permission, and that user must be able to read the release records,
which are read as them too. The checks are SelfSubjectAccessReviews, which the API
server only evaluates, so nothing changes in the cluster.

Limits: `lookup` calls in templates are not checked. A review has no object name, so RBAC that grants a verb
only for some `resourceNames` shows as denied. Only the verbs of applying the manifest are checked: `--wait`,
`--wait-for-jobs` and hooks also need `list` and `watch`, and `--force-replace` needs `update`.

Exit code 2 when any verb is denied. Errors such as an unknown release or a bad revision exit with 1.

### argo resources

`argo resources APP -n NS` reads the ArgoCD Application `APP` (`argoproj.io`) from namespace `-n`, usually
`argocd`, and lists the resources it tracks. SYNC and HEALTH come from the Application status, LIVE is a get
of each object, and TRACKING is `ok`, `missing` or `mismatch` from the Argo tracking metadata: the annotation
`argocd.argoproj.io/tracking-id` (app id `APP` or `NS_APP`), else the label `app.kubernetes.io/instance`.
Hooks are listed, but they never count as problems.

```bash
helm-debug argo resources web -n argocd
```

```text
Application argocd/web
Source:    https://git.example.com/web.git path deploy @ main
Sync:      Synced abc1234
Health:    Healthy

KIND        NAMESPACE  NAME  HOOK  SYNC    HEALTH   LIVE     TRACKING
Deployment  prod       web   -     Synced  Healthy  present  ok
Service     prod       web   -     Synced  Healthy  present  ok
```

## Output and colors

`table` output is meant for people; `-o json` and `-o yaml` carry the same data for scripts, with
no colors. In a terminal, `table` output is highlighted:

| Element | Color |
|---|---|
| Resource names in `diff` and `drift` | bold magenta |
| Healthy statuses (`deployed`, `present`, `ok`, `healthy`, `in-sync`, `added`, `unchanged`, `Synced`, `Healthy`) | green |
| Problem statuses (`failed`, `unhealthy`, `absent`, `error`, `missing`, `mismatch`, `unknown-kind`, `removed`, `not-served`, `orphan`, `OutOfSync`, `Degraded`, `Missing`, `Failed`) | red |
| In-progress or modified statuses (`pending-*`, `uninstalling`, `drifted`, `changed`, `deprecated`, `Progressing`, `Suspended`) | yellow |
| Added / removed lines and `@@` hunk headers in diffs | green / red / cyan |

Colors are enabled only when stdout is a terminal and disabled when `NO_COLOR` is set.

## Configuration

| Variable | Effect |
|---|---|
| `HELM_DRIVER` | Default for `--storage` (`secret` or `configmap`) |
| `HELM_DEBUG=true` | Same as `--verbose` |
| `NO_COLOR` | Disable colored output |
| `HELM_NAMESPACE`, `HELM_KUBECONTEXT`, `HELM_KUBETOKEN`, `HELM_KUBEAPISERVER`, … | Defaults for the matching kubectl flags, set by Helm when run as `helm debug` |

## Exit codes

| Code | Meaning |
|---|---|
| 0 | No problems (`diff` always exits 0 when it succeeds; `snapshot` exits 0 when it writes the snapshot, even if some parts failed) |
| 1 | Execution error (no access, release not found, bad flags, snapshot cannot be written, …) |
| 2 | Problems found: absent or terminating object or broken ownership (`resources`), drift (`drift`), absent or outdated CRDs (`crds`), object not declared by any release (`find`), latest revision failed/pending (`history`, also any release in its timeline), stuck releases (`stuck`), records Helm cannot see (`storage`), lost resources (`lost-found`), removed or deprecated apiVersions (`deprecated`), orphaned hook objects (`hooks`), a test failed, is running or cannot be looked up (`tests`), problem release status, workload not rolled out or problem pods, or `--wait` timed out (`health`; `--annotations` repeats them for CI), absent or unreadable workloads, image mismatches or pods not rolled out (`images`), a webhook fails closed (`webhooks`), a verb Helm needs is denied (`can-i`), HelmRelease not Ready or its latest revision failed/pending or no records, or a source, valuesFrom or dependsOn check fails (`flux status`), Application not Synced/Healthy or a tracked object out of sync, degraded, absent or not tracked (`argo resources`), releases that need cleanup (`audit`), problems found in a chart (`lint`) |

## RBAC

| Command | Needs |
|---|---|
| `resources` | `get`/`list` on secrets (or configmaps) in the release namespace, `get` on every declared object, `list` on deployments.apps in all namespaces (optional, to check finalizer controllers) |
| `drift` | `get`/`list` on secrets (or configmaps) in the release namespace, `get` on every declared object, `list` on horizontalpodautoscalers (autoscaling/v2) for HPA-managed replicas |
| `crds` | `list` on secrets (or configmaps) in the release namespace, `get` on the CustomResourceDefinitions |
| `diff` | `list` on secrets (or configmaps) in the release namespace |
| `history` | `list` on secrets (or configmaps) in the release namespace; the timeline (no release name) needs `list` + `get` there, or cluster-wide with `-A` |
| `values` | `list` on secrets (or configmaps) in the release namespace |
| `manifests` | `list` on secrets (or configmaps) in the release namespace |
| `notes` | `list` on secrets (or configmaps) in the release namespace |
| `storage` | `list` + `get` on secrets and configmaps in the release namespace |
| `lint` | Nothing: the chart is rendered locally and the cluster is not contacted |
| `list` | `list` + `get` on secrets (or configmaps) in the namespace, or cluster-wide with `-A` |
| `find` | `get` on the object; `list` + `get` on secrets (or configmaps) cluster-wide for the scan |
| `stuck` | `list` + `get` on secrets (or configmaps) in the namespace, or cluster-wide with `-A` |
| `lost-found` | `list` on secrets (or configmaps) cluster-wide, `list` on every kind (metadata only) in the namespace, or cluster-wide with `-A`, plus API discovery |
| `hooks` | `get`/`list` on secrets (or configmaps) in the release namespace, `get` on the hook Jobs and Pods, `list` on pods and events in their namespaces, `get` on `pods/log` with `--logs` |
| `tests` | `get`/`list` on secrets (or configmaps) in the release namespace, `get` on the test Jobs and Pods, `list` on pods and events in their namespaces, `get` on `pods/log` with `--logs` |
| `deprecated` | `get`/`list` on secrets (or configmaps) in the release namespace, API discovery (and `get` on `/version` unless `--target-version` is given) |
| `audit` | `list` on secrets (or configmaps) in the namespace, or cluster-wide with `-A`, and `get` on the objects of every latest revision |
| `health` | `get`/`list` on secrets (or configmaps) in the release namespace, `get` on the Deployments and StatefulSets, `list` on pods and events in their namespaces, `get` on `pods/log` with `--logs` or `--all-logs` |
| `images` | `get`/`list` on secrets (or configmaps) in the release namespace, `get` on the workloads, `list` on pods and replicasets in their namespaces (a failed ReplicaSet list only drops the not-rolled-out check) |
| `webhooks` | `get`/`list` on secrets (or configmaps) in the release namespace, `list` on validatingwebhookconfigurations and mutatingwebhookconfigurations (admissionregistration.k8s.io), `get` on namespaces (only for webhooks with a `namespaceSelector`), `get` on services and `list` on endpointslices (discovery.k8s.io). A Forbidden on namespaces, services or endpointslices is a note, not an error |
| `can-i` | `get`/`list` on secrets (or configmaps) in the release namespace (the release records), `create` on selfsubjectaccessreviews (authorization.k8s.io; every authenticated user has it by default through system:basic-user), `impersonate` on users, groups and serviceaccounts when `--as` or `--as-group` is used |
| `flux status` | `get` on helmreleases.helm.toolkit.fluxcd.io in the HelmRelease namespace, `list` on secrets (or configmaps) in the storage namespace, `get` on helmcharts, helmrepositories, gitrepositories, buckets and ocirepositories (source.toolkit.fluxcd.io), on the configmaps and secrets named in `valuesFrom`, and on the helmreleases named in `dependsOn` and, transitively, their `dependsOn` (cycle detection). A Forbidden is reported as a failed check, `cannot check: forbidden`, not as a command error |
| `argo resources` | `get` on applications.argoproj.io in the Application namespace, `get` on every tracked object |
| `snapshot` | The union of the commands it runs (`history`, `values`, `manifests`, `resources`, `drift`, `health`, `hooks`, `flux status`, `argo resources`), plus `list` on the release records (Secrets or ConfigMaps, selected by label) in the release namespace, `list` on events and jobs (for CronJob pods) in the release namespaces, `get` and `list` on pods and `get` on `pods/log`, and optional `create` on selfsubjectreviews (authentication.k8s.io): without it `user` and `groups` are left out of `meta.json` |

## Development

```bash
make build          # bin/helm-debug and bin/kubectl-helm_debug
make test           # unit tests with fake clients and golden files
make update-golden  # rewrite testdata/*.golden after intended output changes
make lint           # golangci-lint
make e2e            # kind cluster + real helm releases (needs docker, kind, kubectl, helm)
```

Design notes live in [docs/DESIGN.md](docs/DESIGN.md), decisions in [docs/adr](docs/adr).
Planned work is tracked in [issues labelled `roadmap`](https://github.com/aakuz/helm-debug/issues?q=label%3Aroadmap).

## Contributing

Open an issue to discuss a change, then send a pull request. Keep the tool read-only (ADR-0003),
write a failing test first, and make sure `make test`, `make lint` and `make e2e` pass.

## License

MIT © 2025 Anton Kuznetsov
