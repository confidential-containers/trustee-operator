# Trustee Version Selection and Operator Upgrades

`TrusteeConfig.spec.trusteeVersion` is opt-in. It selects both the
configuration templates and the operand (KBS) image that the operator manages:

| `spec.trusteeVersion` | Behavior |
| --- | --- |
| `vX.Y` (e.g. `v0.23`) | Render templates from `config/templates/vX.Y` and deploy the `trusteeImage` from that directory's `version.json`. The resolved version is reported in `status.trusteeVersion`. An explicit version is authoritative: it takes precedence over the `KBS_IMAGE_NAME` environment variable. |
| `default` | Resolve the `config/templates/default` symlink (the current stable version) and record the resolved version, e.g. `v0.23`, in status. This moves with the operator: a newer operator re-resolves `default` to its own stable version. |
| unset, on a **new** `TrusteeConfig` | Use `default` (current stable version). |
| unset, on an **existing** `TrusteeConfig` | Legacy behavior: the operand **image** is pinned to whatever is already running, so an operator upgrade never re-images it. Other changes (replicas, env, config) made to the `KbsConfig` still reconcile. `status.trusteeVersion` stays empty because the version is unknown. |

## Upgrading the operator from a release without `trusteeVersion`

A `TrusteeConfig` created by an operator release that predates version selection
(e.g. v0.22) has no `spec.trusteeVersion`. When the operator is upgraded:

1. The new operator image is installed.
2. The operand **image** is pinned to the one already running: the operand
   Deployment is never rolled to the new default image as a side effect of the
   upgrade. Other edits still reconcile — if you change the `KbsConfig`
   (replicas, env vars, mounted config, etc.), the operator rolls those changes
   out while keeping the same operand image.
3. `status.trusteeVersion` remains empty, because the running version cannot be
   inferred from the cluster state.

The operator uses the
`trustee.confidentialcontainers.org/version-selection` annotation on the operand
Deployment to distinguish deployments it created from pre-upgrade deployments.
Only an explicit `spec.trusteeVersion` opts the operand into image management,
at which point the operator will roll the image to match the selected version.

## Adopting version management

To bring a legacy configuration under version management, set the version
explicitly, for example:

```sh
kubectl patch trusteeconfig trusteeconfig -n operators --type=merge \
  -p '{"spec":{"trusteeVersion":"v0.23"}}'
```

The operator then renders the v0.23 templates, updates the `KbsConfig`, and rolls
the operand to the v0.23 image.

To run an additional, independently versioned operand, create another
`TrusteeConfig` (in a different tenant namespace when using multi-namespace
watch mode) with an explicit `trusteeVersion`:

```yaml
apiVersion: confidentialcontainers.org/v1alpha1
kind: TrusteeConfig
metadata:
  name: trusteeconfig
  namespace: tenant-v023
spec:
  profileType: Permissive
  kbsServiceType: ClusterIP
  trusteeVersion: v0.23
```

Only versions bundled with the operator image are valid for a **new**
configuration. This release bundles `v0.23`; older versions such as `v0.22`
were intentionally removed because pre-upgrade operands keep running unmanaged.

## Upgrading the operator with an explicitly pinned operand

When a `TrusteeConfig` pins an explicit version (e.g. `trusteeVersion: v0.23`)
and the operator is later upgraded to a release that no longer bundles that
version's templates (e.g. a future v0.24 that drops `config/templates/v0.23`):

1. The explicit version is treated as authoritative. The operator does **not**
   fall back to the `KBS_IMAGE_NAME` override or to `:latest`.
2. The operand **image** is pinned to the one already running: it is **not**
   rolled to the new default image. Other `KbsConfig` changes still reconcile.
3. `TrusteeConfig.status.trusteeVersion` continues to report the pinned version,
   and `status.statusDescription` explains that the requested version is not
   available in the current operator release. A `TrusteeVersionUnavailable`
   event is recorded on the `KbsConfig`.

This is why the operator-wide `KBS_IMAGE_NAME` environment variable only applies
to unversioned configurations. For a configuration with an explicit version, the
image always comes from the bundled `version.json`, so a new operator release
cannot silently roll a pinned operand.

A `trusteeVersion: default` configuration behaves differently: `default` is
meant to track the current stable version, so it moves to the new stable version
when the operator re-resolves the `default` symlink.

To move a frozen, pinned operand onto a supported version, set
`spec.trusteeVersion` to a version that the current operator bundles (for
example `v0.24` or `default`). The operator then renders the matching templates
and rolls the operand accordingly.
