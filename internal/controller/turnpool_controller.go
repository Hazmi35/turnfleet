// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Turnfleet Authors

// Package controller reconciles TURNPools into relays.
//
// The reconcile loop is level-based and idempotent. It observes the relay
// nodes, the pool's Secret and its existing relay pods. It computes the
// desired relay set with the planner, renders each relay's coturn
// configuration, and converges. Relays are identified by (address, port
// range), so a restart, a leader change or an unrelated reconcile never moves
// one. A relay is replaced in place (drain, then recreate) when its
// configuration changes.
package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/recorder"

	turnfleetv1alpha1 "github.com/Hazmi35/turnfleet/api/v1alpha1"
	"github.com/Hazmi35/turnfleet/internal/metrics"
	"github.com/Hazmi35/turnfleet/internal/probe"
	"github.com/Hazmi35/turnfleet/internal/relay"
)

// Constants that bound how a pool converges.
const (
	// secretRetryInterval is how often a pool without its auth Secret is
	// rechecked: the Secret is usually created a moment after the pool.
	secretRetryInterval = 10 * time.Second

	// drainPollInterval is how often an in-flight drain is re-evaluated. It is
	// short because the drain is what makes a rollout take as long as it does.
	drainPollInterval = time.Second

	// capacityPressurePercent is the share of a relay's ports that must be in
	// use for CapacityPressure to be raised. The condition then appears before
	// a probe observes a 508.
	capacityPressurePercent = 90

	// scrapeTimeout bounds reading one relay's metrics endpoint.
	scrapeTimeout = 2 * time.Second
)

// TURNPoolReconciler reconciles a TURNPool object.
type TURNPoolReconciler struct {
	client.Client

	// Scheme is the manager's scheme.
	Scheme *runtime.Scheme

	// Recorder publishes Kubernetes events.
	Recorder recorder.EventRecorder

	// Now is the clock. Injectable so tests can drive the drain timeout and the
	// probe interval without sleeping.
	Now func() time.Time

	// Prober runs the TURN Allocate check against a relay. The default is
	// probe.Allocate.
	Prober func(ctx context.Context, cfg *probe.Config) probe.Result

	// Scraper reads a relay's coturn metrics. The default scrapes over HTTP.
	Scraper func(ctx context.Context, url string) (metrics.CoturnSample, error)

	// ClusterCIDRs are peer CIDRs the pool's relays must always deny, from the
	// controller's flags: the cluster's service range when it is not RFC 1918.
	ClusterCIDRs []string

	// RelayHelperImage is the image of the init container that decides a
	// relay's bind address on its node (ADR 23). It is the controller's own
	// image, because the init container runs this binary's relay-init command,
	// so the two always agree. It is set by --relay-helper-image.
	RelayHelperImage string

	// ResolveRelayHelperImage finds that image when RelayHelperImage is empty:
	// the controller's own pod says what it runs. It is called when a relay
	// needs the image, and its first answer is kept. An error fails the pass,
	// which is retried, so a read that failed once does not last as long as the
	// process. When neither is set, a relay that needs the decision cannot be
	// planned.
	ResolveRelayHelperImage func(ctx context.Context) (string, error)

	// helperMu guards helperResolved, the answer ResolveRelayHelperImage gave.
	helperMu       sync.Mutex
	helperResolved string

	// probes is the last probe of every relay this controller probed. It is
	// the probe schedule and the source of the probe metrics. It is kept out
	// of the status so that a probe with an unchanged outcome writes nothing.
	probes probeMemory
}

// +kubebuilder:rbac:groups=turnfleet.hzmi.dev,resources=turnpools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=turnfleet.hzmi.dev,resources=turnpools/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=turnfleet.hzmi.dev,resources=turnpools/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile converges one TURNPool.
func (r *TURNPoolReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	pool := &turnfleetv1alpha1.TURNPool{}
	if err := r.Get(ctx, req.NamespacedName, pool); err != nil {
		if apierrors.IsNotFound(err) {
			r.probes.forget(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !pool.DeletionTimestamp.IsZero() {
		return r.reconcileDeletion(ctx, pool)
	}
	if !controllerutil.ContainsFinalizer(pool, FinalizerName) {
		// Add the guard and carry on. The rest of the reconcile does not
		// depend on the finalizer already being persisted. Returning here
		// would only delay the first relay by one pass.
		if err := r.addFinalizer(ctx, pool); err != nil {
			return ctrl.Result{}, err
		}
	}

	log.V(1).Info("reconciling pool",
		"pool", pool.Name, "namespace", pool.Namespace, "generation", pool.Generation)

	observed, err := r.observeNodes(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("listing relay nodes: %w", err)
	}
	pods, err := r.relayPods(ctx, pool)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("listing relay pods: %w", err)
	}

	// The published vantage result is read before anything is measured, and it
	// takes no part in what the relays are. An in-cluster probe cannot speak
	// for the vantage point, and the vantage point cannot speak for the
	// cluster. It is read this early so the secret-missing path below reports
	// it too.
	vantageResult, err := r.observeVantage(ctx, pool)
	if err != nil {
		return ctrl.Result{}, err
	}

	secret, err := r.sharedSecret(ctx, pool)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("reading the auth secret: %w", err)
	}
	if secret == "" {
		// Without the shared secret a relay would refuse every credential, so
		// the pool cannot converge: say so and retry.
		message := fmt.Sprintf("secret %s/%s has no non-empty key %q, or does not exist: relays cannot authenticate clients",
			pool.Namespace, pool.Spec.Auth.SecretRef.Name, pool.Spec.Auth.SecretRef.Key)
		r.Recorder.Eventf(pool, nil, corev1.EventTypeWarning, "AuthSecretMissing", "Validate", "%s", message)
		if err := r.writeStatus(ctx, pool, &statusInputs{
			secretMissing: message,
			vantage:       vantageResult,
			now:           r.now(),
		}); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: secretRetryInterval}, nil
	}

	// The serving certificate is part of what a relay runs, so its content is
	// hashed into the pod's config-hash like the configuration itself (ADR 4).
	tlsSecret, err := r.tlsSecretContentHash(ctx, pool)
	if err != nil {
		return ctrl.Result{}, err
	}

	// The declared PodIP addresses are re-checked on every pass, not only at
	// admission. A node annotation can change after a pool was admitted, and
	// this is where the change is enforced and reported.
	podAddressProblems := usablePodAddresses(pool, observed)

	plan := relay.ComputePlan(&relay.PlanInput{PoolName: pool.Name, Spec: pool.Spec, Nodes: observed.relays})
	relay.SortRelays(plan.Relays)

	states, err := r.renderRelays(ctx, pool, &plan, observed, secret, tlsSecret, pods)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.reconcileRelayConfig(ctx, pool, states); err != nil {
		return ctrl.Result{}, fmt.Errorf("reconciling the relay configuration: %w", err)
	}

	if err := r.recordDetectedBinds(ctx, pool, states); err != nil {
		return ctrl.Result{}, fmt.Errorf("recording the bind addresses of the relays: %w", err)
	}

	draining, err := r.reconcilePods(ctx, pool, states)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("reconciling relay pods: %w", err)
	}

	r.measureRelays(ctx, pool, states)

	// Relay identities are unique cluster-wide, so the pass that computes
	// them also compares them with the identities the other pools hold.
	conflicts, err := r.addressConflicts(ctx, pool, states)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.writeStatus(ctx, pool, &statusInputs{
		plan:               &plan,
		states:             states,
		truncated:          plan.Unplaced > 0,
		vantage:            vantageResult,
		now:                r.now(),
		conflicts:          conflicts,
		podAddressProblems: podAddressProblems,
	}); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.reconcileURIsConfigMap(ctx, pool, states); err != nil {
		return ctrl.Result{}, fmt.Errorf("reconciling the turn URIs: %w", err)
	}

	return ctrl.Result{RequeueAfter: r.requeueAfter(draining, pool)}, nil
}

// relayHelperImage is the image of the init container of the relays in the
// plan that decide their bind address on the node. It is "" when none does or
// the controller does not know it. It asks ResolveRelayHelperImage only when
// a relay needs the image, and keeps the first answer.
func (r *TURNPoolReconciler) relayHelperImage(ctx context.Context, plan *relay.Plan) (string, error) {
	if r.RelayHelperImage != "" {
		return r.RelayHelperImage, nil
	}
	if r.ResolveRelayHelperImage == nil || !slices.ContainsFunc(plan.Relays, func(planned relay.Relay) bool { return planned.DetectsBind() }) {
		return "", nil
	}

	r.helperMu.Lock()
	defer r.helperMu.Unlock()
	if r.helperResolved == "" {
		image, err := r.ResolveRelayHelperImage(ctx)
		if err != nil {
			return "", fmt.Errorf("finding the image of the relay init container: %w", err)
		}
		r.helperResolved = image
	}
	return r.helperResolved, nil
}

// requeueAfter picks the next reconcile: a second while a drain is in flight,
// otherwise one probe interval.
func (r *TURNPoolReconciler) requeueAfter(draining bool, pool *turnfleetv1alpha1.TURNPool) time.Duration {
	if draining {
		return drainPollInterval
	}
	return probeInterval(pool)
}

// probeInterval is how often relays are probed.
func probeInterval(pool *turnfleetv1alpha1.TURNPool) time.Duration {
	if pool.Spec.Probe == nil {
		return relay.DefaultProbeInterval
	}
	return relay.DurationOrDefault(pool.Spec.Probe.Interval, relay.DefaultProbeInterval)
}

// probeTimeout bounds a single probe.
func probeTimeout(pool *turnfleetv1alpha1.TURNPool) time.Duration {
	if pool.Spec.Probe == nil {
		return relay.DefaultProbeTimeout
	}
	return relay.DurationOrDefault(pool.Spec.Probe.Timeout, relay.DefaultProbeTimeout)
}

// drainTimeout bounds how long a draining relay keeps its allocations.
func drainTimeout(pool *turnfleetv1alpha1.TURNPool) time.Duration {
	return relay.DurationOrDefault(pool.Spec.DrainTimeout, relay.DefaultDrainTimeout)
}

// nodeObservation is the relay-relevant view of the cluster's nodes.
type nodeObservation struct {
	// relays are the relay nodes, with the addresses they would advertise.
	relays []relay.Node

	// podCIDRs are the pod networks of those nodes, which relays must never be
	// able to reach.
	podCIDRs []string
}

// observeNodes lists the nodes that may host relays.
func (r *TURNPoolReconciler) observeNodes(ctx context.Context) (*nodeObservation, error) {
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes, client.MatchingLabels{RelayNodeLabel: labelValueTrue}); err != nil {
		return nil, err
	}

	observed := &nodeObservation{relays: make([]relay.Node, 0, len(nodes.Items))}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		addresses, err := nodeAddresses(node)
		if err != nil {
			return nil, err
		}
		podAddresses, err := nodePodAddresses(node)
		if err != nil {
			return nil, err
		}
		observed.relays = append(observed.relays, relay.Node{
			Name:         node.Name,
			Addresses:    addresses,
			PodAddresses: podAddresses,
		})
		if node.Spec.PodCIDR != "" {
			observed.podCIDRs = append(observed.podCIDRs, node.Spec.PodCIDR)
		}
		for _, cidr := range node.Spec.PodCIDRs {
			if cidr != "" {
				observed.podCIDRs = append(observed.podCIDRs, cidr)
			}
		}
	}
	slices.SortFunc(observed.relays, func(a, b relay.Node) int { return strings.Compare(a.Name, b.Name) })
	return observed, nil
}

// nodeAddresses returns the addresses a relay on this node could advertise, one
// per address family, IPv4 first, with the address the relay binds for each.
//
// Both are collected per family. A dual-stack node has one of each. A
// DualStack pool plans a relay on each of them, because the two addresses are
// two relay addresses with two port spaces.
//
// A family with one address, or with an InternalIP and an ExternalIP that are
// equal, binds and advertises it. A family with both, and different, is the
// case the Node object cannot settle. A cloud's public node holds only its
// InternalIP, and the provider translates the ExternalIP (1:1 NAT). A
// bare-metal node, or a node on DigitalOcean, Linode, Vultr or Hetzner Cloud,
// holds the ExternalIP on an interface. The relay advertises the ExternalIP in
// both cases. What it binds depends on the node. Unless the node says
// otherwise, the relay pod decides when it starts (LocalBindAddress, ADR 23):
// the ExternalIP when the node holds it, the InternalIP otherwise.
//
// The turnfleet.hzmi.dev/relay-bind annotation skips that decision. InternalIP
// binds the InternalIP and ExternalIP binds the ExternalIP, in every family
// where the two differ.
//
// The turnfleet.hzmi.dev/relay-address annotation overrides the advertised
// address of the family it names, and never the bind address. One annotation
// therefore covers one family: the other keeps the node's own address.
func nodeAddresses(node *corev1.Node) ([]relay.NodeAddress, error) {
	bindMode := strings.TrimSpace(node.Annotations[RelayBindAnnotation])
	switch bindMode {
	case "", RelayBindInternalIP, RelayBindExternalIP:
	default:
		return nil, fmt.Errorf("node %s has an unusable %s annotation %q: it must be %s or %s",
			node.Name, RelayBindAnnotation, bindMode, RelayBindInternalIP, RelayBindExternalIP)
	}

	external := map[turnfleetv1alpha1.AddressingFamily]string{}
	internal := map[turnfleetv1alpha1.AddressingFamily]string{}
	for _, addr := range node.Status.Addresses {
		family := relay.AddressFamilyOf(addr.Address)
		if family == "" {
			// Names are not addresses: a relay cannot bind or advertise them.
			continue
		}
		switch addr.Type {
		case corev1.NodeExternalIP:
			if _, seen := external[family]; !seen {
				external[family] = addr.Address
			}
		case corev1.NodeInternalIP:
			if _, seen := internal[family]; !seen {
				internal[family] = addr.Address
			}
		case corev1.NodeHostName, corev1.NodeInternalDNS, corev1.NodeExternalDNS:
		}
	}

	out := make([]relay.NodeAddress, 0, 2)
	for _, family := range relay.AddressFamilies(turnfleetv1alpha1.AddressingFamilyDualStack) {
		address := relay.NodeAddress{Address: external[family], BindAddress: internal[family]}
		switch {
		case address.Address == "":
			address.Address = address.BindAddress
		case address.BindAddress == "" || address.BindAddress == address.Address:
			address.BindAddress = address.Address
		case bindMode == RelayBindExternalIP:
			address.BindAddress = address.Address
		case bindMode == "":
			address.LocalBindAddress = address.Address
		}
		if address.Address == "" {
			continue
		}
		out = append(out, address)
	}

	override := strings.TrimSpace(node.Annotations[RelayAddressAnnotation])
	if override == "" {
		return out, nil
	}
	family := relay.AddressFamilyOf(override)
	if family == "" {
		return nil, fmt.Errorf("node %s has an unusable %s annotation %q: it must be an IP address",
			node.Name, RelayAddressAnnotation, override)
	}
	for i := range out {
		if relay.AddressFamilyOf(out[i].Address) == family {
			out[i].Address = override
			return out, nil
		}
	}
	// Standing in for an address the node does not have would make the relay
	// bind something the node cannot route. This is a misconfiguration, not a
	// nicety to ignore.
	return nil, fmt.Errorf("node %s has %s=%s but no %s address to advertise on: the override must name a family the node has",
		node.Name, RelayAddressAnnotation, override, family)
}

// nodePodAddresses parses the addresses a node declares for PodIP relays. The
// declaration is a comma-separated list, each entry a bare address or an
// address with the prefix length a pod's attachment should request.
//
// A malformed declaration is an error rather than something to skip. It names
// an address a relay would bind, and silently dropping it would shrink the
// pool without saying so.
func nodePodAddresses(node *corev1.Node) ([]string, error) {
	raw := strings.TrimSpace(node.Annotations[relay.PodAddressesAnnotation])
	if raw == "" {
		return nil, nil
	}

	declared := make([]string, 0, strings.Count(raw, ",")+1)
	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if _, ok := relay.PodAddress(entry); !ok {
			return nil, fmt.Errorf("node %s has an unusable %s entry %q: it must be an IP address, optionally with a prefix length",
				node.Name, relay.PodAddressesAnnotation, entry)
		}
		declared = append(declared, entry)
	}
	return declared, nil
}

func (r *TURNPoolReconciler) addFinalizer(ctx context.Context, pool *turnfleetv1alpha1.TURNPool) error {
	original := pool.DeepCopy()
	controllerutil.AddFinalizer(pool, FinalizerName)
	if err := r.Patch(ctx, pool, client.MergeFrom(original)); err != nil {
		return fmt.Errorf("adding the drain finalizer: %w", err)
	}
	return nil
}

func (r *TURNPoolReconciler) relayPods(ctx context.Context, pool *turnfleetv1alpha1.TURNPool) ([]corev1.Pod, error) {
	pods := &corev1.PodList{}
	selector := labels.SelectorFromSet(SelectorLabels(pool))
	if err := r.List(ctx, pods, client.InNamespace(pool.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, err
	}
	return pods.Items, nil
}

// sharedSecret reads the shared HMAC secret the credential issuer also uses.
func (r *TURNPoolReconciler) sharedSecret(ctx context.Context, pool *turnfleetv1alpha1.TURNPool) (string, error) {
	ref := pool.Spec.Auth.SecretRef
	if ref == nil || ref.Name == "" || ref.Key == "" {
		return "", nil
	}
	secret := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Namespace: pool.Namespace, Name: ref.Name}, secret)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("reading secret %s/%s: %w", pool.Namespace, ref.Name, err)
	}
	return string(secret.Data[ref.Key]), nil
}

// tlsSecretContentHash is the content hash of the serving certificate the relay
// pods mount, or "" when the pool has no TLS listener.
//
// It is part of the relay configuration hash. Replacing the certificate
// therefore rolls the relays the way any other change does (ADR 4). coturn
// reads its certificate when it starts. Without this, a rotation would leave
// every running relay serving the old one until something else happened to
// restart it.
//
// The Secret hashed is the one the pod mounts. tlsSecretName picks the
// listener whose Secret becomes the volume. Hashing another would roll the
// fleet for a change coturn never reads.
func (r *TURNPoolReconciler) tlsSecretContentHash(ctx context.Context, pool *turnfleetv1alpha1.TURNPool) (string, error) {
	name := tlsSecretName(pool.Spec.Listeners)
	if name == "" {
		return "", nil
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: pool.Namespace, Name: name}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			// The pod cannot start without it either, and the volume mount
			// reports it: there is nothing to hash yet.
			return "", nil
		}
		return "", fmt.Errorf("reading the TLS secret %s/%s: %w", pool.Namespace, name, err)
	}
	return relay.ConfigHash(secretContent(secret)), nil
}

// secretContent renders a Secret's data as one deterministic string. coturn
// reads the files the keys name. A map's iteration order is not stable, so the
// keys are sorted. The hash has to change when the content changes and not
// when the order does.
func secretContent(secret *corev1.Secret) string {
	keys := make([]string, 0, len(secret.Data))
	for key := range secret.Data {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	var content strings.Builder
	for _, key := range keys {
		content.WriteString(key)
		content.WriteByte(0)
		content.Write(secret.Data[key])
		content.WriteByte(0)
	}
	return content.String()
}

func (r *TURNPoolReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// SetupWithManager sets up the controller with the Manager.
func (r *TURNPoolReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Now == nil {
		r.Now = time.Now
	}
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorder(ControllerName)
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&turnfleetv1alpha1.TURNPool{}).
		Owns(&corev1.Pod{}).
		Owns(&corev1.ConfigMap{}).
		// The rendered relay configuration is a Secret (ADR 20), so it is
		// watched the same way. A relay pod whose configuration object was
		// deleted gets it back on the next pass rather than at the next
		// resync.
		Owns(&corev1.Secret{}).
		// The vantage result is written by a runner the controller does not
		// own and does not schedule. It carries no owner reference and is
		// matched by its labels instead. A runner's write lands in the pool's
		// status on the next pass.
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.poolsForVantageResult)).
		// A relay node losing its label, or changing its address, changes the
		// plan, so nodes are watched as well.
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.poolsForNode),
			builder.WithPredicates(nodeChanged())).
		// Relay identities must be unique across pools. The pool that has to
		// react to another pool's identity is not the one that changed it. A
		// change in what a pool holds therefore wakes the pools sharing its
		// addresses.
		Watches(&turnfleetv1alpha1.TURNPool{}, handler.EnqueueRequestsFromMapFunc(r.poolsForHeldAddresses),
			builder.WithPredicates(heldIdentitiesChanged())).
		Named(ControllerName).
		Complete(r)
}

// listPools lists every TURNPool in the cluster. Relay identities are unique
// across the cluster, so a caller that needs the other pools' identities cannot
// scope the list to one namespace or label.
func (r *TURNPoolReconciler) listPools(ctx context.Context) ([]turnfleetv1alpha1.TURNPool, error) {
	pools := &turnfleetv1alpha1.TURNPoolList{}
	if err := r.List(ctx, pools); err != nil {
		return nil, err
	}
	return pools.Items, nil
}

// poolsForNode maps a relay node to the pools that could place a relay on it.
func (r *TURNPoolReconciler) poolsForNode(ctx context.Context, obj client.Object) []ctrl.Request {
	node, ok := obj.(*corev1.Node)
	if !ok {
		return nil
	}
	if _, isRelayNode := node.Labels[RelayNodeLabel]; !isRelayNode {
		return nil
	}
	pools, err := r.listPools(ctx)
	if err != nil {
		logf.FromContext(ctx).Error(err, "listing pools for a relay node change", "node", node.Name)
		return nil
	}
	requests := make([]ctrl.Request, 0, len(pools))
	for i := range pools {
		requests = append(requests, ctrl.Request{NamespacedName: types.NamespacedName{
			Namespace: pools[i].Namespace,
			Name:      pools[i].Name,
		}})
	}
	return requests
}

// nodeChanged triggers on the two node properties that move relays: the relay
// label and the addresses a relay could advertise on.
func nodeChanged() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		DeleteFunc: func(event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNode, oldOK := e.ObjectOld.(*corev1.Node)
			newNode, newOK := e.ObjectNew.(*corev1.Node)
			if !oldOK || !newOK {
				return true
			}
			return oldNode.Labels[RelayNodeLabel] != newNode.Labels[RelayNodeLabel] ||
				nodeAddressKey(oldNode) != nodeAddressKey(newNode)
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// nodeAddressKey is the addresses a relay on this node would use, in one
// comparable string. It includes the relay-address and relay-bind annotations,
// because they decide the advertised and the bound address.
//
// An address set that cannot be read is its own key rather than an empty one:
// two different misconfigurations are two different changes.
func nodeAddressKey(node *corev1.Node) string {
	addresses, err := nodeAddresses(node)
	if err != nil {
		return "error:" + err.Error()
	}
	parts := make([]string, 0, len(addresses))
	for _, address := range addresses {
		parts = append(parts, address.Address+"/"+address.BindAddress+"/"+address.LocalBindAddress)
	}
	return strings.Join(parts, ",")
}

// lastProbeFromStatus finds a relay's probe outcome and allocation count in
// the status the previous pass wrote. A pass that does not probe the relay
// then keeps reporting its outcome.
func lastProbeFromStatus(prev []turnfleetv1alpha1.RelayStatus, name string) (probeStatus turnfleetv1alpha1.ProbeStatus, allocations int32) {
	for i := range prev {
		if prev[i].Name != name {
			continue
		}
		if prev[i].Allocations != nil {
			allocations = *prev[i].Allocations
		}
		if prev[i].LastProbe != nil {
			probeStatus = *prev[i].LastProbe
		}
		return probeStatus, allocations
	}
	return probeStatus, allocations
}

// podReady reports whether the kubelet considers a relay pod ready.
func podReady(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// findPod returns the pod with the given name, or nil.
func findPod(pods []corev1.Pod, name string) *corev1.Pod {
	for i := range pods {
		if pods[i].Name == name {
			return &pods[i]
		}
	}
	return nil
}

// parseTime parses an RFC 3339 annotation, returning the zero time when it is
// missing or unreadable.
func parseTime(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}
	}
	return parsed
}

// statusInputs is what writeStatus needs beyond the relay states.
type statusInputs struct {
	plan      *relay.Plan
	states    []*relayState
	truncated bool

	// vantage is what the pool's published result says, read this pass.
	vantage vantageObservation

	// now is the clock the pass ran on, which is what makes a published result
	// stale rather than current.
	now time.Time

	// secretMissing is set when the pool's auth Secret is unusable, which makes
	// the whole pool Degraded regardless of what the relays are doing.
	secretMissing string

	// conflicts are the relay identities this pool holds that another pool
	// holds too, with overlapping ports.
	conflicts []addressConflict

	// podAddressProblems lists the PodIP addresses the pool's relay nodes
	// declare that cannot work at all (unspecified, loopback, link-local or
	// multicast). Each entry names the node and the reason. They are dropped
	// from the plan and reported. An edit behind admission's back is therefore
	// still enforced and visible.
	podAddressProblems []string
}
