// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Turnfleet Authors

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	turnfleetv1alpha1 "github.com/Hazmi35/turnfleet/api/v1alpha1"
	"github.com/Hazmi35/turnfleet/internal/relay"
	"github.com/Hazmi35/turnfleet/internal/relayinit"
)

// relayHash is the value of the pod's config-hash annotation.
//
// It covers everything that decides what the relay process runs and where:
//
//   - the rendered coturn configuration, which already contains the
//     listeners, the port range, the realm, the secret and the peer policy;
//   - the object that configuration is read from;
//   - the content of the serving certificate the pod mounts. coturn reads it
//     when it starts, so a rotation has to roll the relay (ADR 4);
//   - the pod fields the configuration does not carry.
//
// Changing the image, the resources or the placement therefore rolls the relay
// as changing the config does.
func relayHash(pool *turnfleetv1alpha1.TURNPool, state *relayState, tlsSecretHash string) (string, error) {
	projection := struct {
		Config    string
		Image     string
		Resources *corev1.ResourceRequirements
		Placement *turnfleetv1alpha1.PlacementSpec
		NodeName  string
		// ConfigSource names the object the pod mounts the configuration from.
		// It is deliberately not omitempty. A relay that still mounts the
		// object an earlier controller wrote has to be replaced even when the
		// bytes it reads are identical. Moving the configuration therefore
		// rolls every fleet once, under drain (ADR 20).
		ConfigSource string
		// omitempty matters: a pool without a TLS listener hashes as it
		// did before this field existed. Upgrading the controller therefore
		// does not roll a fleet that never had a certificate to rotate.
		TLSSecret string `json:"TLSSecret,omitempty"`
		// Decision is the version of the logic the init container decides
		// with (relayinit.Version). It is not the helper's image. The image
		// changes with every controller release. A release must not roll
		// every relay on a two-address node. omitempty matters for the same
		// reason as above: a relay without an init container hashes as
		// it did before this field existed.
		Decision string `json:",omitempty"`
	}{
		Config:       state.hashedConfig(),
		Image:        pool.Spec.Dataplane.Image,
		Resources:    pool.Spec.Dataplane.Resources,
		Placement:    pool.Spec.Placement,
		NodeName:     state.relay.NodeName,
		ConfigSource: "Secret/" + RelayConfigSecretName(pool),
		TLSSecret:    tlsSecretHash,
		Decision:     decisionVersion(state),
	}
	encoded, err := json.Marshal(projection)
	if err != nil {
		return "", fmt.Errorf("hashing the relay projection: %w", err)
	}
	return relay.ConfigHash(string(encoded)), nil
}

// decisionVersion is what the hash holds of a relay's init container: the
// version of its decision logic, or nothing for a relay without one.
func decisionVersion(state *relayState) string {
	if state.candidates == nil {
		return ""
	}
	return relayinit.Version
}

// configFiles are the entries one relay contributes to the pool's configuration
// Secret: its configuration under its name, or both candidates under names
// derived from it.
func (s *relayState) configFiles() map[string]string {
	if s.candidates == nil {
		return map[string]string{s.relay.Name: s.config}
	}
	return map[string]string{
		candidateKey(s.relay.Name, localConfigFile):  s.candidates.Local,
		candidateKey(s.relay.Name, mappedConfigFile): s.candidates.Mapped,
	}
}

// hashedConfig is the text the relay's configuration hash covers: the
// configuration, or both candidates, because a change to either rolls the
// relay.
func (s *relayState) hashedConfig() string {
	if s.candidates == nil {
		return s.config
	}
	return "local:\n" + s.candidates.Local + "mapped:\n" + s.candidates.Mapped
}

// reconcileRelayConfig keeps one Secret holding every relay's rendered coturn
// configuration, keyed by relay name. Each pod projects its own key to the path
// coturn reads, so a pool is one object instead of one per relay. A relay that
// decides its bind address on its node has two keys, one per candidate.
//
// A Secret and not a ConfigMap because the rendered configuration embeds the
// shared HMAC secret. As a ConfigMap, it would let anything allowed to read
// ConfigMaps in the namespace issue credentials for the pool's relays (ADR 20).
func (r *TURNPoolReconciler) reconcileRelayConfig(ctx context.Context, pool *turnfleetv1alpha1.TURNPool, states []*relayState) error {
	data := make(map[string][]byte, len(states))
	for _, state := range states {
		if !state.planned {
			continue
		}
		for key, content := range state.configFiles() {
			data[key] = []byte(content)
		}
	}

	secret := &corev1.Secret{}
	secret.Name = RelayConfigSecretName(pool)
	secret.Namespace = pool.Namespace
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		if secret.Labels == nil {
			secret.Labels = map[string]string{}
		}
		maps.Copy(secret.Labels, Labels(pool))
		secret.Data = data
		return controllerutil.SetControllerReference(pool, secret, r.Scheme)
	})
	if err != nil {
		return fmt.Errorf("reconciling secret %s/%s: %w", pool.Namespace, RelayConfigSecretName(pool), err)
	}
	return r.deleteSupersededConfigMap(ctx, pool)
}

// deleteSupersededConfigMap removes the ConfigMap the releases before ADR 20
// kept the rendered configuration in. It holds the shared secret in the clear,
// so an upgrade has to take it away instead of leaving it next to the Secret.
// A relay pod that still mounts it keeps the file it read at startup. The same
// pass replaces that pod, which changes the configuration hash.
//
// A ConfigMap of that name the pool does not own is left alone. This can go
// once no upgrade path starts from a release that wrote it.
func (r *TURNPoolReconciler) deleteSupersededConfigMap(ctx context.Context, pool *turnfleetv1alpha1.TURNPool) error {
	name := RelayConfigSecretName(pool)
	configMap := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{Namespace: pool.Namespace, Name: name}, configMap)
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("reading the superseded ConfigMap %s/%s: %w", pool.Namespace, name, err)
	case !metav1.IsControlledBy(configMap, pool):
		return nil
	}

	if err := r.Delete(ctx, configMap); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting the superseded ConfigMap %s/%s: %w", pool.Namespace, name, err)
	}
	logf.FromContext(ctx).Info("deleted the relay configuration ConfigMap an earlier release wrote",
		"pool", pool.Name, "namespace", pool.Namespace, "configmap", name)
	return nil
}

// reconcilePods converges the relay pods: it drains what must go, deletes what
// has finished draining, and creates what should exist.
//
// A relay leaves service in three steps, and never two relays at a time. One
// pass records the drain on the pod, and that same pass's status and URI
// ConfigMap write takes the relay out of turnURIs. A later pass deletes the
// pod, once its allocations are gone. Until the pod is gone the relay holds the
// drain slot: the next relay is not marked before the previous one's
// replacement can be created.
//
// So a consumer is never handed a URI for a relay whose pod is being deleted.
// A pod is never deleted before its drain was recorded. A rollout or a
// scale-down removes one relay's capacity from service at a time. The point of
// draining is that a client's allocation keeps working, and removing several
// relays at once would give that up for speed.
//
// The returned bool reports whether a drain is in flight, so the caller can
// come back quickly instead of waiting a whole probe interval.
func (r *TURNPoolReconciler) reconcilePods(ctx context.Context, pool *turnfleetv1alpha1.TURNPool, states []*relayState) (bool, error) {
	drainInFlight := false

	// Record the drain of the next relay that has to go, if no relay is
	// already draining. A relay whose drain was recorded keeps the slot until
	// its pod is gone. That holds whether or not it still has to go for the
	// reason it was marked. What the slot protects is its replacement.
	for _, state := range states {
		if state.pod == nil {
			continue
		}
		if !drainRequired(state) && !state.draining {
			continue
		}
		if state.draining || drainInFlight {
			drainInFlight = true
			continue
		}
		if err := r.startDrain(ctx, pool, state); err != nil {
			return true, err
		}
		drainInFlight = true
	}

	// Delete the pods whose drain an earlier pass recorded and that have
	// finished draining. A pod that is already being deleted is left alone: its
	// drain is over and there is nothing to delete.
	for _, state := range states {
		if state.pod == nil || !state.drainRecorded || !drainRequired(state) {
			continue
		}
		if state.pod.DeletionTimestamp != nil {
			continue
		}
		if !r.drainComplete(ctx, pool, state) {
			drainInFlight = true
			continue
		}
		if err := r.Delete(ctx, state.pod); err != nil && !apierrors.IsNotFound(err) {
			return drainInFlight, fmt.Errorf("deleting drained relay %s: %w", state.relay.Name, err)
		}
		r.Recorder.Eventf(pool, nil, corev1.EventTypeNormal, "RelayDrained", "Delete",
			"relay %s drained (last known allocations %d) and its pod was deleted", state.relay.Name, state.allocations)
	}

	// Create the pods of the relays that should exist, which includes the
	// replacement of a relay whose pod the pass above deleted.
	for _, state := range states {
		if state.pod != nil || !state.planned {
			continue
		}
		if err := r.createPod(ctx, pool, state); err != nil {
			return drainInFlight, err
		}
	}

	return drainInFlight, nil
}

// detectedBind is the address the init container of a relay pod chose to bind,
// read from its termination message. It reports false until the init container
// has finished, and for an init container that failed: its message is then the
// reason, not an address.
func detectedBind(pod *corev1.Pod) (string, bool) {
	for i := range pod.Status.InitContainerStatuses {
		status := &pod.Status.InitContainerStatuses[i]
		if status.Name != relayInitContainerName || status.State.Terminated == nil || status.State.Terminated.ExitCode != 0 {
			continue
		}
		return relayinit.ParseBind(status.State.Terminated.Message)
	}
	return "", false
}

// sameAddress reports whether two strings name one IP address.
func sameAddress(a, b string) bool {
	left, err := netip.ParseAddr(a)
	if err != nil {
		return false
	}
	right, err := netip.ParseAddr(b)
	if err != nil {
		return false
	}
	return left.Unmap() == right.Unmap()
}

// recordDetectedBinds writes the bind address a relay's init container chose
// onto its pod, in the annotation every other relay's pod gets at creation. It
// also says which case the node was in. It does nothing for a pod that has not
// reported, and nothing twice. It ignores a report that is not one of the two
// addresses the relay was given.
func (r *TURNPoolReconciler) recordDetectedBinds(ctx context.Context, pool *turnfleetv1alpha1.TURNPool, states []*relayState) error {
	for _, state := range states {
		if state.pod == nil || !state.planned || !state.relay.DetectsBind() {
			continue
		}
		bind, ok := detectedBind(state.pod)
		if !ok || state.pod.Annotations[RelayBindAddressAnnotation] == bind {
			continue
		}
		if !sameAddress(bind, state.relay.LocalBindAddress) && !sameAddress(bind, state.relay.BindAddress) {
			// The init container can only have chosen one of the two addresses
			// it was given. Anything else is not its report, so it is not
			// recorded as the relay's bind address.
			r.Recorder.Eventf(pool, nil, corev1.EventTypeWarning, "RelayBindUnexpected", "Detect",
				"relay %s: the init container reported %q, which is neither %s nor %s, so it is ignored",
				state.relay.Name, bind, state.relay.LocalBindAddress, state.relay.BindAddress)
			continue
		}

		patch := client.MergeFrom(state.pod.DeepCopy())
		if state.pod.Annotations == nil {
			state.pod.Annotations = map[string]string{}
		}
		state.pod.Annotations[RelayBindAddressAnnotation] = bind
		if err := r.Patch(ctx, state.pod, patch); err != nil {
			return fmt.Errorf("recording the bind address of relay %s: %w", state.relay.Name, err)
		}

		if sameAddress(bind, state.relay.LocalBindAddress) {
			r.Recorder.Eventf(pool, nil, corev1.EventTypeNormal, "RelayBindDetected", "Detect",
				"relay %s binds %s: node %s holds it on an interface", state.relay.Name, bind, state.relay.NodeName)
		} else {
			r.Recorder.Eventf(pool, nil, corev1.EventTypeNormal, "RelayBindDetected", "Detect",
				"relay %s binds %s and advertises %s: node %s does not hold %s (1:1 NAT)",
				state.relay.Name, bind, state.relay.Address, state.relay.NodeName, state.relay.LocalBindAddress)
		}
	}
	return nil
}

// drainRequired reports whether a relay's pod has to go: it is no longer
// planned, or its configuration hash changed.
func drainRequired(state *relayState) bool {
	if !state.planned {
		return true
	}
	if state.addressChanged {
		// The pod holds another address than the relay was planned with, so it
		// serves an address no client was told about. It goes, and its
		// replacement starts from the planned address again (ADR 6).
		return true
	}
	return state.pod.Annotations[ConfigHashAnnotation] != state.hash
}

// startDrain marks a relay as draining. The relay disappears from turnURIs in
// this pass, because the status and the URI ConfigMap are written from this
// state. A later pass deletes the pod, once it has read the drain back from
// it. The relay therefore stops being handed out before its pod is touched.
func (r *TURNPoolReconciler) startDrain(ctx context.Context, pool *turnfleetv1alpha1.TURNPool, state *relayState) error {
	patch := client.MergeFrom(state.pod.DeepCopy())
	if state.pod.Annotations == nil {
		state.pod.Annotations = map[string]string{}
	}
	if state.pod.Labels == nil {
		state.pod.Labels = map[string]string{}
	}
	now := r.now().UTC()
	state.pod.Annotations[DrainStartedAtAnnotation] = now.Format(time.RFC3339)
	state.pod.Labels[DrainingLabel] = "true"

	if err := r.Patch(ctx, state.pod, patch); err != nil {
		return fmt.Errorf("marking relay %s draining: %w", state.relay.Name, err)
	}
	state.draining = true
	state.drainStarted = now
	r.Recorder.Eventf(pool, nil, corev1.EventTypeNormal, "RelayDraining", "Drain",
		"relay %s is draining: it is out of turnURIs and will be deleted once its allocations are gone", state.relay.Name)
	if state.addressChanged {
		// A relay that came up on another address is not the relay clients were
		// given, so it drains instead of advertising it. The event names both
		// addresses. Without it an administrator only sees a relay that drains
		// again and again. The cause is a declaration (or a CNI) that does not
		// deliver the declared address.
		r.Recorder.Eventf(pool, nil, corev1.EventTypeWarning, "RelayAddressChanged", "Drain",
			"relay %s holds address %s but was planned on %s: it is draining rather than advertising an address its clients were not given",
			state.relay.Name, state.observedAddress, state.relay.Address)
	}
	logf.FromContext(ctx).V(1).Info("started draining a relay",
		"relay", state.relay.Name, "pool", pool.Name, "namespace", pool.Namespace)
	return nil
}

// drainComplete reports whether a draining relay may be deleted: its
// allocations are gone, it is not running at all, or drainTimeout expired.
//
// The timeout is what keeps a dead node from blocking a rollout forever. When
// the node is gone its allocations are gone with it, but nothing can report
// that, so the wait is bounded.
func (r *TURNPoolReconciler) drainComplete(ctx context.Context, pool *turnfleetv1alpha1.TURNPool, state *relayState) bool {
	if state.pod.Status.PodIP == "" || state.pod.Status.Phase != corev1.PodRunning {
		// Nothing can be serving allocations on a pod that is not running.
		state.allocations = 0
		state.portsInUse = 0
		return true
	}

	state.allocations = r.scrapeAllocations(ctx, state)
	state.portsInUse = state.allocations
	if state.allocations == 0 {
		return true
	}

	if state.drainStarted.IsZero() {
		// The drain has not been recorded yet; startDrain does that first.
		return false
	}
	timeout := drainTimeout(pool)
	if r.now().Sub(state.drainStarted) < timeout {
		return false
	}

	r.Recorder.Eventf(pool, nil, corev1.EventTypeWarning, "DrainTimeout", "Drain",
		"relay %s still holds %d allocations after %s; deleting its pod anyway", state.relay.Name, state.allocations, timeout)
	logf.FromContext(ctx).Info("drain timeout expired",
		"relay", state.relay.Name, "pool", pool.Name, "allocations", state.allocations, "timeout", timeout.String())
	return true
}

// createPod creates the pod for a relay.
func (r *TURNPoolReconciler) createPod(ctx context.Context, pool *turnfleetv1alpha1.TURNPool, state *relayState) error {
	pod, err := desiredPod(pool, state)
	if err != nil {
		return fmt.Errorf("building relay pod %s: %w", state.relay.Name, err)
	}
	if err := controllerutil.SetControllerReference(pool, pod, r.Scheme); err != nil {
		return fmt.Errorf("setting the owner of relay pod %s: %w", pod.Name, err)
	}
	if err := r.Create(ctx, pod); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("creating relay pod %s: %w", pod.Name, err)
	}
	r.Recorder.Eventf(pool, nil, corev1.EventTypeNormal, "RelayCreated", "Create",
		"relay %s created on node %s for %s", state.relay.Name, state.relay.NodeName, state.relay.PortRange)
	return nil
}

// desiredPod builds the pod one relay runs in.
//
// The pod runs with hostNetwork on the node the planner chose. That makes peer
// traffic to (address, port) reach the process that owns the port. No Service
// and no load balancer sits between the peer and the relay. No flow hash or
// front-end decision picks the process that receives the packet.
func desiredPod(pool *turnfleetv1alpha1.TURNPool, state *relayState) (*corev1.Pod, error) {
	pod := &corev1.Pod{Spec: podSpec(pool, state)}
	pod.Name = state.relay.Name
	pod.Namespace = pool.Namespace
	pod.Labels = podLabels(pool)
	pod.Annotations = map[string]string{
		ConfigHashAnnotation:    state.hash,
		RelayIdentityAnnotation: state.relay.Identity,
	}
	// A relay that decides its bind address on the node does not know it yet.
	// The controller records it once the init container has reported it.
	if !state.relay.DetectsBind() {
		pod.Annotations[RelayBindAddressAnnotation] = state.relay.BindAddress
	}
	if attachment, ok := podIPAttachmentRef(pool); ok {
		annotation, err := podIPNetworksAnnotation(pool.Namespace, attachment, state.addressRequest)
		if err != nil {
			return nil, err
		}
		pod.Annotations[NetworksAnnotation] = annotation
	}
	return pod, nil
}

func podLabels(pool *turnfleetv1alpha1.TURNPool) map[string]string {
	podLabels := Labels(pool)
	if pool.Spec.Placement != nil {
		maps.Copy(podLabels, pool.Spec.Placement.NodeSelector)
	}
	return podLabels
}

func podSpec(pool *turnfleetv1alpha1.TURNPool, state *relayState) corev1.PodSpec {
	// A PodIP relay owns the address the pod holds, so the pod runs in its own
	// network namespace. Sharing the node's would mean sharing the node's
	// address, which is the mode it exists to avoid. Every other mode binds an
	// address that belongs to the node, so it needs the host's network.
	hostNetwork := pool.Spec.Addressing.Mode != turnfleetv1alpha1.AddressingModePodIP
	dnsPolicy := corev1.DNSClusterFirst
	if hostNetwork {
		dnsPolicy = corev1.DNSClusterFirstWithHostNet
	}

	spec := corev1.PodSpec{
		HostNetwork:                   hostNetwork,
		DNSPolicy:                     dnsPolicy,
		RestartPolicy:                 corev1.RestartPolicyAlways,
		NodeSelector:                  nodeSelector(pool),
		Tolerations:                   tolerations(pool),
		Affinity:                      affinity(pool, state),
		TerminationGracePeriodSeconds: new(int64(30)),
		SecurityContext: &corev1.PodSecurityContext{
			RunAsUser:      new(int64(relayUserID)),
			RunAsGroup:     new(int64(relayUserID)),
			RunAsNonRoot:   new(true),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		Containers: []corev1.Container{relayContainer(pool, state)},
		Volumes: []corev1.Volume{
			configVolume(pool, state),
			// The relay runs with a read-only root filesystem, so it gets a
			// scratch directory.
			emptyDirVolume(tmpVolumeName),
		},
	}

	if state.candidates != nil {
		// The init container reads both candidates and writes the one that
		// fits the node where coturn reads its configuration.
		spec.InitContainers = []corev1.Container{relayInitContainer(state)}
		spec.Volumes = append(spec.Volumes, corev1.Volume{
			Name: candidatesVolumeName,
			VolumeSource: corev1.VolumeSource{
				Secret: candidatesVolumeSource(RelayConfigSecretName(pool), state.relay.Name),
			},
		})
	}

	if tlsSecret := tlsSecretName(pool.Spec.Listeners); tlsSecret != "" {
		spec.Volumes = append(spec.Volumes, corev1.Volume{
			Name: tlsVolumeName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{SecretName: tlsSecret},
			},
		})
	}
	return spec
}

// emptyDirVolume is a scratch volume.
func emptyDirVolume(name string) corev1.Volume {
	return corev1.Volume{
		Name:         name,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	}
}

// configVolume is the volume the relay container reads its configuration from.
// It is the pool's configuration Secret, projected to one file. For a relay
// that decides its bind address on its node it is an emptyDir instead. The
// init container fills it with the chosen candidate, in memory, because the
// file embeds the shared secret and the node's disk should not.
func configVolume(pool *turnfleetv1alpha1.TURNPool, state *relayState) corev1.Volume {
	if state.candidates != nil {
		return corev1.Volume{
			Name: configVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory},
			},
		}
	}
	return corev1.Volume{
		Name: configVolumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: secretVolumeSource(RelayConfigSecretName(pool), state.relay.Name),
		},
	}
}

// secretVolumeSource projects one relay's key out of the pool's configuration
// Secret, at the path coturn reads.
func secretVolumeSource(secretName, relayName string) *corev1.SecretVolumeSource {
	source := &corev1.SecretVolumeSource{}
	source.SecretName = secretName
	source.Items = []corev1.KeyToPath{{Key: relayName, Path: configFileName}}
	return source
}

// candidatesVolumeSource projects both candidate configurations of a relay out
// of the pool's configuration Secret, for the init container.
func candidatesVolumeSource(secretName, relayName string) *corev1.SecretVolumeSource {
	source := &corev1.SecretVolumeSource{}
	source.SecretName = secretName
	source.Items = []corev1.KeyToPath{
		{Key: candidateKey(relayName, localConfigFile), Path: localConfigFile},
		{Key: candidateKey(relayName, mappedConfigFile), Path: mappedConfigFile},
	}
	return source
}

// candidateKey is the key of one candidate configuration in the pool's
// configuration Secret.
func candidateKey(relayName, file string) string {
	return relayName + "." + file
}

// relayInitContainer picks the relay's configuration on its node. It runs this
// controller's own binary, so the check and the controller always agree. It
// holds no privilege: listing the node's interfaces needs none.
//
// It reads the two candidate configurations and writes the one that fits the
// node to the in-memory volume coturn reads its configuration from. It reports
// the bind address it chose as its termination message, which the controller
// reads from the pod status.
func relayInitContainer(state *relayState) corev1.Container {
	return corev1.Container{
		Name:            relayInitContainerName,
		Image:           state.helperImage,
		ImagePullPolicy: helperImagePullPolicy,
		Args: []string{
			relayinit.Command,
			"--local-address=" + state.relay.LocalBindAddress,
			"--mapped-address=" + state.relay.BindAddress,
			"--local-config=" + candidatesMountPath + "/" + localConfigFile,
			"--mapped-config=" + candidatesMountPath + "/" + mappedConfigFile,
			"--out=" + activeMountPath + "/" + configFileName,
		},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: new(false),
			ReadOnlyRootFilesystem:   new(true),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10m"),
				corev1.ResourceMemory: resource.MustParse("16Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("64Mi"),
			},
		},
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		VolumeMounts: []corev1.VolumeMount{
			{Name: candidatesVolumeName, MountPath: candidatesMountPath, ReadOnly: true},
			{Name: configVolumeName, MountPath: activeMountPath},
		},
	}
}

func relayContainer(pool *turnfleetv1alpha1.TURNPool, state *relayState) corev1.Container {
	container := corev1.Container{
		Name:            relayContainerName,
		Image:           pool.Spec.Dataplane.Image,
		ImagePullPolicy: relayImagePullPolicy,
		// Setting the command bypasses the image's entrypoint shell script,
		// which evaluates its arguments before it execs the relay process.
		Command: []string{turnserverPath},
		Args:    []string{"-c", relay.ConfigPath},
		Ports:   containerPorts(pool, &state.relay),
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: new(false),
			ReadOnlyRootFilesystem:   new(true),
			// The pinned coturn image carries a file capability on
			// /usr/bin/turnserver (cap_net_bind_service). The kernel refuses
			// to exec such a binary when the container cannot be granted that
			// capability. With everything dropped, the relay dies with "exec
			// /usr/bin/turnserver: operation not permitted". Adding it back is
			// also the only addition the restricted Pod Security Standard
			// allows.
			Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{"ALL"},
				Add:  []corev1.Capability{"NET_BIND_SERVICE"},
			},
		},
		Resources: resources(pool.Spec.Dataplane.Resources),
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      configVolumeName,
				MountPath: relay.ConfigPath,
				SubPath:   configFileName,
				ReadOnly:  true,
			},
			{
				Name:      tmpVolumeName,
				MountPath: tmpMountPath,
			},
		},
	}

	if tlsSecretName(pool.Spec.Listeners) != "" {
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name:      tlsVolumeName,
			MountPath: tlsMountPath,
			ReadOnly:  true,
		})
	}

	// A tcp readiness probe only makes sense when the pool serves TCP. A pool
	// with only a UDP listener is checked by the controller's own TURN
	// Allocate probe instead. That probe tests what a client needs: an open UDP
	// port proves nothing.
	if port := tcpReadinessPort(pool.Spec.Listeners, state.relay.ListenerPortOffset); port != 0 {
		container.ReadinessProbe = &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{
				Port: intstr.FromInt32(port),
				// The listener binds the relay's own address. That is not
				// the pod IP when the pod is hostNetwork on a dual-stack node
				// or the relay advertises a NATed address. Probing the pod IP
				// would report a healthy relay as unready, forever. A relay that
				// decides its bind address on the node listens on loopback too.
				// It is probed there, because the probe is fixed before the
				// decision.
				Host: state.relay.ListenerProbeAddress(),
			}},
			InitialDelaySeconds: 2,
			PeriodSeconds:       5,
			TimeoutSeconds:      2,
			FailureThreshold:    3,
		}
	}

	return container
}

func containerPorts(pool *turnfleetv1alpha1.TURNPool, planned *relay.Relay) []corev1.ContainerPort {
	ports := make([]corev1.ContainerPort, 0, len(pool.Spec.Listeners)+1)
	for i := range pool.Spec.Listeners {
		listener := &pool.Spec.Listeners[i]
		ports = append(ports, corev1.ContainerPort{
			Name:          listener.Name,
			ContainerPort: planned.ListenerPort(listener),
			Protocol:      protocolFor(listener.Protocol),
		})
	}
	// Declaring the ports is not cosmetic for a hostNetwork pod. The scheduler
	// treats them as host ports, which is what stops two relays on one node
	// from being scheduled onto the same port. A PodIP relay pod has a network
	// namespace of its own, so there the ports are informational. Two relays
	// on one node bind the same listener port in different namespaces without
	// colliding. That is what lets one node host several PodIP relays.
	ports = append(ports, corev1.ContainerPort{
		Name:          "metrics",
		ContainerPort: planned.MetricsPort(),
		Protocol:      corev1.ProtocolTCP,
	})
	return ports
}

func protocolFor(protocol turnfleetv1alpha1.ListenerProtocol) corev1.Protocol {
	switch protocol {
	case turnfleetv1alpha1.ListenerProtocolUDP:
		return corev1.ProtocolUDP
	case turnfleetv1alpha1.ListenerProtocolTCP, turnfleetv1alpha1.ListenerProtocolTLS:
		return corev1.ProtocolTCP
	default:
		return corev1.ProtocolTCP
	}
}

// tcpReadinessPort is the port a TCP readiness probe can use, or 0 when the
// pool serves no TCP transport at all.
func tcpReadinessPort(listeners []turnfleetv1alpha1.ListenerSpec, portOffset int32) int32 {
	var tlsPort int32
	for _, listener := range listeners {
		switch listener.Protocol {
		case turnfleetv1alpha1.ListenerProtocolTCP:
			return listener.Port + portOffset
		case turnfleetv1alpha1.ListenerProtocolTLS:
			tlsPort = listener.Port + portOffset
		case turnfleetv1alpha1.ListenerProtocolUDP:
			// A UDP listener cannot answer a TCP readiness probe.
		default:
		}
	}
	return tlsPort
}

func tlsSecretName(listeners []turnfleetv1alpha1.ListenerSpec) string {
	for _, listener := range listeners {
		if listener.Protocol == turnfleetv1alpha1.ListenerProtocolTLS && listener.TLSSecretRef != nil {
			return listener.TLSSecretRef.Name
		}
	}
	return ""
}

// relayImagePullPolicy is IfNotPresent for every relay image. The validating
// webhook requires a digest, so the reference is immutable and a node that
// already has the image never needs to resolve it again. A cluster that
// preloads the image (kind, or an air-gapped registry mirror) therefore works
// without a pull.
const relayImagePullPolicy = corev1.PullIfNotPresent

// helperImagePullPolicy is IfNotPresent for the init container's image too,
// for a different reason: the webhook's digest rule does not cover it. The
// controller pins the image to the digest its own pod reports when the kubelet
// reports one. The reference is then immutable, and a cached copy is the right
// one. When the kubelet reports none that can be pulled, the image is the tag
// the controller runs. A node that already holds another image under a reused
// tag keeps it. The decision is versioned (relayinit.Version) so that a change
// to it rolls the relays whichever image a node has.
const helperImagePullPolicy = corev1.PullIfNotPresent

func resources(spec *corev1.ResourceRequirements) corev1.ResourceRequirements {
	if spec == nil {
		return corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("50m"),
				corev1.ResourceMemory: resource.MustParse("64Mi"),
			},
		}
	}
	return *spec
}

func nodeSelector(pool *turnfleetv1alpha1.TURNPool) map[string]string {
	selector := map[string]string{RelayNodeLabel: labelValueTrue}
	if pool.Spec.Placement != nil {
		maps.Copy(selector, pool.Spec.Placement.NodeSelector)
	}
	return selector
}

func tolerations(pool *turnfleetv1alpha1.TURNPool) []corev1.Toleration {
	if pool.Spec.Placement == nil {
		return nil
	}
	return pool.Spec.Placement.Tolerations
}

// affinity pins a relay to the node the planner chose. In HostNetwork mode it
// also makes anti-affinity required. Two relays then never end up on one node
// where one would have to give up its port range.
func affinity(pool *turnfleetv1alpha1.TURNPool, state *relayState) *corev1.Affinity {
	affinity := &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					MatchFields: []corev1.NodeSelectorRequirement{{
						Key:      "metadata.name",
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{state.relay.NodeName},
					}},
				}},
			},
		},
	}

	// Two relays may share a node only when they own different addresses.
	// PartitionedIP splits one address between several relays. A DualStack pool
	// gives each of a node's two addresses its own relay. PodIP and
	// ExternalIPPool give every relay an address of its own. Required
	// anti-affinity therefore applies only where one relay per node is the
	// rule: the HostNetwork mode on a single family. There the second relay
	// would have to give up the one address the node offers.
	switch {
	case pool.Spec.Addressing.Mode == turnfleetv1alpha1.AddressingModePartitionedIP,
		pool.Spec.Addressing.Mode == turnfleetv1alpha1.AddressingModeExternalIPPool,
		pool.Spec.Addressing.Mode == turnfleetv1alpha1.AddressingModePodIP,
		len(relay.AddressFamilies(pool.Spec.Addressing.Family)) > 1:
		return affinity
	}

	affinity.PodAntiAffinity = &corev1.PodAntiAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			LabelSelector: &metav1.LabelSelector{MatchLabels: SelectorLabels(pool)},
			TopologyKey:   "kubernetes.io/hostname",
		}},
	}
	return affinity
}
