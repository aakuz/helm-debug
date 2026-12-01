# Design

## Scope

`helm-debug` answers questions about Helm releases from the records Helm keeps in the cluster:
what a release declares, what actually exists, who owns an object, what happened in past revisions
and which releases are locked. It never changes the cluster (ADR-0003). The release-record commands
only read releases that have storage records; ArgoCD Applications are covered by the `argo` command
group, which reads the Application CR (ADR-0005, which supersedes ADR-0004). The one exception is `lint`,
which renders a local chart client-side and never contacts the cluster (ADR-0006).

## Layout

```
cmd/helm-debug        main: maps errors to exit codes
internal/cli          cobra commands, flags, env defaults, output (table/json/yaml)
internal/helm         release storage access and manifest parsing (Helm SDK v4)
internal/kube         kind resolution, live object lookups, ownership checks
test/e2e.sh           kind + real helm releases
```

Commands get their clients from `Options.NewClients`, which tests replace with fakes: the client-go
fake clientset for storage, the metadata fake for listing, the dynamic fake for live objects, and a
static REST mapper.

## Reading releases

- **Decoding** is done by the Helm SDK storage drivers (`driver.NewSecrets` / `driver.NewConfigMaps`),
  so every format Helm 3 and Helm 4 write is supported without custom code (ADR-0002).
- **History of one release** uses `driver.Query(name=<release>, owner=helm)` in the release namespace.
- **Cluster-wide scans** (`find`, `stuck`, `list`, `lost-found`) avoid loading every record into memory at once:
  1. List record *metadata* only (`metadata.k8s.io` PartialObjectMetadata, `owner=helm`, pages of
     500), which gives release name and revision from labels without the `release` payload.
  2. Reduce to the latest revision per release, unless `--all-revisions` is set.
  3. Fetch and decode the remaining records in parallel (`--concurrency`) through the driver's `Get`.

  Records that fail to decode are counted and reported. They don't abort the scan.

`storage` takes a third path, for records whose labels Helm cannot match. It lists the metadata of every
Secret (or ConfigMap) in the release namespace with no label selector, and keeps objects named
`sh.helm.release.v1.NAME.vN` plus objects labelled `name=NAME,owner=helm` under any key, which Helm counts
too. This runs for both drivers. Each kept object is fetched twice: a typed GET for labels, creation time
and size, and the driver's `Get` to decode it, because the SDK decoder is unexported and ADR 0002 rules out
our own. That is acceptable because it covers one release.

## Objects of a release

The manifest is split with `releaseutil.SplitManifests`, and hooks come from `release.Hooks`. Each
document is reduced to apiVersion/kind/namespace/name. The REST mapper decides the scope: a
namespaced object with no namespace gets the release namespace, and a cluster-scoped object drops
any namespace. Kinds the cluster doesn't know (removed CRDs) are reported as `unknown-kind`.

## Drift

`drift` reads the latest release manifest and fetches each declared object, excluding hooks.
It reports missing objects and sorted JSON pointers to declared fields that changed or disappeared.
The comparison ignores status and server-managed metadata, and converts Secret stringData to data.
It recursively compares declared map keys, ignoring live-only keys so API defaults and controller
additions do not create noise. ConfigMap/Secret payload maps are compared in full so added data
keys are detected; other live-only additions are not detected. Known built-in resource quantity
fields use Kubernetes quantity comparison to avoid false drift from canonicalization. Lists are
compared in order and by length. Unknown kinds and failed GETs return execution errors rather than
an in-sync verdict.

For every drifted object `drift` also prints a unified diff (the same `unifiedDiff`/`paintDiff` as
`diff`, `--- Kind ns/name (status)` blocks after the status table; a `diff` string per row in
json/yaml). `kube.Project` builds it from the same normalization as `ChangedPaths`: the live object
is projected onto the declared structure (live-only keys dropped, except in ConfigMap/Secret payload
maps; equal-length lists projected element by element, other lists kept whole; quantities equal by
value take the declared string). `drift --values` instead prints the live values at the drifted
paths as YAML, one document per object, nested from the JSON pointers (a path inside a list yields
the whole live list, missing fields become `# removed:` comments). It does not map manifest fields
to chart values keys, since the manifest is already rendered; it is ignored for json/yaml output.
Values are shown, but Secret `data` values are masked (`<masked>`, `<masked:old>` for the declared
value, `<masked:new>` for the live one) unless the global `--show-secrets` flag is set. This
reveals more than the earlier path-only output, but still only reads (ADR-0003 is unaffected).
With `--show-secrets`, Secret values appear base64-encoded as stored (`stringData` is folded into `data`).
In `--values` mode, absent objects and lookup errors are emitted as `# absent:` / `# error:` comments.

`--ignore KIND:POINTER` (and the automatic HPA rule) removes the pointed subtree from both the declared
and the live object before any comparison. One mechanism then covers the comparison, the diff, the
immutable detection and `--values`, so an ignored field cannot leak into one of them. Removing it from
only one side would turn the ignore into a permanent diff. The flag is a `StringArray`, not a
`StringSlice`, because JSON pointers may contain commas. A rule that matches nothing is a no-op, and a
rule is reported only if its pointer exists in either object before removal. The HPA rule lists
`autoscaling/v2` HPAs once per namespace of the Deployments and StatefulSets in the manifest, and
ignores `/spec/replicas` for the target matched by kind and name. If that list fails, the rule is
dropped and a warning is recorded, because a missing HPA read must not hide replica drift silently
and must not fail the command.

## CRDs

`crds` collects the CRD documents of the chart's `crds/` files and of the rendered manifest, and GETs
each one from `apiextensions.k8s.io/v1` customresourcedefinitions (read-only). It compares spec only,
with the same normalization as `drift` (the conversion webhook `caBundle` is ignored as well, since cert-manager injects it), because Helm never upgrades `crds/` and a stale CRD is the
usual cause of controllers failing on fields they expect. Subchart `crds/` files are not included,
since stored release records do not keep subcharts.

## Diff

`diff RELEASE REV1 REV2` loads both revisions with `Store.Revision` and compares them without
touching live objects. Manifest documents are keyed by apiVersion/kind/namespace/name exactly as
stored (no scope resolution) and reported as `added`, `removed` or `changed` with a unified-style
line diff of the object YAML (sorted keys, 3 lines of context; a small built-in LCS diff, since no
diff library is in go.mod). Hooks are excluded, as in `drift`. Secret `data`/`stringData` values are
masked in both revisions before diffing: `<masked>` normally, `<masked:old>`/`<masked:new>` for a
key whose value differs, so a change is visible without printing anything or exposing a hash.
Masking is skipped with `--show-secrets`. User values (`Release.Config`) are diffed as stored
YAML, unmasked. A difference is information,
so the exit code is 0; only errors (unknown revision, bad arguments) exit 1.

## Values

`values --unknown` compares the user values with the chart defaults and `values.schema.json`, both from the
release record, so it stays offline. The rules live in `internal/helm/unknown.go`. Subchart keys are skipped
because `Chart.dependencies` is unexported and not serialised, so subchart defaults are not in the record; a
top-level key named after a dependency (its alias when set, else its name) goes to `skipped`. The schema
subset is `properties`, `patternProperties`, `additionalProperties` and local `$ref` to `#/definitions/X` or
`#/$defs/X`, with cycle detection; other keywords are ignored, and invalid JSON is an error. Absent
`additionalProperties` does not open a map: the schema's `properties` are the keys the chart declares, and
openness needs an explicit author signal (an empty `{}` or null default, or `additionalProperties` set to
`true` or a schema). A hint is the known key at the same level (default keys and schema properties) with the
smallest Levenshtein distance, case-sensitive, ties to the alphabetically first, and only within
`min(max(2, len(key)/3), len(key)-1)` (length in runes, so one-letter keys never get a hint). Levenshtein is local to avoid a dependency. Lists are never descended into.

## Immutable fields

`internal/kube/immutable.go` holds one table of fields Kubernetes rejects changes to, keyed by API group
and kind, not version, since those rules do not change between versions. A changed JSON pointer matches
a table path when it equals the path or lies under it. `diff` computes the changed paths on the unmasked
objects in both directions (the union of `ChangedPaths(old, new)` and `ChangedPaths(new, old)`), so a
field that is only added counts too, and reports the object as `immutable` instead of `changed`. `drift`
only compares declared fields, so controller-added or defaulted values never match. The suggested
`kubectl delete` commands are printed, never run, to keep the tool read-only (ADR-0003). `diff` keeps
exit code 0, since a difference is information.

## Ownership

Helm adopts and updates an existing object only if it has:

- `meta.helm.sh/release-name: <release>`
- `meta.helm.sh/release-namespace: <release namespace>`
- `app.kubernetes.io/managed-by: Helm`

`resources` reports `ok`, `missing` (no annotations) or `mismatch` (another release or wrong
label), and prints the `kubectl annotate`/`kubectl label` commands that let Helm adopt the object.
Hooks are not checked: Helm doesn't put this metadata on them.

`find` uses the same annotations as a fast path. It reads the live object, then verifies that the
annotated release really declares it, and falls back to a storage scan if it doesn't.

## Terminating objects

`resources` sets the `terminating` status when an object has `metadata.deletionTimestamp`, and reads
its finalizers from the same object. The status is not set in `kube.Cluster.Get`, because other
commands rely on `Live.Status` being `present` or `absent` to decide whether an object exists. The
finalizer patch is only printed, since the tool is read-only (ADR-0003).

## Stuck releases

The latest revision of a release has status `pending-*` or `uninstalling`, and it began more than
`--older-than` ago. The suggested fix is `helm rollback <release> <last deployed/superseded revision>`,
or `helm uninstall` when no good revision exists (a failed first install).

Whether a release has a deployed revision is decided from the `status` label of each record, so a scan does not
decode every record. History is loaded only when some record of the release has no label, or when a rollback
target is needed. `no-deployed-revision` ignores `--older-than` because nothing is running and waiting does not
change the state, whereas a pending or uninstalling operation may still finish. The kubectl command that deletes
kept-history records uses the storage namespace, where the record objects live, not the release namespace:
`helm` takes the release namespace, and the records are only reachable in the namespace the driver wrote them to.

## Health

The objects checked are the ones `helm --wait` waits for: `apps/v1` Deployments, StatefulSets and DaemonSets,
Pods, PersistentVolumeClaims, Services of type LoadBalancer, and Jobs only with `--wait-for-jobs`. Hooks and
other kinds are ignored. They are fetched through fixed resources, so no REST mapping is needed. Rollout rules:

- Deployment: incomplete when `observedGeneration` is behind, `ProgressDeadlineExceeded` is set,
  updated replicas are below the desired count, old replicas still exist, or available replicas are
  below the desired count (the same checks as `kubectl rollout status`).
- StatefulSet: incomplete when `observedGeneration` is behind or ready replicas are below the desired
  count; updated replicas are compared against `replicas - partition`, and not at all for `OnDelete`.
- DaemonSet: incomplete when `observedGeneration` is behind, updated pods are not all scheduled, or ready pods are
  below the desired count minus `maxUnavailable`.
- Pod: incomplete unless its `Ready` condition is true.
- PersistentVolumeClaim: incomplete unless the phase is `Bound`.
- Service: only type `LoadBalancer` is checked; incomplete until the status has an ingress IP or hostname, or the
  spec has `externalIPs`.
- Job (only with `--wait-for-jobs`): incomplete while succeeded pods are below `completions` (no `completions` counts as
  complete, as in Helm); failed once failures exceed `backoffLimit`.

Every object that is not healthy is collected into `waitingFor` (the `WAITING FOR:` line; omitted when empty).

The release status is part of the decision too: `pending-install`, `pending-upgrade`, `pending-rollback`,
`uninstalling` and `failed` are problems in both modes, even when the workloads look healthy, because an
operation may still be in progress or have failed, and an old Deployment can look healthy during an
upgrade. The table prints a `warning: release is <status>` line for them.

Pods come from the workload's label selector, so workloads with overlapping selectors report each
other's pods and old-ReplicaSet pods are included during a rollout. A pod is reported only when it
failed or a container waits with a known bad reason; unschedulable `Pending` pods and `minReadySeconds`
are only visible through the replica counts and events. Warning events of the last hour (a fixed
window) are matched by involved object: the checked object, its pods, and ReplicaSets named
`<deployment>-<hash>`. Events never change the exit code; a lookup error for a workload does.

`--events all` also collects the Normal events about the same objects, in the same one-hour window. They show
progress. A slow rollout that is not failing, such as a long image pull or a pod that waits for scheduling, has no
warnings and looks frozen. Its Normal events show that it is moving.

The events are listed with one request per namespace and no type filter. The default asks the server for
`type=Warning` only. One list without a selector serves both types, so the second type costs no extra request.
Only `list` is needed on events.

Normal events do not change the exit code, and they are not part of the `--wait` signature. They are progress,
not problems. A signature that included them would reprint the table on every poll.

With `--wait --tail --events all`, each poll prints the events that are new since the last poll, in an `Events:`
block. The key of an event is its object, reason, message and last-seen time. An event that happens again gets a
new time, so it is printed again. A bare count change does not create a new key, so it is not printed.
`--tail` works with `--events all` alone, without `--logs`. In this mode events are shown only in the `Events:`
block, never in the state table, and the first poll's block holds every event of the last hour.

`--wait` runs the same snapshot as a single call on every poll and compares it with the previous one
(`healthSignature`), printing only when it differs. The state is compared as JSON without the events; the
events are compared by object, reason and message only, so a repeat of a known warning (higher count or
newer time) does not print. A new kind of warning, a status or count change, a restart count change or a
changed log line does (with `--tail` the signature is taken without logs, see below). The deadline is the
start time plus `--timeout`, read from the injectable clock (`Options.Now`), and pauses go through
`Options.Sleep`; the last pause is cut to the time left, so the final poll lands on the deadline. Only
table output streams; json and yaml print the final snapshot. Errors reading the release record abort the
wait; per-workload lookup errors leave the workload unhealthy and are retried on the next poll. Log
targets are picked per pod: a problem pod contributes its failing container (the one waiting with the
problem reason, else the first), read from the previous run when that container has restarted and is
currently waiting (`CrashLoopBackOff`); a running or just-exited container shows its current log. A
not-ready pod of an unhealthy workload contributes its first not-ready container. Containers that never
started are skipped. Log requests run one pod at a time per workload, so the number of simultaneous log
requests stays within `--concurrency`. Logs are read through the `pods/log` subresource (a GET, capped at
1 MiB per container), so the tool stays read-only (ADR-0003). `--logs` and `--all-logs` each accept 0 to
1000; anything else is an error. Lines are untrusted output: escape sequences (CSI, OSC, DCS/SOS/PM/APC
strings), control characters other than tab and Unicode format characters (bidi overrides, zero-width
characters) are removed, invalid UTF-8 is replaced, and lines are cut at 500 characters. The same
cleaning applies to log read error texts and to warning event reasons and messages.

Each log target carries its own line count (`logTarget.lines`), which keeps `--logs` and `--all-logs`
independent: the failing container of a pod that needs attention gets `--logs` lines (or `--all-logs` when
`--logs` is off), and with `--all-logs` every other started container of every pod, init containers included, gets
`--all-logs` lines.
Targets with zero lines are dropped.

`--tail` keeps, per log stream, the window of lines already printed (`logMemory`, keyed by namespace, pod,
container, previous-run flag, container ID and restart count). A restart changes the key, so the new run is a
new stream: its log is printed in full, under a heading without `new lines`, even when it reads exactly like
the crashed run before. Streams absent from a poll are forgotten (`logMemory.news`), so a pod that is deleted
or replaced, even by one with the same name, is shown in full again. The change signature is taken from the
snapshot without logs (`withoutLogs`), so a log change alone prints only the state line and the new lines.
`newLines` returns the lines after the longest suffix of the old window that is also a prefix of the new
window; when there is no overlap the whole new window is printed. Known limits: the match uses no timestamps,
so identical lines cannot be told apart, and lines that repeat the old window exactly (for example a repeated
heartbeat) can be hidden; when more lines arrive between two polls than the window holds (`--logs` or
`--all-logs` N), the lines in between are not shown. A read error is remembered per stream and printed again
only when its text changes.

`--fail-on-log` matches the sanitised lines, the same text that is printed. Matching the raw bytes would let
escape sequences hide a match (`FA\x1b[0mTAL`) or fake one, and the user would see a match they cannot find in
the output. Only the lines that `--logs` and `--all-logs` read are matched; the check fetches no extra logs.
With `--wait`, the first poll that sees a match ends the wait, rather than waiting for `--timeout`. A logged line
does not go away, so waiting for the release to heal cannot change the answer. Log read errors have no lines
and are not matched.

`--logs-dir DIR` saves the logs that `--logs` and `--all-logs` select. Each one is read in full, with no tail
limit. The `--logs N` window cannot serve here: lines written between two polls would fall outside it and be
lost, and the printed lines are cut at 500 characters, which a saved log must not be. The printed lines are
still the last N lines of the same text, so the output does not change. The saved text is cleaned like the
printed lines (escape sequences and control characters removed) but not cut.

Each poll rewrites the file with the whole current log instead of appending the new lines. A rewrite survives
a restart of helm-debug and polls that were missed, because the file always holds the latest full log. Appending
would need a record of what was already written, which is more state for no gain. The write goes to a temporary
file in the same directory and is then renamed over the old one, so a reader never sees half a log.

Namespace, pod and container names come from the cluster, so each one is checked before it is used as a path
element: an empty name, `.`, `..` or one containing `/` or `\` is refused. Each directory on the path and the
log file are checked with `Lstat`, and an existing symlink is refused with a clear error. Every operation below
DIR goes through an `os.Root` opened on DIR, so even a directory swapped for a symlink after the check cannot make
a write leave DIR, and on Windows reserved device names such as `NUL` are refused. DIR itself may be a symlink,
since the user chose it. Errors name paths relative to DIR. Logs can hold secrets, so directories are created
with mode 0700 and files with mode 0600, as `snapshot` does.

`--annotations azure|github|gitlab` prints the problems as CI error annotations. They go after the normal output, because they are a summary, and the CI build page shows them next to the job. They are printed only with exit code 2, so a healthy release prints nothing extra. The list of problems is the same one that decides the exit code, built by `problemMessages`.

The flag is table only. JSON and YAML go to stdout, and CI agents read the commands from stdout, so stdout must stay a valid document. An annotation line in it would break the parser, so `--annotations` with `-o json` or `-o yaml` is an error.

The escaping follows the parsers of the CI, not rules made up for this tool. For Azure it is the table of `CommandStringConvertor` in azure-pipelines-agent, which turns `;` `\r` `\n` `]` into `%3B` `%0D` `%0A` `%5D` and reverses them on the agent side. For GitHub it is `escapeData` of actions/toolkit: `%`, `\r` and `\n` become `%25`, `%0D` and `%0A`. A missed character could end the command early or start another one, so the table must match the parser exactly.

For Azure, `%` is not escaped. The agent decodes `%AZP25` only when the pipeline sets `DECODE_PERCENTS`. Without that setting the escape would show up literally in the message. GitLab has no command syntax, so its section uses plain `ERROR:` lines, and the messages are cleaned but not escaped.

Limitation: the escaping protects the annotation lines only. The normal output printed before them is raw cluster text, cleaned of control characters but not escaped: log lines of `--logs` and `--all-logs`, the Log matches table and pod reasons. The Azure agent looks for `##vso[` anywhere in a line, not only at the start, so a log line that contains it is read as a command. The GitHub runner trims leading whitespace before looking for `::`, so an indented log line such as `  ::add-mask::x` or `  ::stop-commands::x` is a command too. Until issue #79 (sanitize all cluster-derived text) is done, do not print logs of untrusted workloads on Azure Pipelines or GitHub Actions.

## Tests

`helm test` prints only whether each test passed or failed. The reason is in the log of the test pod, and the
pod may be gone by the time someone looks, so `tests` reads the test objects, their pods, their events and
their logs in one command. It looks only at test hooks that are Pods or Jobs, the kinds `helm test` runs.

The live object decides the result first: a running test is `running`, and a finished one takes its outcome
from its pod or Job. When the object was deleted, the phase Helm recorded for the last run (`Succeeded` or
`Failed`) is all that is left, and the result comes from it. With no record the test was never created, which
is `not run`. A failed lookup is `error`.

`not run` is not a problem, so the exit code stays 0. `--wait` does not treat it that way: Helm runs the test
hooks one after another, so a `not run` test may still be about to run, and `--wait` keeps polling until none
is left.

A Job can retry with new pods, so the exit code comes from the newest pod only. An older failed pod must not
decide the result of a Job that later succeeded. The duration still covers all its pods.

The command cannot tell an earlier run from a new one. It sees the pod that is there, and a pod is replaced
only when `helm test` runs the test again. So a finished test counts as finished until then, and `--wait`
started before a new run can return with the result of the earlier one.

## Images

`images` is a separate command rather than a `health` section. `health` follows `helm --wait` semantics and
is used for waiting, so it must stay what Helm would wait for. Which image runs, and whether the pods are
on the declared template, is a question about provenance that a wait loop does not need answered.

The declared image comes from the manifest's pod template (init containers, then containers), and the
running image from the pod spec of each live pod, not from `status.containerStatuses[].image`. The runtime
normalises the status image (it may show a resolved or fully qualified name), so the spec is the value the
kubelet was asked to pull and the one that compares with the manifest. The digest is taken from the status
`imageID`, because the spec only carries one when the tag is pinned by digest. Pods are grouped by
(spec image, digest), so one tag running with two digests shows up as two groups. A pod without a declared
container is grouped as `(missing)` and counts as a mismatch, so a stale rollout (a container added in the new
revision while old pods still run) is not hidden. Succeeded and Failed pods are dropped for the four controller
kinds: they are not part of the rollout, and an evicted pod of an old ReplicaSet would otherwise keep reporting
"not rolled out" after the rollout has completed. Jobs and bare Pods keep them, since a finished pod is their result.

Outdated detection (pods not on the declared template) is computed for two kinds only. StatefulSet pods are
compared with `status.updateRevision` through `controller-revision-hash`. Deployment pods are compared with
`pod-template-hash` of the newest owned ReplicaSet (highest `deployment.kubernetes.io/revision`). DaemonSets,
ReplicaSets, Jobs and bare Pods report their images and digests but no outdated count. DaemonSet status has no
`updateRevision` (unlike StatefulSet status), so there is no single revision to compare its pods with; DaemonSet
rollout is checked by `health`. If ReplicaSets cannot be listed, only the
outdated count of the Deployment is skipped and a warning is printed.

Mutable tags (`latest`, no tag, one tag with several digests) are warnings, not problems. The tag may be
moved on purpose, and the running image still matches the declared one, so the exit code stays 0. A
mismatch, a digest-pinned image that runs another digest, an absent workload or an outdated pod is a problem
(exit 2), because the running state differs from what the release declares.

## Admission webhooks

`webhooks` reads the validating and mutating webhook configurations and asks which of them intercept the
release's objects. The matching is a pure function in `internal/kube`, unit-tested without a cluster; the
command only gathers the inputs (configurations, objects, Namespace labels, Services, EndpointSlices). Rules,
scope, `namespaceSelector` and `objectSelector` follow the API server's matching, with the approximations
below.

The approximations are explicit rather than silent. `matchConditions` are CEL and are not evaluated: the
webhook is assumed to match and the NOTE says so. The version is ignored unless `matchPolicy` is `Exact`,
approximating equivalent versions. If a Namespace is not found (Helm has not created it yet), its labels are
only `kubernetes.io/metadata.name` plus the labels of a Namespace object the release declares. A Forbidden on
a Namespace, Service or EndpointSlice is assumed to match, with a note, so a read-only RBAC gap does not hide
a webhook. Only the stored revision objects are checked; the live objects are not.

A webhook fails closed when its failure policy is `Fail` and one of: the Service is missing, the Service has
no ready endpoints, or the CA bundle has expired. A URL webhook has no endpoints to
inspect, so only an expired CA bundle makes it fail closed. Configurations installed by the release are always listed, even when no object matches, because
the release itself is what would break its own install or upgrade. Exit code 2 when any webhook fails closed.

## RBAC checks (can-i)

`can-i` asks the API server, with SelfSubjectAccessReviews, whether the caller may use each verb Helm needs. It
uses SelfSubjectAccessReview rather than SubjectAccessReview: the global `--as` and `--as-group` flags already make
the client act as the other user, so the answer is exactly what that user would get, and the caller needs no
permission to review others. Impersonation itself needs the `impersonate` verb.

The verbs follow what Helm does. Objects: `get` (Helm reads the live object first), `create` (new objects),
`patch` (upgrades, three-way merge), `delete` (uninstall, objects dropped from the chart and hook delete
policies). Release records: `get` and `list` (history and lookups), `create` (one per revision), `update`
(status) and `delete` (pruning old revisions).

Reviews are deduplicated by (group, resource, namespace, verb), so a Secret in the manifest and the release
records share their reviews. A review has no object name, so RBAC limited to some `resourceNames` is answered as
denied. Kinds are resolved through the RESTMapper; a kind the cluster does not serve is taken from a CRD the release
ships, and otherwise guessed with a note, since the guess may be wrong.

## Flux HelmReleases

`flux status` reads the HelmRelease CR to resolve the release name and storage namespace and to show its
conditions. The name is `spec.releaseName`, else `[targetNamespace-]name`, shortened when longer than 53
characters; the storage namespace is `spec.storageNamespace`, else the HelmRelease namespace. The history
itself still comes from the release records, in the same format as `history`. Objects it checks (sources,
`valuesFrom`, `dependsOn`) are fetched with get only, and kinds are resolved by group and kind through the
RESTMapper, so the check does not depend on the served API version. A missing CRD, a missing object or a
Forbidden becomes a failed check rather than a command error. Only the key names of `valuesFrom` objects are
inspected, never their values. Remediation `next` is derived from the counters of `lastAttemptedReleaseAction`
with Flux's defaults: `remediateLastFailure` is false for install and, for upgrade, true when `retries` is
above 0; the strategy is `rollback`; negative retries are unlimited; `RetryOnFailure` skips remediation. An
OCI HelmRepository without a Ready condition is fine, since Flux does not reconcile it. `dependsOn` cycles are
found by walking the dependencies transitively, fetching each HelmRelease once. Exit code 2: the Ready condition
is missing or not True, the latest revision is failed or pending, there are no release records, or a source,
`valuesFrom` or `dependsOn` check fails.

## ArgoCD Applications

`argo resources` reads the Application CR: `spec.source`/`spec.sources` and `status` (sync, health,
`operationState`, `resources`). LIVE is a get of each listed object. TRACKING comes from the
annotation `argocd.argoproj.io/tracking-id` (app id `APP` or `APPNS_APP`), else the label
`app.kubernetes.io/instance`. Hooks never count.
Exit code 2: the app is not Synced or not Healthy, or a non-hook resource is OutOfSync, Degraded or
Missing, not present in the cluster, or has tracking that is not ok. Unknown or empty statuses are not
problems.

## Lint

`lint` renders a local chart (directory or `.tgz`) with the Helm SDK engine, as `helm template` does, and
never contacts the cluster: `lookup` is empty and `.Capabilities` holds Helm's defaults. Helm stops at the
first failing template and names only a file and line of output, so when the chart does not render as a
whole, each executable template is rendered on its own, and every problem is reported with the rendered
lines around it. The render step lives in `internal/render`, so the upgrade diff (#17) can reuse it.
Values come from local `-f` files and `--set` only. Secret values in context lines are masked, and exit
code 2 means problems were found, 1 means the chart or values could not be loaded. See
[ADR 0006](adr/0006-client-side-chart-rendering.md).

## Snapshot

`snapshot` collects the evidence of one release (see the [README](../README.md#snapshot) for the layout) and
stays within the read-only rule (ADR-0003). It is built from the following decisions.

- **Reuses the commands.** Each command part is the output of an existing command, run through
  `NewRootCommand` with a child `Options` that shares the parent's `*Clients` (no second connection, and the
  same fakes in tests), with `Output` set to `json`. The `RunE` functions are not refactored, so a file has the
  same content as the command prints when run by hand, and a change to a command reaches the snapshot
  without a second code path. `manifests` is the exception: it is requested as `table`, which is already the
  plain YAML stream.
- **Collect once, write to a sink.** Parts are collected into a map of path to bytes, then written either
  to a directory or to a `.tgz`. With `--archive`, nothing else touches the disk.
- **`ErrProblems` is success.** A command returns `ErrProblems` (exit 2) for drift, unhealthy pods or blocked
  objects. Those findings are why someone takes a snapshot, and the output is complete, so the part is `ok`
  and its file is kept. Only a failure that prevents output (a lookup or API error) makes a part `error`.
- **Flux and Argo "not installed" is skipped.** Most releases are not managed by Flux or ArgoCD, so
  "CRD is not installed" and "not found" mean the part does not apply. Recording them as errors would make
  every snapshot of a plain Helm release fail. They are matched on the error texts of `flux status` and
  `argo resources`, so a change to those messages must update the snapshot too. Other errors still fail the part.
  The lookup is by RELEASE name in the release namespace only: a HelmRelease in `flux-system` or an Application in
  `argocd` is reported as skipped, and the user runs `flux status` or `argo resources` for it.
- **Only context in `meta.json`.** The metadata holds the release identity, the kubeconfig context, the server
  version and the caller's user and groups. It does not hold environment variables: they often carry tokens
  and passwords, and the snapshot already holds enough sensitive data. The helm-release-logs plugin takes the
  environment route; snapshot deliberately does not.
- **SelfSubjectReview is the only non-GET call.** It asks the API server who the caller is, so the snapshot
  can say whose access it was taken with. It creates nothing that is stored, so the cluster is unchanged.
  If it is forbidden or not served, `user` and `groups` are omitted.
- **Records can be re-applied.** Server-set fields (`resourceVersion`, `uid`, `creationTimestamp`,
  `managedFields`, `generation`, `selfLink`) are dropped from each record, so `kubectl create -f records/`
  can recreate them. `kubectl apply -f` is not the restore path: client-side apply stores the whole object in the
  last-applied-configuration annotation, limited to 256 KiB, which typical release records exceed.
- **Full logs, capped and sanitised.** A post-mortem needs what a container printed before it crashed, so
  logs are read from the start rather than tailed, and a restarted container also gets its previous log. Each log
  read stops at 1 MiB, which bounds one container's size and keeps the beginning of a long log; the truncated log
  ends with a marker line, since the end is what a tail would have kept. Log text is untrusted container output, so each
  line passes through `stripUnsafe`, as `health --logs` does: escape sequences and control characters are
  removed, and the files are safe to print in a terminal.
- **Private files.** Every file is written with mode 0600 in a 0700 directory, which is forced to 0700 even when
  an empty directory already existed (the archive's entries are 0600 too), because records and values can hold secrets.

## Invocation modes

One `main`, built twice by goreleaser as `helm-debug` and `kubectl-helm_debug`, plus a Helm plugin
tarball that bundles `helm-debug` with a legacy-format `plugin.yaml` (ADR-0001). Help text uses
the name the tool was invoked by:

- `kubectl-*` in `argv[0]` → `kubectl helm-debug`
- `HELM_PLUGIN_NAME` set → `helm debug`

Helm strips its global flags from plugin arguments and passes them as env vars. These are applied
as flag defaults in every mode, and explicit flags win:

| Env | Flag |
|---|---|
| `HELM_NAMESPACE` | `-n` |
| `HELM_KUBECONTEXT` | `--context` |
| `KUBECONFIG` | `--kubeconfig` |
| `HELM_KUBETOKEN` | `--token` |
| `HELM_KUBEAPISERVER` | `--server` |
| `HELM_KUBEASUSER` / `HELM_KUBEASGROUPS` | `--as` / `--as-group` |
| `HELM_KUBECAFILE` | `--certificate-authority` |
| `HELM_KUBEINSECURE_SKIP_TLS_VERIFY` | `--insecure-skip-tls-verify` |
| `HELM_KUBETLS_SERVER_NAME` | `--tls-server-name` |
| `HELM_DRIVER` | `--storage` |
| `HELM_DEBUG` | `--verbose` |

`--debug` is not used, because Helm consumes it as its own global flag.

## Output and exit codes

- `table` (default): colors only on a TTY and only when `NO_COLOR` is unset.
- `json`/`yaml`: the same result structs.

Exit codes: `0` ok, `1` execution error, `2` problems found. Code 2 is returned via `cli.ErrProblems`
after the full output has been printed.
