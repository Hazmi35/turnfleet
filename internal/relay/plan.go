// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Turnfleet Authors

package relay

import (
	"fmt"
	"math"
	"slices"
	"strings"

	turnfleetv1alpha1 "github.com/Hazmi35/turnfleet/api/v1alpha1"
)

// ComputePlan derives the desired relay set for a pool.
//
// It is deterministic: the same nodes and the same spec always produce the same
// relays, in the same order. A controller restart, a leader change or an
// unrelated reconcile therefore cannot move a relay. A relay moves only when
// its node or its address disappears.
//
// Two relays must never end up owning overlapping ports on the same relay
// address. That would let the second process bind a port the first one is
// already relaying on. The capacity of the pool would then silently be lower
// than the sum of its parts. Every candidate is therefore checked against the
// addresses already used before it is placed.
func ComputePlan(in *PlanInput) Plan {
	nodes := normalizeNodes(in.Nodes)

	replicas := max(in.Spec.Replicas, 0)

	// A pool whose port space is empty or inverted cannot host a relay. The
	// validation webhook rejects it, but the planner is also called with specs
	// that never passed admission (a fuzzer, a test, a future code path).
	// Placing a relay with an inverted range would render a coturn
	// configuration whose capacity is nonsense.
	declared := PortRange{Start: in.Spec.RelayPortRange.Start, End: in.Spec.RelayPortRange.End}
	if declared.Ports() <= 0 {
		return Plan{Unplaced: replicas, Notes: []string{fmt.Sprintf(
			"the pool's relay port range %d-%d holds no ports, so no relay can be placed",
			in.Spec.RelayPortRange.Start, in.Spec.RelayPortRange.End)}}
	}

	candidates := candidatesFor(&in.Spec, nodes)

	plan := Plan{Relays: make([]Relay, 0, min(int(replicas), len(candidates)))}
	plan.Notes = append(plan.Notes, unusableBindAddressNotes(&in.Spec)...)
	used := map[string][]PortRange{}
	for _, candidate := range candidates {
		if int64(len(plan.Relays)) >= int64(replicas) {
			break
		}
		if overlapsAny(used[candidate.address], candidate.portRange) {
			plan.Notes = append(plan.Notes, fmt.Sprintf(
				"relay address %s is already used by another relay with overlapping ports %s: "+
					"adding replicas does not add capacity behind one address",
				candidate.address, candidate.portRange))
			continue
		}
		used[candidate.address] = append(used[candidate.address], candidate.portRange)
		plan.Relays = append(plan.Relays, candidate.relay(in.PoolName))
	}

	for _, relay := range plan.Relays {
		plan.PortsTotal += relay.PortRange.Ports()
	}
	plan.Unplaced = replicas - unplacedFrom(int64(len(plan.Relays)))
	if plan.Unplaced > 0 {
		plan.Notes = append(plan.Notes, fmt.Sprintf(
			"%d of %d relays could not be placed: the %s mode with family %s makes %d relay addresses available",
			plan.Unplaced, replicas, in.Spec.Addressing.Mode, FamilyOrDefault(in.Spec.Addressing.Family), len(candidates)))
	}
	return plan
}

// FamilyOrDefault reads an unset family as the API default, so a note, a
// validation message or a log line never reports an empty family.
func FamilyOrDefault(family turnfleetv1alpha1.AddressingFamily) turnfleetv1alpha1.AddressingFamily {
	if family == "" {
		return turnfleetv1alpha1.AddressingFamilyIPv4
	}
	return family
}

// unplacedFrom converts a relay count (which the cluster bounds far below
// math.MaxInt32) to the int32 the API uses.
func unplacedFrom(count int64) int32 {
	//nolint:gosec // the value is clamped to math.MaxInt32 immediately above.
	return int32(min(count, int64(math.MaxInt32)))
}

// candidate is a possible relay before it is checked for port overlap.
type candidate struct {
	nodeName           string
	address            string
	bindAddress        string
	localBindAddress   string
	portRange          PortRange
	listenerPortOffset int32
	metricsPortOffset  int32
}

func (c *candidate) relay(poolName string) Relay {
	id := identity(c.address, c.portRange)
	return Relay{
		Name:               RelayName(poolName, id),
		Identity:           id,
		NodeName:           c.nodeName,
		Address:            c.address,
		BindAddress:        c.bindAddress,
		LocalBindAddress:   c.localBindAddress,
		PortRange:          c.portRange,
		ListenerPortOffset: c.listenerPortOffset,
		MetricsPortOffset:  c.metricsPortOffset,
	}
}

// candidatesFor lists every relay the addressing mode could place, in a stable
// order. Nodes are visited in name order, each node's address families in the
// pool's family order, and within an address the port slices in ascending
// order.
//
// Relays are therefore filled node by node. A scale-up appends relays to the
// last node in use, and a scale-down removes them from it, so existing relays
// keep their identity.
//
// One node may carry several relays for two reasons: a DualStack pool plans one
// relay per family, and PartitionedIP splits one address between several. Both
// need their metrics port offset per node, because coturn's metrics endpoint
// binds every address on the node.
func candidatesFor(spec *turnfleetv1alpha1.TURNPoolSpec, nodes []Node) []candidate {
	portRange := PortRange{Start: spec.RelayPortRange.Start, End: spec.RelayPortRange.End}
	families := AddressFamilies(spec.Addressing.Family)

	out := make([]candidate, 0, len(nodes)*len(families))
	for _, node := range nodes {
		onNode := int32(0)
		for _, family := range families {
			for _, c := range candidatesForFamily(spec, &node, family, portRange) {
				c.metricsPortOffset = onNode
				onNode++
				out = append(out, c)
			}
		}
	}
	return out
}

// candidatesForFamily lists the relays one addressing mode could place on one
// node's address of one family.
func candidatesForFamily(spec *turnfleetv1alpha1.TURNPoolSpec, node *Node, family turnfleetv1alpha1.AddressingFamily, portRange PortRange) []candidate {
	switch spec.Addressing.Mode {
	case turnfleetv1alpha1.AddressingModeHostNetwork:
		address, ok := node.addressOf(family)
		if !ok {
			return nil
		}
		return []candidate{{
			nodeName:         node.Name,
			address:          address.Address,
			bindAddress:      address.BindAddress,
			localBindAddress: address.LocalBindAddress,
			portRange:        portRange,
		}}

	case turnfleetv1alpha1.AddressingModeExternalIPPool:
		addresses := declaredAddresses(spec, node, family)
		out := make([]candidate, 0, len(addresses))
		for _, addr := range addresses {
			out = append(out, candidate{
				nodeName:    addr.NodeName,
				address:     addr.Address,
				bindAddress: EffectiveBindAddress(addr),
				portRange:   portRange,
			})
		}
		return out

	case turnfleetv1alpha1.AddressingModePartitionedIP:
		address, ok := node.addressOf(family)
		if !ok {
			return nil
		}
		perNode := spec.Addressing.PartitionedIP.RelaysPerNode
		portSlices := PartitionPortRange(portRange, perNode)
		out := make([]candidate, 0, len(portSlices))
		for slot, slice := range portSlices {
			out = append(out, candidate{
				nodeName:         node.Name,
				address:          address.Address,
				bindAddress:      address.BindAddress,
				localBindAddress: address.LocalBindAddress,
				portRange:        slice,
				// Every relay on this address needs its own listening
				// port: a listening socket can only be bound once per
				// address.
				listenerPortOffset: int32(slot),
			})
		}
		return out

	case turnfleetv1alpha1.AddressingModePodIP:
		// Every relay in this mode owns its own address. A node's declared
		// pod addresses are one relay each, and each relay owns the whole port
		// range. The administrator declares the address on the node, so it is
		// known before the pod exists and the relay identity stays stable.
		addresses := declaredPodAddresses(node, family)
		out := make([]candidate, 0, len(addresses))
		for _, addr := range addresses {
			out = append(out, candidate{
				nodeName:    node.Name,
				address:     addr,
				bindAddress: addr,
				portRange:   portRange,
			})
		}
		return out

	default:
		return nil
	}
}

// declaredPodAddresses returns the PodIP addresses one node declares for one
// family, sorted, deduplicated, and reduced to the bare address a relay binds.
// A declaration carrying a prefix is still that address: the prefix is only
// what the pod's attachment requests from its IPAM.
func declaredPodAddresses(node *Node, family turnfleetv1alpha1.AddressingFamily) []string {
	out := make([]string, 0, len(node.PodAddresses))
	seen := make(map[string]bool, len(node.PodAddresses))
	for _, declared := range node.PodAddresses {
		address, ok := PodAddress(declared)
		if !ok || seen[address] {
			continue
		}
		if AddressFamilyOf(address) != family {
			continue
		}
		seen[address] = true
		out = append(out, address)
	}
	slices.Sort(out)
	return out
}

// PartitionPortRange splits a pool's port space into relaysPerNode disjoint
// slices. The slices sum back to the original range, which is why several
// relays on one address add concurrency but not capacity. The remainder goes to
// the first slices. Every slice is therefore non-empty as long as the range is
// at least as wide as the number of relays.
func PartitionPortRange(portRange PortRange, relaysPerNode int32) []PortRange {
	ports := portRange.Ports()
	if ports <= 0 || relaysPerNode <= 0 {
		return nil
	}
	if relaysPerNode > ports {
		relaysPerNode = ports
	}

	base := ports / relaysPerNode
	remainder := ports % relaysPerNode

	parts := make([]PortRange, 0, relaysPerNode)
	start := portRange.Start
	for i := range relaysPerNode {
		size := base
		if i < remainder {
			size++
		}
		parts = append(parts, PortRange{Start: start, End: start + size - 1})
		start += size
	}
	return parts
}

// normalizeNodes returns the relay nodes sorted by name, dropping entries that
// cannot host a relay, so planning is a pure function of the node set.
func normalizeNodes(nodes []Node) []Node {
	out := make([]Node, 0, len(nodes))
	for _, node := range nodes {
		if node.Name == "" {
			continue
		}
		out = append(out, node)
	}
	slices.SortFunc(out, func(a, b Node) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// EffectiveBindAddress is the local address the relay on a declared address
// binds. It is its bindAddress when it declares one (the node holds a private
// address and the network translates address to it), otherwise the address
// itself. The ExternalIPPool entry is the one place the administrator states
// this pair, so the planner and the webhook read it through here.
func EffectiveBindAddress(entry turnfleetv1alpha1.ExternalAddress) string {
	if entry.BindAddress != "" {
		return entry.BindAddress
	}
	return entry.Address
}

// bindAddressProblem says why an entry's bindAddress cannot be bound, or
// returns "" when the entry has none or it is usable. It covers what the
// renderer refuses: a value that is not an IP address, or one of another family
// than address. It also covers the addresses no peer can reach a relay on.
//
// The validating webhook and the CRD's validation rules reject the same values
// at admission. A pool can still reach the planner without either. Examples are
// a cluster without the webhook and an object stored before the rules existed.
func bindAddressProblem(entry turnfleetv1alpha1.ExternalAddress) string {
	if entry.BindAddress == "" {
		return ""
	}
	if !IsPlainIP(entry.BindAddress) {
		return "is not an IP address"
	}
	bindFamily := AddressFamilyOf(entry.BindAddress)
	if routable, reason := IndividuallyRoutable(entry.BindAddress); !routable {
		return reason
	}
	if family := AddressFamilyOf(entry.Address); family != "" && family != bindFamily {
		return fmt.Sprintf("is an %s address, but address %s is %s", bindFamily, entry.Address, family)
	}
	return ""
}

// unusableBindAddressNotes names every entry the planner skips for its
// bindAddress, for the pool's Ready message. An entry that is skipped places no
// relay, and the others carry on, as for an address that is not an IP address.
func unusableBindAddressNotes(spec *turnfleetv1alpha1.TURNPoolSpec) []string {
	if spec.Addressing.Mode != turnfleetv1alpha1.AddressingModeExternalIPPool || spec.Addressing.ExternalIPPool == nil {
		return nil
	}
	var notes []string
	for _, entry := range spec.Addressing.ExternalIPPool.Addresses {
		if problem := bindAddressProblem(entry); problem != "" {
			notes = append(notes, fmt.Sprintf(
				"address %s on node %s is skipped: its bindAddress %q %s",
				entry.Address, entry.NodeName, entry.BindAddress, problem))
		}
	}
	return notes
}

// declaredAddresses returns the pool's declared addresses for one node in one
// address family, sorted by address. The family comes from the address itself.
// A declared address is whatever is attached to the node, so a duplicated
// family field could only disagree with it.
func declaredAddresses(spec *turnfleetv1alpha1.TURNPoolSpec, node *Node, family turnfleetv1alpha1.AddressingFamily) []turnfleetv1alpha1.ExternalAddress {
	if spec.Addressing.ExternalIPPool == nil {
		return nil
	}

	out := make([]turnfleetv1alpha1.ExternalAddress, 0, len(spec.Addressing.ExternalIPPool.Addresses))
	for _, addr := range spec.Addressing.ExternalIPPool.Addresses {
		if addr.NodeName != node.Name {
			continue
		}
		if AddressFamilyOf(addr.Address) != family {
			continue
		}
		if bindAddressProblem(addr) != "" {
			continue
		}
		out = append(out, addr)
	}
	slices.SortFunc(out, func(a, b turnfleetv1alpha1.ExternalAddress) int {
		if c := strings.Compare(a.NodeName, b.NodeName); c != 0 {
			return c
		}
		return strings.Compare(a.Address, b.Address)
	})
	return out
}

func overlapsAny(existing []PortRange, candidate PortRange) bool {
	for _, r := range existing {
		if r.Overlaps(candidate) {
			return true
		}
	}
	return false
}
