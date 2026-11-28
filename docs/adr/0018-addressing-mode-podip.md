# 18. The PodIP addressing mode

* Status: accepted
* Date: 2026-10-14

## Context

`HostNetwork` binds the node's `ExternalIP` (or its
`turnfleet.hzmi.dev/relay-address` override) and `ExternalIPPool` binds
secondary addresses declared in the pool. Both assume a relay address that
belongs to the node and is reachable from the peers' networks on its own.

Some clusters break that assumption. Azure Kubernetes Service with Cilium is the
named example (issue #15). Its nodes have no public address, inbound traffic
arrives only through a load balancer, and outbound goes through a NAT gateway. A
`hostNetwork` relay falls back to the node's `InternalIP` and advertises an
RFC 1918 address no peer can route to. It allocates, probes healthy in-cluster,
and serves no peer. Pod addresses, on the other hand, can be public there.
Cilium can allocate pod IPs from a public prefix. A Multus secondary interface
(`azure-ipam`, SR-IOV, macvlan) can hand the pod an address with its own IPAM.

What such a relay needs is its own address, held by the pod rather than by
the node. No Service and no load balancer may be in the path. A load balancer in
front of one public address is the shape this project removes (ADR 1, ADR 3,
ADR 4).

## Decision

`spec.addressing.mode: PodIP` runs one relay per address reserved for the
pool, in a pod with `hostNetwork: false`. The relay binds and advertises the
address the pod itself holds.

**Where the address comes from.** The cluster administrator declares the
reserved addresses on the relay node, in the annotation

```
turnfleet.hzmi.dev/relay-pod-addresses: "203.0.113.21/24, 203.0.113.22/24"
```

one entry per relay, each optionally with the prefix length its attachment
should ask its IPAM for. The declaration is per node and not in the pool spec,
and that is what separates this mode from `ExternalIPPool`. There the address
must already be attached to the node, and the pool only names it. Here the
administrator reserves an address for a pod, and the pod is where it lands. The
administrator owns the IPAM: the administrator attaches the addresses, routes
them and opens the ingress rules, so the administrator declares them.

**Why the address is declared, not observed.** A relay's identity is
`(address, portRange)` and its pod name is the hash of that identity. An
address that only became known after scheduling would leave the pod unnameable,
so the address has to exist before the pod does. The declaration is also what
keeps the identity stable: the same node and the same declaration always plan
the same relays.

**How the pod receives it.** `addressing.podIP` names the Multus
`NetworkAttachmentDefinition` the pod attaches, in the pool's namespace or as
`namespace/name`, through `attachmentRef`. The block is immutable, like `mode`
and `family`, and so is the reference. Omitting the block is how a pool says the
relay uses the pod's own address on the cluster's default network. That zero
value is the mode's only other spelling. The block cannot be present and name
nothing. Its one field must be set whenever the block is, a one-field
`AtLeastOneOf`, so `podIP: {}` is refused. The reference must also be non-empty,
so `podIP: {attachmentRef: ""}` is refused too. The controller asks for the
declared address in the pod's Multus annotation, which is what an IPAM that
honours a request needs:

```
k8s.v1.cni.cncf.io/networks: '[{"name":"relay-pods","ips":["203.0.113.21/24"]}]'
```

**Why the attachment's IPAM is not read instead.** Reading the address out of
the `NetworkAttachmentDefinition` cannot portably yield the address a given pod
will own. `azure-ipam` and SR-IOV attachments declare no addresses at all. A
macvlan attachment may use a `host-local` or `whereabouts` range, whose
allocation depends on the node and on what is already taken. So the address the
administrator declares is the planning input, and the pod's own report is the
check.

**The read-back.** The controller reads the address the scheduled pod actually
holds. When the pool names an attachment, it reads the attachment's entry in
Multus' `k8s.v1.cni.cncf.io/network-status`. When it does not, it reads
`status.podIP`/`status.podIPs` (the pod's primary address is never the
attachment's). A pod that came up on another address is drained (ADR 6) rather
than re-advertised: silently moving the relay would strand every allocation
bound to the old address. The drain is observable: a `RelayAddressChanged`
warning event names both addresses, and the relay leaves `turnURIs` in the same
pass.

**Two halves of one rule.** Admission checks the declared addresses and the
attachment against the cluster state. Node annotations change after admission,
so the reconciler re-checks exactly the same rules on every pass. An address
that is not individually routable is dropped from the plan and reported as the
`PodAddressUnusable` condition (with `Degraded`). The reason is the same one
for which ADR 12 reports a cross-pool overlap from the reconciler rather than
trusting the webhook.

**Capacity is addresses × ports**, exactly as in `ExternalIPPool`. Every relay
owns the whole relay port range on its own address, and `status.portsTotal`
keeps its meaning. The mode adds no capacity behind one address, and it never
can.

What the mode forbids:

* A Service, Ingress or cloud load balancer in the relay data path, as in every
  other mode.
* An address shared by two relays. The declaration is per node and each entry
  is one relay. Two nodes declaring the same address is a planner note and an
  unnecessary collision.
* Changing `attachmentRef` in place. A different attachment changes which
  address every relay holds, so it strands live allocations exactly as changing
  `mode` or `family` does. `mode`, `family` and the attachment are immutable;
  a new pool is the move.
* Addresses that cannot work at all: unspecified, loopback, link-local unicast
  and multicast. A peer could not reach them even with every firewall open. A
  private address (RFC 1918), a carrier-grade NAT address (RFC 6598) or an IPv6
  unique local address (RFC 4193) is not refused. Whether the peers route it
  is the administrator's judgement. A hub-and-spoke cluster whose pod CIDR is
  peered while the node subnet is not routes one. The external vantage point
  (ADR 7) is what proves it.

## Consequences

* Prerequisites the cluster administrator owns and the controller does not
  create: per-address ingress rules (NSG or security group), a routable pod
  network, and reserved or static IPAM. Without stable IPAM the pod comes up
  on another address and the relay drains in a loop. The events and the
  `PodAddressUnusable` condition are what makes that visible, and the fix is
  IPAM, not the controller.
* An IPAM that ignores the `ips` request (azure-ipam, SR-IOV with
  `host-local`) works only where its own assignment happens to be stable. The
  read-back then confirms it or drains the relay. An IPAM that honours the
  request (static IPAM, whereabouts) gets the declared address by construction.
* The declaration is node-wide, so two `PodIP` pools with relays on one node
  collide on the addresses offered there. The cross-pool check (ADR 12) reports
  it, because the identities carry the address.
* Kind as `make kind-up` configures it carries Multus (the thick plugin) and
  the reference CNI plugins the node image lacks (macvlan and the static IPAM
  plugin). So `make test-e2e` runs this mode's data path against a real pod.
  The node declares an address on the kind network, the pool names a macvlan
  attachment, and the relay pod holds the address on `net1`. The case checks
  that `XOR-RELAYED-ADDRESS`, the relay's status, `status.turnURIs` and the
  `<pool>-turn-uris` ConfigMap carry that address and not the node's
  `InternalIP`. It also allocates through `turnfleet-probe` and the probe
  package from the test host (`TestPodIPRelayOnAMultusAttachment`, issue #19).
  The suite also exercises the read-back and the drain against a real pod. A
  declared address the pod cannot hold produces `RelayAddressChanged`, a drain
  and no published URI. What kind cannot prove is a cloud's IPAM. The static
  plugin honours the `ips` request, which `azure-ipam` and SR-IOV with
  `host-local` do not. The host that probes also shares the nodes' bridge, so
  there is no NAT or firewall in the path. The vantage point (ADR 7) is still
  the check for that. macvlan also isolates a node from its own pod's address,
  so the case adds a macvlan shim on the relay's node. The shim keeps the
  controller's in-cluster probe working wherever the controller is scheduled
  (`test/fixtures/macvlan-shim.sh`, `docs/limitations.md`).
* Admission remains advisory for the node-declared half of the rule, and the
  reconciler is what enforces it. The vantage point (ADR 7) remains the only
  proof that the address is reachable from outside.

### Verified against the CNI's own documentation

* Multus' network selection element carries a per-pod IP request:
  `NetworkSelectionElement.IPRequest []string json:"ips,omitempty"` is copied
  into `RuntimeConfig.IPs`, the CNI `ips` capability
  (`k8snetworkplumbingwg/multus-cni`, `pkg/types/types.go`).
* The static IPAM plugin declares that capability and expects a prefixed
  address: "`ips`: Pass IP addresses for CNI interface … A list of custom IPs
  to attempt to allocate, with prefix (e.g. '10.10.0.1/24')" (`cni.dev`,
  plugins/ipam/static). This is why a declaration may carry a prefix and why
  the prefix is stripped from the relay identity.
* Where the read-back comes from: Multus publishes the addresses it attached in
  the pod's `k8s.v1.cni.cncf.io/network-status` annotation. The annotation is an
  array of `{"name": …, "interface": …, "ips": […], …}` entries, where the
  default network is one entry of its own (`"name": "cbr0", "default": true`).
  That is why the attachment's address is never read from `status.podIP`
  (`k8snetworkplumbingwg/multus-cni`, `docs/quickstart.md`).
* Whereabouts is built on the static IPAM plugin ("I utilized his static CNI
  IPAM plugin as a basis for this project", `k8snetworkplumbingwg/whereabouts`
  README). It allocates from a range tracked cluster-wide, which is the
  reserved-address form the mode relies on when the attachment carries no
  explicit address.
