# Capacity model

This page explains what a relay can serve and why adding pods behind one
address does not help. It also says what to watch when a pool runs out. Read
it before scaling a pool.

## One allocation, one port

A TURN (Traversal Using Relays around Network Address Translation, NAT)
allocation hands the client a relayed transport address. That address is a
public `(IP, port)` pair on which the relay receives peer traffic. The relay
keeps a socket bound on that port for the lifetime of the allocation. WebRTC
clients typically request one allocation each for the session.

So the hard limit is ports, not processes and not bandwidth:

```
relay capacity (allocations) = ports in the relay's range
pool capacity (allocations)  = Σ over relays of that relay's range
                             = distinct relay addresses × ports per address
```

`spec.relayPortRange` is the pool's port space. A relay owning the whole range
serves `end - start + 1` concurrent allocations. coturn allocates the relay
port for both relay transports from that range. Its UDP and TCP port maps are
built from the same bounds. A TCP relay endpoint therefore counts against the
same capacity as a UDP one. This is verified against the pinned image.

The UDP port space is 65,536 ports in total. The node needs some of them for
the listener ports, ephemeral traffic and anything else bound on that address.
In practice operators use a few thousand to about 16,000 ports per address.
The API validates `1 <= start <= end <= 65535`, and the webhook rejects a range
that leaves a relay no ports.

## Why replicas behind one IP add nothing

Peer packets arrive at the relayed address from an arbitrary source address
and port. Nothing in the packet names the allocation. A layer in front would
have to route on the destination port. That is because `(relay address, relay
port)` belongs to one relay process, and only that process can answer. A
Service and a cloud layer 4 (L4) load balancer do not route that way. A
Service load balances per flow. A cloud L4 load balancer is per-port or
single-range. The peer's traffic reaches the wrong process. The relay
candidate then fails silently while every pod is healthy.

Kubernetes Services cannot express a port range at all. `ServicePort` has a
single `port`, and ranges exist only in NetworkPolicy. The relay range
therefore cannot travel through a Service. A forwarder that maps each
destination port to the relay that owns it can be built. Operators also run
per-pod port ranges behind static destination NAT (DNAT) outside Kubernetes.
Either way, a forwarding tier sits in the peer's path. ADR 3 excludes that
tier. ADR 19 records what such a layer would have to do to replace the node.
The findings are in `docs/adr/0003-service-port-ranges.md`.

The only correct scaling axis is therefore more relay addresses, each with
its own port range, delivered without a load balancer.

## Per addressing mode

| Mode | Relays per node | Address per relay | Ports per relay | Ports per node |
| --- | --- | --- | --- | --- |
| `HostNetwork` | 1 (required anti-affinity) | advertises the node's `ExternalIP` (or the `turnfleet.hzmi.dev/relay-address` annotation) and binds the `ExternalIP` when the node holds it, the `InternalIP` when it does not | the whole range | `end - start + 1` |
| `PartitionedIP` | `addressing.partitionedIP.relaysPerNode` | the node address, shared by all relays on that node, advertised and bound by the same rule as `HostNetwork` | `(end - start + 1) / relaysPerNode`, remainder to the first slices | still `end - start + 1`: splitting an IP does not create ports |
| `ExternalIPPool` | one per declared address on the node | the declared `address`, advertised, and bound unless the entry sets `bindAddress`: then the relay binds that local address of the node and advertises `address` (1:1 NAT) | the whole range | `addresses on the node × (end - start + 1)` |
| `PodIP` | one per declared address on the node | the address the pod holds on the default network or on a Multus attachment, declared per node in `turnfleet.hzmi.dev/relay-pod-addresses` | the whole range | `addresses on the node × (end - start + 1)` |

Every mode but `PodIP` binds an address that belongs to the node. An
`ExternalIPPool` entry whose public address the node does not hold sets
`bindAddress` to the one it does. `PodIP` gives the address to the pod itself.
That makes it usable on clusters whose nodes have no address a peer can route
to (Azure Kubernetes Service with Cilium, and Multus secondary networks). See
`docs/adr/0018-addressing-mode-podip.md`. Its per-address ingress rules,
routable pod network and stable IP address management (IPAM) are prerequisites
the operator owns. A private address is allowed: admission refuses only the
addresses that cannot work at all. Making it routable from the peers is
therefore the operator's responsibility, and the external vantage point is the
check.

Growing capacity:

* `HostNetwork`: add nodes with the relay-node label. Each new node is a new
  public address and a fresh port space.
* `ExternalIPPool`: declare an address on another node and add it to
  `addressing.externalIPPool.addresses`. Alternatively, declare a second
  address on a node that already runs a relay. Every relay owns its address,
  so a node with two declared addresses runs two relays. Attaching cloud
  secondary addresses to existing nodes is what this mode exists for. A cloud
  public address (an Elastic IP) is declared as `address`, with the node's
  private address that it maps to as `bindAddress`.
* `PodIP`: declare another address on a relay node in
  `turnfleet.hzmi.dev/relay-pod-addresses`. Each declared address is one relay
  with its own port space, exactly as in `ExternalIPPool`. The routes and
  ingress rules for the new address are the operator's to add.
* `PartitionedIP`: this mode does not add capacity on a node. It exists so
  several relays can share an address when the address is a scarce resource.
  It gives more processes, more concurrency and per-process failure
  isolation, but the sum of the slices is still one IP's port space. If you
  need more allocations, use `HostNetwork` or `ExternalIPPool`.

  Relays that share an address also need listener ports of their own. A
  listening socket binds once per address, so relay *n* on a node serves
  `spec.listeners[].port + n`. Its coturn metrics port is `9641 + n` for the
  same reason (see `docs/adr/0009-partitioned-listener-ports.md`). Those
  `relaysPerNode` consecutive listener ports must sit outside
  `spec.relayPortRange`. The webhook rejects a pool where they do not.

`status.portsTotal` sums the slices actually assigned. A pool whose
`PartitionedIP` split is misconfigured therefore shows the real number instead
of the declared range.

## Address families

`spec.addressing.family` picks the address family of a pool's relay addresses:
`IPv4` (the default), `IPv6`, or `DualStack`.

A family is part of an address, not a separate pool of ports. Two relay
addresses on one node are two port spaces; the same address never gains ports
from a family:

```
ports per node = distinct relay addresses on that node × ports per address
capacity       = Σ over relays of that relay's port range
```

So `DualStack` on a dual-stack node plans the mode's relay set once per family:

| Mode | `IPv4` | `IPv6` | `DualStack` on a dual-stack node |
| --- | --- | --- | --- |
| `HostNetwork` | one relay on the node's IPv4 address | one relay on its IPv6 address | two relays, one per family, each with the whole range |
| `PartitionedIP` | `relaysPerNode` slices of the IPv4 address | `relaysPerNode` slices of the IPv6 address | `relaysPerNode` slices of each address: the split is per address, and each split still sums to one port space |
| `ExternalIPPool` | one relay per declared IPv4 address | one relay per declared IPv6 address | one relay per declared address of either family |
| `PodIP` | one relay per IPv4 address declared on the node | one relay per IPv6 address declared on the node | one relay per declared address of either family |

`DualStack` therefore doubles a dual-stack node's port space, because it
doubles its relay addresses. It adds nothing to a node that has only one
family. Ports per address are the same in both families. An IPv6 address has
the same 65,536-port space as an IPv4 address. The node still needs some of
those ports for listeners, ephemeral traffic and everything else bound on it.

Relays of both families on one node need distinct metrics ports. The reason is
that coturn's prometheus exporter binds every address on the node, not the
relay's own address (`prometheus exporter server will listen on [::]:9641`).
They need distinct listener ports only when they share an address. That is why
a relay's `prometheus-port` is `9641 + its index on the node` while its
listener port is offset per address.

An IPv6 pool binds IPv6 addresses only. A client reaches a relay on the
address its own path uses. So an IPv6 relay has IPv6 peers and an IPv4 relay
has IPv4 peers. The default peer denylist follows the family for the same
reason (see ADR 13). Both the defaulting webhook and the controller's own
fallback for a pool that never passed admission (see `config/default`) pick it
from `family`. A peer range of the other family is rejected rather than kept
with no effect.

A node without an address in a planned family hosts no relay there. An IPv6 pool
on IPv4-only nodes places nothing. It reports the shortfall on the `Ready` and
`Degraded` conditions, whose messages carry the planner's notes, rather than
quietly falling back to IPv4.

A node address has two roles: the address a relay advertises and the address it
binds. A family with one address, or with an `InternalIP` and an `ExternalIP`
that are equal, binds and advertises it. A family with an `InternalIP` and a
different `ExternalIP` is the case the Node object cannot settle. The relay
advertises the `ExternalIP` in both situations below, and what it binds depends
on the node:

| The node | The relay binds | coturn is told |
| --- | --- | --- |
| holds the `ExternalIP` on an interface (bare metal, DigitalOcean, Linode, Vultr, Hetzner Cloud, k3s with `--node-external-ip` on a public interface) | the `ExternalIP` | nothing: bound and advertised address are one |
| holds only its `InternalIP`, and the provider translates the `ExternalIP` (1:1 NAT: Amazon EKS with public nodes and the other major clouds) | the `InternalIP` | `external-ip=<public>/<private>` |

The controller cannot see which one a node is, so the relay pod decides when it
starts (ADR 23). An init container checks whether the `ExternalIP` is assigned
to an interface of the node that is up. It then starts coturn with the
matching one of two configurations the controller rendered. It reports the
address it chose in its termination message. The controller records that
address in the pod annotation `turnfleet.hzmi.dev/relay-bind-address` and in a
`RelayBindDetected` event. Both configurations also make coturn listen on the
loopback address of the relay's family (`127.0.0.1` or `::1`). The pod's TCP
readiness probe is fixed when the pod is created, before the choice, and it
probes that address. Nothing is advertised or relayed through loopback.

The init container runs the controller's own image. The controller finds it
from its own pod when a relay first needs it, pinned to the digest the kubelet
reports. Outside a pod, `--relay-helper-image` names it. A relay that needs the
decision is refused with an error when the controller knows neither. Only
relays on a node with differing addresses and no `relay-bind` get the init
container. A node with one address, equal addresses, or `relay-bind` has no
init container. A relay on a node with one address, equal addresses or
`relay-bind=ExternalIP` plans exactly the relay it always did.

The node annotation `turnfleet.hzmi.dev/relay-bind` skips the decision. The
value `ExternalIP` binds and advertises the `ExternalIP`, and `InternalIP` binds
the `InternalIP` and advertises the `ExternalIP`. Any other value is reported as
a reconcile error. The annotation names a node, not a relay: it covers every
family of the node where the two addresses differ. Do not confuse it with
`turnfleet.hzmi.dev/relay-bind-address`, which is a pod annotation the
controller writes to record the address a relay binds.

The `turnfleet.hzmi.dev/relay-address` annotation overrides the advertised
address of the family it names. It never overrides the bind address: the node,
or `relay-bind`, still decides that. One annotation covers one family, and the
other family keeps the node's own address. The value has to be an IP address.
A value that is not one, or that names a family the node has no address in, is
reported as a reconcile error. The controller does not advertise an address no
peer can reach.

### Checking IPv6 against a real relay

The kind node image cannot give a relay node an IPv6 address, so the IPv6 path
is not covered by `make test-e2e`. It is checked against the pinned coturn image
instead, in a throwaway container that shares no network with the cluster:

```sh
# Render a v6 configuration, point it at IPv6 loopback, and let coturn parse it.
sed -e 's/^listening-ip=.*/listening-ip=::1/' -e 's/^relay-ip=.*/relay-ip=::1/' \
  -e '/^external-ip=/d' internal/relay/testdata/hostnetwork-v6.conf > /tmp/turnserver-v6.conf
docker run -d --name tf-v6 -v /tmp/turnserver-v6.conf:/etc/turnserver.conf:ro \
  coturn/coturn:4.18.0-r0 -c /etc/turnserver.conf

# Probe it with the real probe, from the same network namespace.
docker run --rm --network container:tf-v6 -v "$PWD/bin/turnfleet-probe:/turnfleet-probe:ro" \
  coturn/coturn:4.18.0-r0 /turnfleet-probe \
  --uri 'turn:[::1]:3478?transport=udp' --secret "$SECRET" \
  --expect-address ::1 --expect-port-range 49152-49199 --json
```

The container's `/proc/net/tcp6` shows the listeners, and coturn's own log lines
(`relay ::1 initialization`, `prometheus exporter server will listen on
[::]:9641`) show what it bound. The same probe with `--peer-echo '[::1]:0'`
proves the denylist is enforced: coturn answers `403` to the permission,
because `::1/128` is in the default IPv6 denylist.

## Rejected approaches

**One address spread over several nodes.** Cloud routing matches destination
prefixes only. A port-range front end is a load balancer, whatever its shape:

* GCP: a forwarding rule per range, 50 ports per protocol on a shared internal
  virtual IP.
* AWS: 50 listeners per Network Load Balancer, not adjustable.
* AWS Global Accelerator custom routing: no health checks or failover,
  immutable port map.

ADR 3 and ADR 4 therefore exclude that approach, and the peer-facing address
stays off the node. A floating address or an anycast prefix is one address per
slice, which is `ExternalIPPool` again. Per-flow equal-cost multi-path (ECMP)
routing hashes each flow, so a NAT rebind moves one peer's flow onto a node
that holds no allocation for it. See ADR 19. `PartitionedIP` remains the one
way to put several relays on one address, and it keeps them on one node.

## Running out

Exhaustion is visible in three places:

* `turnfleet_relay_ports_in_use` / `turnfleet_relay_ports_total` per relay, and
  `status.relays[].portsInUse` / `portsTotal`.
* `turnfleet_allocation_failures_total{code="508"}`: coturn answering
  `508 Insufficient Capacity` to a client `Allocate`. The probe performs a real
  allocation on every interval. This counter therefore moves as soon as a
  relay is full, even if no client is unlucky yet.
* The `CapacityPressure` condition, which becomes true when a relay crosses the
  configured ratio or a probe observed a 508.

Allocation counts come from coturn's own Prometheus endpoint. Its gauge is
`turn_total_allocations{type}`, summed over the socket types. coturn's
exposition carries no `coturn_` prefix. The source of these metrics, and the
reason the per-code counters are probe-derived, are in
`docs/adr/0005-metrics-source.md`.

Saturation is per relay, not per pool. When one relay is full, clients
handed a URI for it fail while every other relay still serves. That is why
`turnURIs` only lists relays that are ready and not draining. It is also why
the issuer must re-read it instead of caching a URI list.

## Probe vantage points

The controller probes each relay from inside the cluster every
`spec.probe.interval` (default 10s, timeout 3s). It performs a real TURN
`Allocate` with credentials derived from the shared secret. It asserts that
`XOR-RELAYED-ADDRESS` matches the relay's expected address and range. It
catches wrong address, wrong range, wrong secret, missing realm,
misconfigured listeners and capacity exhaustion.

An in-cluster probe can pass while external reachability fails. This is the
most confusing failure in a TURN deployment:

* **Hairpin NAT.** Traffic from a pod on the relay node to the node's own
  public address may never leave the host, or may be rewritten. The probe then
  succeeds without proving anything about the path a real client takes.
* **Firewalls and security groups.** The relay range and listener ports may be
  blocked on the node's public interface; nothing inside the cluster sees that.
* **NAT mapping that is not 1:1.** If `-X` maps a public address to a private
  one and the NAT does not preserve ports, a peer's response to
  `publicIP:port` is dropped. An in-cluster check that talks to the private
  address never notices.

The authoritative check is external. Run `turnfleet-probe` from outside the
cluster (a continuous integration job, a laptop, a synthetic monitoring agent)
against every URI in `<pool>-turn-uris`. Treat its exit code as the signal
users experience.

```sh
bin/turnfleet-probe --uri "turn:<relayAddress>:<listener-port>?transport=udp" \
  --secret-file ./turn-secret --expect-address <relayAddress> \
  --expect-port-range <start>-<end> --json
```

A runner can put that answer where the cluster operator can see it, instead of
leaving it in a terminal. `--uris-configmap` probes every URI the pool
publishes, and `--publish-configmap` writes the pass into the pool's
`<pool>-vantage` ConfigMap. The controller reads that object into the pool's
`ReachableFromVantage` condition, and a failing result also raises `Degraded`:

```sh
bin/turnfleet-probe --uris-configmap <pool>-turn-uris \
  --publish-configmap <pool>-vantage --pool <pool> \
  --namespace <pool-namespace> --secret-file ./turn-secret
```

`config/vantage/runner.yaml` is that command as a CronJob, with the role that
lets it write its result and nothing else. Running it in a pod proves the
delivery path, not the vantage point. A pod is on the cluster's network, so it
sees exactly what the controller sees. Publish from a machine outside, and per
pool, for the answer to be authoritative
(`docs/adr/0015-vantage-result-delivery.md`).

## Firewall and network prerequisites

On every relay node, allow:

* each listener port and protocol from `spec.listeners[]` (UDP and TCP 3478,
  TLS 5349 by default), inbound;
* the relay range `spec.relayPortRange` for UDP, inbound: this is the range
  peers send to;
* outbound to the peers' networks (the resolved relay addresses), subject to
  `spec.peerPolicy`.

The rules are per address: a `DualStack` node needs them on its IPv4 and its
IPv6 address. A client that reaches the node over IPv6 is only served by the
relay bound to the IPv6 address.

The controller deliberately does not create a Service or security-group rule
for the relay range: it cannot know how the node's address is exposed. When a
relay advertises a public address that differs from the address it binds, the
renderer emits `-X public/private`. That makes coturn advertise the public
one. A relay on a node behind 1:1 NAT gets that mapping without configuration
(see ADR 23), and the annotation `turnfleet.hzmi.dev/relay-address` replaces
the advertised address. An `ExternalIPPool` entry declares the pair itself.
`address` is what the relay advertises. `bindAddress` is the local address it
binds when the node does not hold `address` (an Elastic IP, a public address
behind 1:1 NAT). Without `bindAddress` the relay binds `address`, as before.
The node must hold `bindAddress`, and the cluster operator attaches both
addresses (see ADR 24). coturn maps one address to another within one family,
so an IPv6 relay renders an IPv6 pair. The webhook rejects a `bindAddress` of
the other family.

## Which environments can be served

The test is not whether an address is public. The test is whether each relay
address is individually addressable from the peers' network. An address no
peer can route to is a dead relay. A private address inside a network the peers
already route to is a working one. A node that advertises its `InternalIP` is
therefore correct when the peers share that private network, and broken when
they do not.

Two things decide the answer: who owns the relay address (the node or the pod),
and whether the peers can reach that address.

| Environment | Mode | Must be true first |
| --- | --- | --- |
| Nodes with public addresses, peers on the internet | `HostNetwork` | The listener ports and the relay range are open on each node address. |
| Nodes with private addresses, peers in the same private network | `HostNetwork` | The peers route to the node addresses. `InternalIP` is the right address here. |
| Nodes with several addresses attached | `ExternalIPPool` | The addresses exist on the nodes, with ingress rules per address. |
| Nodes whose public addresses are 1:1 NAT (Elastic IPs and their equivalents) | `ExternalIPPool` with `bindAddress` | Each public address is attached to its instance and maps to a private address the node holds, and the operator has set up that address on the node (ADR 24). The controller's pod reaches the public address from inside the cluster, because a relay is ready only when the controller's probe allocates on it. |
| Pod addresses from a prefix the peers can reach, such as Azure Kubernetes Service with Cilium | `PodIP` without an attachment | Ingress rules per address, and a route from each pod prefix to its node. |
| A Multus attachment on a network the peers can reach | `PodIP` with an attachment | A NetworkAttachmentDefinition whose IPAM gives each relay pod its declared address. |
| IPv6 or dual-stack peers | any mode, with `spec.addressing.family` | Each relay address is in the family the peer's path uses. |
| Nodes that come and go, such as an autoscaling node pool | any mode | Spare capacity. A relay that moves to another node gets another address, which makes it a new relay identity, so each move costs one drain. |
| Relay nodes shared with other workloads | `PodIP`; the other modes need the ports free on the node | The other modes bind the listener ports and the relay range in the node's own network. `PodIP` binds them in the pod's. |

Some environments cannot be served by any mode:

* **Inbound traffic arrives only through a load balancer, and the pod
  addresses are private.** A relay must own an address the peers can reach
  directly. A load balancer in front of the relay range sends a peer's
  packets to the wrong relay (ADR 3, ADR 4).
* **An overlay network without Multus, and node addresses the peers cannot
  route to.** Neither the node nor the pod has an address to give a relay.
* **One address shared by relays on several nodes.** Rejected by decision
  (ADR 19): only the node that holds an address can receive its packets.

A `PodIP` pool whose IPAM gives a pod a new address every time it is recreated
still works, but every recreation is a drain. That is rarely acceptable for
long allocations, so reserved or static IPAM is the practical requirement.

### What the controller checks and what the cluster operator owns

| Precondition | Checked by the controller | Owned by |
| --- | --- | --- |
| Each relay address is reachable from the peers' network | Only from outside, by a vantage runner placed there (ADR 7, ADR 15) | The cluster operator and the platform |
| No address translation between the peer and the relay, or a one-to-one mapping that keeps the port | No. The renderer can only declare the mapping with `-X` | The cluster operator |
| The listener ports and the whole relay range are permitted for each address | No | The cluster operator (security groups, network security groups, firewalls) |
| No Service or L4 load balancer in the data path | Yes: the controller renders none | The controller |
| The transports the peers use match the declared listeners | Only the spec side; a peer's own egress policy is out of reach | The cluster operator |
| Exactly one relay owns an address and port range | Yes: the planner keeps identities disjoint, and overlap between pools is reported (ADR 12) | The controller |
| The relay can bind its address | Yes: a relay that cannot bind never becomes ready | The controller |
| A relay's address stays the same across a restart or a reschedule | Yes for `PodIP`: the address is read back from the pod, and a mismatch drains the relay (ADR 6, ADR 18) | The cluster operator's IPAM, then the controller |
| Capacity is addresses × ports | Yes: `status.portsTotal` and the planner | The controller and the cluster operator's address supply |
