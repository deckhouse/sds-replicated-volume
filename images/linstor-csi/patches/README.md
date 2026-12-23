## Patches

### 001-requisites.patch

Fix multiple requisites

Sometimes Kubernetes may request multiple requisites in topology in CreateVolume request.
This patch considers just the first one as the requested node.

- https://github.com/piraeusdatastore/linstor-csi/pull/196

### 002-rename-linbit-labels.patch

Rename linbit labels

This patch renames following Linstor-csi-node labels: - linbit.com/hostname -> storage.deckhouse.io/sds-replicated-volume-hostname - linbit.com/sp-> storage.deckhouse.io/sds-replicated-volume-sp-

### 003-new-csi-path.patch

Change csi endpoint

Change csi endpoint from `linstor.csi.linbit.com` to `replicated.csi.storage.deckhouse.io`.

### 004-csi-add-new-topology-logic.patch

Add new topology logic

The driver reads our own CRDs for this, so the patch adds two module requirements:
`github.com/deckhouse/sds-node-configurator/api` and
`github.com/deckhouse/sds-replicated-volume/api`, each pinned to the commit
that last touched its `api/` directory. They used to be the `github.com/deckhouse/...`
copies, which stopped receiving our changes when those repositories were archived.

Two consequences worth knowing before regenerating this patch:

- The `sds-replicated-volume/api` module itself requires `k8s.io/apimachinery v0.35.2`,
  `k8s.io/api v0.35.1` and `sigs.k8s.io/controller-runtime v0.23.3`, so minimal version
  selection pulls the whole Kubernetes set of the driver forward from `v0.32.x`, together
  with `structured-merge-diff` v4 -> v6 and the `go` directive to 1.26.6. That is inherent
  to consuming the module; the alternative is a dedicated api tag with a conservative
  dependency set.
- `ReplicatedStorageClass.Spec.VolumeAccess` and `.Topology` are named string types in the
  fox api, not plain strings, so `pkg/driver/driver.go` converts them explicitly where it
  fills `volume.AccessibleTopologiesParams`.

The image therefore builds with the private-module credential, like every other Go image
in this repository.

### 005-add-filesystem-creation-on-mount-failure.patch

Add Filesystem Creation on Mount Failure

This patch introduces a mechanism to automatically create a filesystem on a volume if mounting fails due to a "wrong fs type" error. Specifically, if the filesystem type is `ext4` and the mount operation returns an error indicating a mismatch in filesystem type, the system will attempt to create an `ext4` filesystem on the volume. If the filesystem creation is successful, it will retry mounting the volume. This ensures that volumes are correctly formatted and mounted, reducing manual intervention in case of such errors.

### 007-fix-cve.patch

CVE fix

Bumps `google.golang.org/grpc` to v1.82.1 and `google.golang.org/protobuf` to v1.36.11,
pulling `golang.org/x/oauth2` and `genproto/googleapis/rpc` forward with them.

`006-fix-cve.patch` used to sit here and raised `golang.org/x/oauth2` to v0.27.0. It was
dropped: the Kubernetes set that `004` now brings in already resolves `oauth2` well past
that version, so the patch no longer had a line to change and would only fail to apply.

Bump golang.org/x/net, golang.org/x/text, golang.org/x/sys and google.golang.org/grpc to versions without known vulnerabilities.

### 008-fix-cve-grpc.patch

Raises `google.golang.org/grpc` v1.82.1 -> **v1.83.2** for **CVE-2026-84304** and
**CVE-2026-84303** (fixed in 1.83.1) and **CVE-2026-84445** (fixed in 1.83.2), the
Trivy findings against the built `linstor-csi` binary. Applied after 007;
`go.mod` / `go.sum` only.

### 009-fix-cve.patch

Raises `golang.org/x/net` v0.58.0 -> **v0.60.0** for **CVE-2026-78669** and
`golang.org/x/text` v0.41.0 -> **v0.42.0** for **CVE-2026-56851**. Applied after
008; `go.mod` / `go.sum` only.

### 010-fix-cve.patch

Raises `golang.org/x/net` v0.60.0 -> **v0.64.0** for **CVE-2026-97044** and
**CVE-2026-97047** (fixed in 0.64.0), **CVE-2026-78661** and **CVE-2026-97045**, and
`github.com/go-openapi/swag/yamlutils` v0.24.0 -> **v0.27.1** for **CVE-2026-85280**.
Applied after 009; `go.mod` / `go.sum` only.
