package install

import (
	"context"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// recoveryInterval is how often the node is checked for pods to recover. A pod
	// can take a while to fail validation (its image must be pulled first), and pods
	// on a rebooted node report their old status at first, so one check isn't enough.
	recoveryInterval = 30 * time.Second

	// recoveryGracePeriod allows for the container runtime noticing the new CNI
	// config: pods started this soon after installation may still have missed it.
	recoveryGracePeriod = 10 * time.Second

	// recoveryTimeout bounds the API calls of a single check.
	recoveryTimeout = 20 * time.Second
)

// PodClient is the access to pods needed to recover them.
type PodClient interface {
	ListPodsOnNode(ctx context.Context, nodeName, labelSelector string) ([]corev1.Pod, error)
	EvictPod(ctx context.Context, pod *corev1.Pod) error
}

// podRecoverer evicts pods whose network was set up before the CNI plugin was
// installed. They have no WireGuard interface and can never get one, because the
// network is only set up when the pod's sandbox is created, so they have to be
// recreated by their controller.
type podRecoverer struct {
	client   PodClient
	nodeName string
	// cutoff separates pods that may have missed the plugin from those that can't
	// have. Only pods started before it are evicted. Replacements start after it, so
	// a pod that keeps failing for another reason is not evicted over and over.
	cutoff time.Time
	// reported holds the pods already logged as needing attention.
	reported map[types.UID]bool
}

func newPodRecoverer(client PodClient, nodeName string, installedAt time.Time) *podRecoverer {
	return &podRecoverer{
		client:   client,
		nodeName: nodeName,
		cutoff:   installedAt.Add(recoveryGracePeriod),
		reported: map[types.UID]bool{},
	}
}

// run checks for pods to recover until ctx is cancelled.
func (r *podRecoverer) run(ctx context.Context) {
	// Wait for the cutoff, so that every replacement starts after it.
	wait := time.Until(r.cutoff)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		r.sweep(ctx)
		wait = recoveryInterval
	}
}

// sweep evicts the pods on this node that need to be recreated. Errors are
// logged; the next sweep tries again.
func (r *podRecoverer) sweep(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, recoveryTimeout)
	defer cancel()

	pods, err := r.client.ListPodsOnNode(ctx, r.nodeName, cni.LabelEnabled+"=true")
	if err != nil {
		if ctx.Err() != context.Canceled {
			log.Error("failed to list pods to recover", "node", r.nodeName, "error", err)
		}
		return
	}

	present := make(map[types.UID]bool, len(pods))
	for i := range pods {
		pod := &pods[i]
		present[pod.UID] = true
		if pod.DeletionTimestamp != nil || pod.Status.StartTime == nil || !validationFailed(pod) {
			continue
		}

		switch {
		case !pod.Status.StartTime.Time.Before(r.cutoff):
			r.reportOnce(pod, "pod failed network validation although it started after the CNI plugin was installed; recreating it is unlikely to help")
		case metav1.GetControllerOf(pod) == nil || pod.Annotations[corev1.MirrorPodAnnotationKey] != "":
			r.reportOnce(pod, "pod started before the CNI plugin was installed and has no controller to recreate it; delete and recreate it manually")
		case pod.Status.Phase == corev1.PodFailed:
			// The pod has finished (restartPolicy Never). Replacing it is up to its
			// controller, and evicting it would only lose its logs.
		default:
			r.evict(ctx, pod)
		}
	}

	for uid := range r.reported {
		if !present[uid] {
			delete(r.reported, uid)
		}
	}
}

func (r *podRecoverer) evict(ctx context.Context, pod *corev1.Pod) {
	err := r.client.EvictPod(ctx, pod)
	switch {
	case err == nil:
		log.Info("evicted pod that started before the CNI plugin was installed, so that its controller recreates it",
			"namespace", pod.Namespace, "pod", pod.Name)
	case apierrors.IsNotFound(err), apierrors.IsConflict(err):
		// The pod is gone or has changed since it was listed. Look again next time.
		log.Debug("pod changed before it could be evicted", "namespace", pod.Namespace, "pod", pod.Name, "error", err)
	default:
		log.Error("failed to evict pod that started before the CNI plugin was installed",
			"namespace", pod.Namespace, "pod", pod.Name, "error", err)
	}
}

func (r *podRecoverer) reportOnce(pod *corev1.Pod, msg string) {
	if r.reported[pod.UID] {
		return
	}
	r.reported[pod.UID] = true
	log.Warn(msg, "namespace", pod.Namespace, "pod", pod.Name)
}

// validationFailed reports whether the pod's validator init container has failed
// and is not currently running.
func validationFailed(pod *corev1.Pod) bool {
	for _, status := range pod.Status.InitContainerStatuses {
		if status.Name != cni.ValidatorContainerName {
			continue
		}
		if t := status.State.Terminated; t != nil {
			return t.ExitCode != 0
		}
		// Waiting to be restarted after a failure (CrashLoopBackOff).
		last := status.LastTerminationState.Terminated
		return status.State.Waiting != nil && last != nil && last.ExitCode != 0
	}
	return false
}
