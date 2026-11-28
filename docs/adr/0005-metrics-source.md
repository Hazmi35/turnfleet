# 5. Metrics source: scraped from coturn, with probe-derived failure codes

* Status: accepted
* Date: 2026-10-13

## Context

Capacity exhaustion has to become an observable signal. Two numbers matter:
how many allocations a relay currently holds, and how many relay ports it has.
The first one lives inside coturn. The controller cannot count allocations
itself without parsing the TURN protocol from the outside.

coturn could also be instrumented by the controller (a sidecar, a wrapper).
That would mean either patching coturn (rejected, ADR 2) or running a second
process that cannot see the relay's internal state.

## Decision

The renderer enables coturn's own Prometheus endpoint
(`--prometheus`, `--prometheus-port`, `--prometheus-path`, all present in the
pinned image's `turnserver --help`). The controller scrapes
`http://<relay pod IP>:9641/metrics` from inside the cluster.

* `turn_total_allocations{type="UDP|TCP|TLS"}` is a gauge of the current
  allocation count per socket type. It is registered as
  `prom_gauge_new("turn_total_allocations", "Represents current allocations
  number", ...)` in `src/apps/relay/prom_server.c` of the pinned tag, and the
  exposition carries no `coturn_` prefix. The controller sums the label values
  and reports them as `turnfleet_relay_allocations` and
  `turnfleet_relay_ports_in_use`. One allocation occupies exactly one relay
  port, for every relay transport. coturn allocates UDP and TCP relay ports
  from the same configured range (see ADR 8).
* `spec.relayPortRange` gives `turnfleet_relay_ports_total` (the slice a relay
  owns, not the configured range of the pool).
* coturn exposes no per-error-code allocation failure counters, so
  `turnfleet_allocation_failures_total{code}` is derived from the probe. Every
  probe performs a real `Allocate` and records the TURN error code it observes.
  The `508 Insufficient Capacity` code matters most, because it is the
  saturation signal. This is the same code path the e2e saturation test asserts
  on.
* Metric labels are limited to `namespace`, `pool` and `relay`. Client
  addresses and usernames are never labels: they are unbounded and private.

Scrape failures are not fatal. A relay whose metrics endpoint cannot be reached
keeps its last known counts, and its probe result decides readiness.
`CapacityPressure` is only raised from fresh samples, so a scrape outage cannot
fake capacity pressure.

## Consequences

* `portsInUse`/`portsTotal` in the status are real numbers from the data plane,
  so consumers can compute a ratio themselves (the API has no floats).
* `CapacityPressure` is triggered when `portsInUse / portsTotal` crosses the
  configured threshold, or when a probe observed a 508. A 508 is the only
  unambiguous proof that the relay is actually refusing allocations. Either
  signal is enough. A probe that was refused means the relay is full even if
  the gauge has not caught up. A gauge at the threshold means it is about to
  be.
* The probe's own allocation briefly occupies a port. The controller releases
  it (`Refresh` with lifetime 0) at the end of every probe. The threshold logic
  tolerates the transient by using coturn's steady-state gauge rather than a
  delta.
