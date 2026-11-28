# Pinned versions

Every version this repository builds with, tests against, or deploys is pinned,
and nothing is fetched at an unpinned version. The pins live next to what they
pin. There is one copy of each number and no second table to drift:

* Go: the `go` directive and the `tool` directives in `go.mod` (repository
  tools) and `tools/go.mod` (the lint toolchain). The `GO_VERSION` env in the
  workflows tracks the `go` directive.
* Build, test and cluster tooling: `Makefile` (`CONTROLLER_TOOLS_VERSION`,
  `ENVTEST_K8S_VERSION`, `KUSTOMIZE_VERSION`, `KIND_IMAGE`, `HELM_VERSION`,
  `MULTUS_IMAGE`, `CNI_PLUGINS_VERSION` with `CNI_PLUGINS_SHA256`).
* golangci-lint: the `tool` directive in `tools/go.mod`, matched by
  `.custom-gcl.yml`; its plugin modules are pinned in `.custom-gcl.yml` alone.
* Container images: the `Makefile` (`GO_IMAGE`, `RUNTIME_IMAGE`, `KIND_IMAGE`,
  `COTURN_IMAGE` with `COTURN_IMAGE_DIGEST`), referenced as `tag@sha256:digest`.
  `.github/workflows/image.yaml` repeats `GO_IMAGE` and `RUNTIME_IMAGE` in its
  `env`, because the published images are built there.
* GitHub Actions: pinned by commit SHA in `.github/workflows/`, each with the
  tag the SHA came from as a comment.

Bumping a version is a pull request that moves every copy of it together.
`.github/pull_request_template.md` asks for it, and Renovate groups the bumps
that must move as one unit (`renovate.json`). What follows is the part the
manifests cannot express: which pins are deliberately held, and why (ADR 11).

## Notes on the Go toolchain

* The repository requires Go 1.27.4 (`go.mod` `go`). controller-runtime itself
  requires Go 1.26.0, so the pin is deliberately newer than the floor its
  dependencies set. A build therefore cannot silently pick an older toolchain.
  The patch release also fixes GO-2026-6859, an HTTP/1 `MaxBytesReader` header
  race in `net/http` that is reachable from the controller's client and from
  the coturn scrape, so go1.27.3 fails `make vuln`.
* `go`/`tool` directive support landed in Go 1.24, so the pinned toolchain can
  carry the `tool` directives that replace the old `tools.go` blank imports.
* The lint toolchain alone lives in a separate `tools/` module. golangci-lint's
  dependency graph (several hundred modules) must not enter the module graph of
  the shipped binaries.

## Held modules and vulnerability floors

Two transitive dependencies are held at or above the versions that fix known
vulnerabilities, because `make vuln` (govulncheck) fails on a reachable one.
`google.golang.org/grpc` is held at `v1.83.2`. That version fixes GO-2026-6443,
an xDS (Envoy's discovery service API) server panic on a request carrying
neither `:authority` nor `Host`. It also fixes GO-2026-6348, heap exhaustion via
HTTP/2 DATA frame fragmentation.
`go.opentelemetry.io/otel/*` is held at `v1.47.0`. That version fixes
GO-2026-6505, in the OpenTelemetry Protocol (OTLP) trace exporter and SDK, and
GO-2026-6974, an attribute value length limit bypass through U+FFFD runes in the
SDK. Lowering either floor re-introduces a failing `make vuln` run.

Neither grpc advisory is reachable from this code today: `make vuln` lists them
among the vulnerabilities in packages the build imports but does not call. The
import path runs from controller-runtime's metrics filters through
`k8s.io/apiserver`'s webhook token authenticator. It ends at the egress
selector, which is a gRPC client. Turnfleet serves no gRPC, so the xDS server
panic has no path in. The floor stays current because the module is pinned here
anyway and the fix is an upstream backport, not because the code is exploitable.

`k8s.io/kube-openapi` is held at `v0.0.0-20260721132016-d427ff9ee9ad`, the
version every `k8s.io/*` v0.37.2 library requires. kustomize `v5.8.3`
(`kyaml v0.21.3`) requires a newer kube-openapi. That version's schema
conversion switched to `sigs.k8s.io/structured-merge-diff/v7`, which does not
type-check against `k8s.io/apimachinery@v0.37.2` (it still uses v6). The module
graph therefore resolves to kustomize `v5.8.2`, which is what the `tool`
directive pins. Moving past that requires the whole `k8s.io/*` set to move.
That is a deliberate change, not a Renovate bump.

## Container images

Images are referenced as `tag@sha256:digest`, and the digest is the multi-arch
index digest unless stated otherwise. A build therefore cannot pick up a
re-pushed tag.

`COTURN_IMAGE` also carries the tag alone, because the kind nodes are loaded by
tag and the loader has no form that takes an index digest. `COTURN_IMAGE_DIGEST`
is what that tag must resolve to, and `make load-coturn` verifies the two before
loading. Digest pinning of the relay image itself is enforced by the validating
webhook and covered by the webhook envtest suite.

The loader is not `kind load docker-image`. That target imports the archive with
`ctr images import --all-platforms`, and `docker save` writes the multi-arch
coturn index with a blob only for the platform it pulled. The import then looks
for the other platforms and fails with `content digest ... not found`. `make
load-coturn` saves the image once and imports it into each node without
`--all-platforms`, so the node takes its own platform and ignores the rest.

A coturn bump is a Renovate pull request. `renovate.json` extracts the
`COTURN_IMAGE`/`COTURN_IMAGE_DIGEST` pair as a single dependency, so the two can
never move apart. `make load-coturn` rejects a tag that does not resolve to
the recorded digest. `renovate.json` also groups the example pool in
`config/samples/` with that pair, so one pull request moves both. Two copies of
the tag still move by hand. The webhook test fixtures pair it with a
placeholder digest that is syntactically valid, not the real one.
`test/e2e`'s `defaultCoturnImage` is skipped by Renovate's default
`ignorePaths` (`test/**`), and `make test-e2e` overrides it with the Makefile
value anyway.

A coturn bump also re-captures
`internal/relay/testdata/coturn-<version>-help.txt`, the flag list
`TestRenderedFlagsExistInPinnedCoturn` holds the renderer to.

Renovate maintains the other image pins in the `Makefile` the same way.
`KIND_IMAGE`, `GO_IMAGE` and `RUNTIME_IMAGE` are each extracted as one
dependency holding its `tag@sha256:digest`. The extraction is needed because the
Dockerfiles name their base images only as `ARG`s that the Makefile passes at
build time. A default manager sees `FROM ${GO_IMAGE}` and no version to
resolve. `GO_IMAGE` carries the Go toolchain and is grouped with the `go`
directive and the workflows' `GO_VERSION` (`go toolchain` in `renovate.json`).
`KIND_IMAGE` is what the `kind node image` rule groups. Distroless `nonroot` is
a tag rather than a version, so that dependency is digest upkeep.
`GO_IMAGE` and `RUNTIME_IMAGE` are extracted a second time from the image
workflow's `env`, under the same dependency names. One pull request therefore
moves both copies of each.

The coturn image is the upstream, unmodified BSD-3-Clause data plane. It is
never vendored into this repository (see `docs/adr/0002-coturn-data-plane.md`).

## Helm

Helm, which lints and renders `charts/turnfleet`, is the one pinned tool that is
not a Go module and not an image. `HELM_VERSION` in the Makefile is the pin. The
`helm` target downloads the release archive from `get.helm.sh` into
`$(LOCALBIN)` unless that version is already there. It then checks the archive
against the `.sha256sum` the same release publishes next to it. The checksum is
not a second pin. It comes from the version being installed, so a Renovate bump
moves the version and the checksum together. `renovate.json` reads the line
with a `github-releases` custom manager on `helm/helm`, which is where the tag
comes from. (`kind` is pinned the same way in the e2e workflow: version plus the
release's checksum.)

The chart carries no version of its own for the images. `make helm-install`
passes the Makefile's `IMAGE_REGISTRY` and `IMAGE_TAG`, the same values
`make deploy` sets on the cluster. Installed without those flags, the chart uses
its `appVersion`, which is the release version. The chart's `version` and
`appVersion` are the same number, `X.Y.Z` for the tag `vX.Y.Z`, and the released
image carries that number beside the tag. A release bumps both before it is
created, so an install without flags gets the released image.

## Multus and the CNI plugins

The kind cluster carries a secondary network so the e2e suite can run a `PodIP`
relay on a Multus attachment (`TestPodIPRelayOnAMultusAttachment`, ADR 18).
`make kind-up` installs both pins in this section into every cluster it is run
against, new or old. A local cluster and the CI cluster therefore match. Both
are Apache-2.0 test tooling. Neither is shipped in an image, linked into a
binary, or installed by the controller or the chart.

* **Multus** (`k8snetworkplumbingwg/multus-cni`, thick plugin).
  `MULTUS_IMAGE` in the `Makefile` is the daemon image by tag and digest
  (`v4.3.1-thick@sha256:…`). `test/fixtures/multus-daemonset-thick.yaml` is the
  manifest of the same release (`deployments/multus-daemonset-thick.yml` at
  `v4.3.1`), vendored unchanged: its sha256 is
  `24fb29530b760d28126bba76bd91fac8fd74100b53d9fc65943c223e3a82be30`. The
  manifest names the moving `snapshot-thick` tag. `make kind-multus` replaces
  that tag with `MULTUS_IMAGE` when it applies the file. The repository
  therefore never carries an unpinned reference in a form that gets applied.
  Renovate moves the image through a `docker` custom manager on the Makefile
  line. Tag and digest are one dependency, and `-thick` keeps it on the thick
  variant. Renovate cannot move the vendored file. A Multus pull request
  therefore has to re-vendor the manifest from the new tag and update the
  manifest's checksum by hand. The rule in `renovate.json` puts that in the pull
  request body.
* **Reference CNI plugins** (`containernetworking/plugins`). CNI is the
  container network interface. The kind node image ships `host-local`,
  `loopback`, `portmap` and `ptp` only. The attachment needs `macvlan` and the
  `static` IPAM plugin, so `make kind-cni-plugins` extracts only
  `CNI_PLUGINS_BINARIES` from `cni-plugins-linux-amd64-<version>.tgz` into
  `/opt/cni/bin` of each node. `CNI_PLUGINS_VERSION` and
  `CNI_PLUGINS_SHA256` are the pin. The target downloads the release archive
  into `bin/` and runs `sha256sum --check` on it before it extracts anything. It
  deletes an archive that does not match. The checksum is the one the release
  publishes for the archive. Renovate moves the two lines together through the
  `github-release-attachments` datasource, which reads the new release's
  checksum itself (a custom manager on the Makefile lines). If that ever stops
  working, the bump fails `make kind-up` at the checksum. The fix is to copy
  the new `.tgz.sha256` from the release by hand.

The e2e suite is amd64 only (see `docs/limitations.md`), which is why the
archive name carries `linux-amd64`.

## GitHub Actions

Actions are pinned by commit SHA, and the comment after each pin is the tag the
SHA came from. An upgrade is therefore a deliberate edit, and a re-pointed tag
cannot change what runs. The Developer Certificate of Origin (DCO) check runs
`hack/verify-dco.sh` from this repository instead of a third-party action. That
keeps the workflow free of extra pins and tokens.

## Release tooling

`.github/workflows/release.yaml` installs the two tools that sign, scan and
attest a release. It pins both in its own `env`. syft (`SYFT_VERSION`) is
pinned the way `e2e.yaml` pins the kind binary: the release tarball and its
sha256, checked before the binary runs. Neither pin is tracked by Renovate. A
bot bump of the signing tool is a change to a trust anchor. The checksum that
belongs to a download pin is not something a bot can compute.

cosign is held on the v2 line (`v2.6.5`, released 2026-08-06) although v3
exists. cosign v3 writes signatures and attestations as Open Container
Initiative (OCI) 1.1 referrer artifacts. ghcr.io does not serve the Referrers
API, so a v3-signed release is not discoverable there. The v2 line writes the
`sha256-<digest>.sig` and `.att` tags ghcr.io has served since 2021, which both
cosign v2 and v3 verify. Moving to v3 starts with ghcr.io serving that API
(ADR 16), not with a version bump.

## Agent tooling

Claude Code needs 2.1.278 or newer to read `AGENTS.md` instead of its own
`CLAUDE.md` (see the Provenance section).

The harness content itself carries no pin and names no vendor. The skills and
subagent definitions live under `.agents/` and the hook policy under
`hack/agent/`. Each harness is wired to them by symlinks and adapters (ADR 10).
Only a harness that reads the instruction file through its own rules needs a
floor version. That is why Claude Code is the only one named.

## Provenance

The pins were verified against these sources, not from memory:

* `kubectl`/`kind`/`controller-runtime`/`controller-tools`/`envtest` versions
  were cross-checked so that the envtest control plane (1.37.0) matches the
  `k8s.io/*` libraries (v0.37.2). controller-runtime requires v0.37.0 or
  later. The kind node image must stay on that same Kubernetes minor version
  (`renovate.json` groups it).
* Claude Code 2.1.278 is the floor for `AGENTS.md` support. The changelog at
  <https://github.com/anthropics/claude-code/blob/main/CHANGELOG.md> says
  "Added AGENTS.md support: in a project with no CLAUDE.md, Claude Code reads
  AGENTS.md instead". This repository relies on that behaviour.
* The `--license` flag of the pinned kubebuilder accepts only `apache2` and
  `none` (`kubebuilder init --help`). The project is therefore initialised with
  `--license none` and supplies its own AGPL-3.0-only header from
  `hack/boilerplate.go.txt`.
* Every coturn flag the renderer emits is checked against the pinned image with
  `turnserver --help`. The flags used are listed in
  `docs/adr/0008-coturn-config-rendering.md`.
