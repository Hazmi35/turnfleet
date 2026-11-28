# Architecture Decision Records

One file per decision that was not obvious from the code. Format: context,
decision, consequences. Numbered, never renumbered, never deleted. A superseded
decision gets a new ADR that says so.

| ADR | Decision |
| --- | --- |
| [0001](0001-addressing-modes.md) | Addressing modes and relay capacity: per-relay identities instead of replicas behind one IP. |
| [0002](0002-coturn-data-plane.md) | coturn stays a separate, unmodified upstream image (BSD-3-Clause), never vendored. |
| [0003](0003-service-port-ranges.md) | Relay port ranges are never expressed as Service ports. |
| [0004](0004-listener-exposure.md) | Listener exposure: per-relay node ports, not a shared Service. |
| [0005](0005-metrics-source.md) | Metrics come from coturn's Prometheus endpoint; per-code allocation failures come from the probe. |
| [0006](0006-drain-semantics.md) | Drain semantics: out of `turnURIs` first, delete after allocations reach zero or `drainTimeout`. |
| [0007](0007-probe-vantage-point.md) | The probe runs in-cluster for configuration and from outside for reachability. |
| [0008](0008-coturn-config-rendering.md) | coturn configuration is rendered into a ConfigMap, from flags verified against the pinned image. |
| [0009](0009-partitioned-listener-ports.md) | Partitioned relays get their own listener ports: a listening socket binds once per address. |
| [0010](0010-harness-agnostic-agent-config.md) | The agent harness is harness-agnostic: canonical content under `.agents/`/`hack/agent/`, thin per-harness wiring. |
| [0011](0011-pin-provenance-in-place.md) | Version pins live next to what they pin; `docs/versions.md` records only the pins that are held, and why. |
| [0012](0012-cross-pool-address-conflict.md) | Cross-pool relay address conflicts are a rejected state. The reconciler compares held identities and reports `AddressConflict` and `Degraded` on both pools. |
| [0013](0013-addressing-family.md) | Address families: `IPv4`, `IPv6` and `DualStack`, one relay identity per family per node. |
| [0014](0014-helm-chart-delivery.md) | The chart installs the controller; `config/` stays the source of truth, held together by `make helm-drift`. |
| [0015](0015-vantage-result-delivery.md) | A vantage runner publishes its result in a `<pool>-vantage` ConfigMap. The controller reads it into the `ReachableFromVantage` condition and cannot mask it. |
| [0016](0016-release-signature-storage.md) | Release signatures and attestations live in the registry on cosign's tag-based storage. The cosign pin is therefore held on the v2 line. |
| [0017](0017-release-trigger-and-chart-version.md) | The GitHub release is what publishes a version, and the chart carries the application's version. |
| [0018](0018-addressing-mode-podip.md) | The `PodIP` addressing mode puts relays in their own network namespace, on addresses declared per node. The address is read back from the pod, and a mismatch drains the relay. |
| [0019](0019-one-address-is-never-split-across-nodes.md) | One address is never split across nodes. The only layers that read the destination port are the node holding the address and a load balancer. ADR 3 and ADR 4 keep a load balancer out of the peer's path. |
| [0020](0020-relay-config-secret.md) | The rendered relay configuration is delivered as a Secret, not a ConfigMap: it embeds the shared HMAC secret. |
| [0021](0021-drain-before-delete.md) | Drain ordering: a drain is recorded on the pod in one pass and the pod deleted in a later one, one relay at a time. |
| [0022](0022-probe-status-records-outcomes.md) | A relay's probe status records its outcome and changes only when the outcome does. The probe schedule lives in the controller's memory. |
| [0023](0023-relay-bind-decided-on-the-node.md) | A relay on a node with two different addresses advertises the `ExternalIP` and decides on the node which address it binds. It binds the `ExternalIP` if an interface holds it, and the `InternalIP` behind 1:1 NAT. `turnfleet.hzmi.dev/relay-bind` skips the decision. Amends ADR 1 and ADR 13. |
| [0024](0024-externalippool-bind-address.md) | An `ExternalIPPool` entry declares the local address a relay binds (`bindAddress`) apart from the public address it advertises (`address`). The identity stays `(address, port range)`. The administrator keeps attaching and configuring the addresses. Amends ADR 1. |

Related documents that are not ADRs: [`../architecture.md`](../architecture.md),
[`../capacity-model.md`](../capacity-model.md),
[`../limitations.md`](../limitations.md),
[`../versions.md`](../versions.md).
