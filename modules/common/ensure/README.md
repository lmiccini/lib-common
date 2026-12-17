# ensure: Server-Side Apply variant of CreateOrPatch

Spike branch evaluating approach 4 of the reconcile-loop comparison
("Server-Side Apply (SSA)", the "Future lib-common rewrite" row in the
review table) as an alternative to hand-written merge helpers (PR #681)
and the dry-run-confirmation helper (`dryrun-createorpatch`).

## What it is

`ensure.CreateOrApply` applies the desired object state with
[Server-Side Apply](https://kubernetes.io/docs/reference/using-api/server-side-apply/):

```go
obj := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
op, err := ensure.CreateOrApply(ctx, r.Client, obj, func() error {
    // set the DESIRED state; the API server merges it
    obj.Spec = desired.Spec
    return nil
}, ensure.Options{FieldManager: "my-operator"})
```

The API server performs the merge, so the whole class of
server-defaulting bugs disappears without per-field client-side code:

| Problem | Update-based CreateOrPatch | ensure.CreateOrApply (SSA) |
|---|---|---|
| Desired spec omits server-defaulted fields | spurious diff on every reconcile | fields not sent are preserved (owned by other managers / defaulting) |
| Detecting a no-op | in-memory DeepEqual (wrong for defaulted fields) | resourceVersion unchanged = no write; `OperationResultNone` |
| Removing a field/override | impossible (omitted = keep) | pruning: fields this manager applied but no longer sends are removed |
| Fields set by other controllers | overwritten wholesale | preserved via field ownership |

## What the envtest suite validated (k8s 1.37)

- create via apply, with full API-server defaulting;
- re-applying an identical under-specified spec is a true no-op:
  same `resourceVersion`, `OperationResultNone`, defaults (incl. the
  allocated `clusterIP`, `targetPort`, `sessionAffinity`, pod-level
  `terminationMessagePath`/`imagePullPolicy`) survive;
- a changed port replaces the port entry and `targetPort` follows,
  matching create semantics;
- fields removed from the desired state are pruned (annotation key,
  `publishNotReadyAddresses`);
- fields set by other writers (`Update`-style, e.g. kubectl) are
  preserved, and our no-op apply stays `OperationResultNone`;
- objects created by Update-based reconciliation (pre-migration) are
  taken over by the first forced apply, cleanly and one-time;
- a second field manager gets a proper `409 Conflict` without
  `ForceOwnership`, and wins with it.

## Adoption constraints (why this is a pivot, not a drop-in)

1. **The fake client requires controller-runtime >= v0.23**: older
   versions reject apply patches outright
   (kubernetes/kubernetes#115598). Since v0.23 the fake tracker
   implements apply merges, so operator unit tests work against
   `fake.NewClientBuilder()`; it does not track managedFields, so
   ownership and conflict behavior must be covered by envtest tests,
   and no-op detection uses a pre/post state comparison (not
   resourceVersion) because the fake tracker bumps resourceVersion on
   every apply.
2. **The MutateFn contract changes**: the closure must produce the
   desired state, not a merge with the live object. Existing
   lib-common mutate closures (label/annotation merging,
   `MergeServicePorts`, `MergeContainersByName`, owner refs) encode
   Update semantics and have to be rewritten per helper.
3. **Field-manager upgrade story**: objects previously reconciled via
   Update need one forced apply to take ownership; that apply writes
   managedFields but is reported as `OperationResultNone` when the spec
   is unchanged (it is not a change the operator needs to react to).
   Rollback to Update-based code after migration is safe (Update
   ignores ownership).
4. **Per-manager naming**: each operator needs a stable, distinct
   `FieldManager` name; helpers wiring `SetControllerReference` must
   apply the ownerRef (it becomes an owned field like any other).
5. Status updates still need the status subresource; SSA on the main
   resource ignores `status`, same as Update for subresource kinds.

## Native helper conversion

Since controller-runtime v0.23 the fake client handles apply merges, the
lib-common wrapper helpers (`Service`, ...) can convert to
`ensure.CreateOrApply` internally: their public API is unchanged (they
hold the desired object and the MutateFn is internal), so operators get
SSA semantics by bumping lib-common without touching their code, and the
client-side merge/normalize helpers (`MergeServicePorts`, per-field
default guards, ...) are deleted instead of maintained.

All wrapper helpers are converted: configmap, cronjob, daemonset,
deployment, job (create path), networkpolicy, pdb, pvc, role,
rolebinding, route, secret (all three sites), service,
serviceaccount and statefulset. In each of them:
- the closure sends labels/annotations/spec/ownerRef from the desired
  object only - the API server merges, so server defaults
  (clusterIP, targetPort, imagePullPolicy, terminationMessagePath,
  ...) survive without normalization and repeated reconciles write
  nothing;
- fields this manager previously applied and no longer sends are
  pruned - e.g. `RemoveAnnotation` and networkpolicy rule removal now
  work through pruning, which also means they can only remove keys
  this manager owns (fields owned by other writers are preserved,
  verified in envtest);
- the field manager is `helper.GetFieldManager()` - derived from the
  reconciled CR kind, following the `GetFinalizer` convention;
- a desired reorder of init containers is applied (verified in
  envtest): the structured-merge-diff list-map merge emits shared
  entries in the applied order.

Client-side crutches that SSA replaces were deleted: the
networkpolicy `normalizeSpec` (the API server defaults protocol and
policyTypes) and the statefulset container merge helpers are no
longer wired into the reconcile paths.

Deliberate exceptions:
- `job.updateTTL` stays a merge patch: it writes a single field of a
  spec the same field manager applied in full elsewhere, and a subset
  apply would prune the rest of the Job spec.
- `pvc.CreateOrPatch` and `secret.CreateOrPatchSecretPreserve` keep
  their spec/data-once semantics by mirroring the live values on
  updates: omitting them would prune the fields applied at creation,
  sending the desired ones would revert user-grown storage or rotate
  generated credentials.
- `route.CreateOrPatch` mirrors the router-assigned host from the
  live status when the desired host is empty (a co-managed field,
  like mariadb-operator's galera active-pod selector).

Known semantic deltas vs the Update-based helper (by design):
- label/annotation keys this manager applied are pruned when removed
  from the desired spec (previously live-only keys were retained
  forever);
- annotations set by other writers can no longer be force-removed;
- a desired label/annotation map of nil is omitted from the apply
  payload, so stale keys linger (an explicitly empty map would prune
  them; typed marshaling cannot distinguish the two).

Annotation-removal tests moved from the fake-client unit suite to
envtest: the fake client's apply implementation does not track
ownership or prune.

## Pilot

mariadb-operator (branch `ssa-createorpatch` in the fork) migrates its
galera/backup reconcile paths and drives `GaleraReconciler.Reconcile`
against envtest: services created with server defaults, repeated
reconciles produce no writes, fields owned by the operator's field
manager, and an active-pod switch made the way the in-container galera
script does it survives the next reconcile.

## Recommendation

SSA is the only approach that solves all three problems at once
(default preservation, no-op detection, field removal) with a single
generic helper and no per-field maintenance. With controller-runtime
v0.23+ the fake client handles apply merges, so operator unit tests
keep working; the remaining migration cost is the MutateFn rewrite per
helper and the staged rollout across operators.
