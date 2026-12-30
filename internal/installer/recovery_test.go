package install

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type fakePodClient struct {
	pods     []corev1.Pod
	listErr  error
	evictErr error

	node, selector string
	evicted        []string
}

func (f *fakePodClient) ListPodsOnNode(_ context.Context, node, selector string) ([]corev1.Pod, error) {
	f.node, f.selector = node, selector
	return f.pods, f.listErr
}

func (f *fakePodClient) EvictPod(_ context.Context, pod *corev1.Pod) error {
	f.evicted = append(f.evicted, pod.Name)
	return f.evictErr
}

var (
	testInstalledAt = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	terminated = func(code int32) corev1.ContainerState {
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code}}
	}
	waiting = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	running = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
)

// failedPod returns a pod that needs recovery, changed by the given functions.
func failedPod(changes ...func(*corev1.Pod)) corev1.Pod {
	isController := true
	started := metav1.NewTime(testInstalledAt.Add(-time.Minute))
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "app", Namespace: "default", UID: "uid-1",
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "app", Controller: &isController}},
		},
		Status: corev1.PodStatus{
			Phase:     corev1.PodPending,
			StartTime: &started,
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name: cni.ValidatorContainerName, State: waiting, LastTerminationState: terminated(1),
			}},
		},
	}
	for _, change := range changes {
		change(&pod)
	}
	return pod
}

func validator(state, last corev1.ContainerState) func(*corev1.Pod) {
	return func(p *corev1.Pod) {
		p.Status.InitContainerStatuses[0].State = state
		p.Status.InitContainerStatuses[0].LastTerminationState = last
	}
}

func startedAt(offset time.Duration) func(*corev1.Pod) {
	return func(p *corev1.Pod) {
		t := metav1.NewTime(testInstalledAt.Add(offset))
		p.Status.StartTime = &t
	}
}

func TestPodRecoverer_Sweep(t *testing.T) {
	tests := []struct {
		name     string
		pod      corev1.Pod
		evicted  bool
		reported bool
	}{
		{name: "validator waiting to restart after failing", pod: failedPod(), evicted: true},
		{name: "validator just failed", pod: failedPod(validator(terminated(1), corev1.ContainerState{})), evicted: true},
		{name: "started just after install, before the runtime saw the config", pod: failedPod(startedAt(5 * time.Second)), evicted: true},

		{name: "validator succeeded", pod: failedPod(validator(terminated(0), terminated(1)))},
		{name: "validator running again", pod: failedPod(validator(running, terminated(1)))},
		{name: "validator not started yet", pod: failedPod(validator(waiting, corev1.ContainerState{}))},
		{name: "another init container failed", pod: failedPod(func(p *corev1.Pod) { p.Status.InitContainerStatuses[0].Name = "other" })},
		{name: "no init container statuses", pod: failedPod(func(p *corev1.Pod) { p.Status.InitContainerStatuses = nil })},
		{name: "not started", pod: failedPod(func(p *corev1.Pod) { p.Status.StartTime = nil })},
		{name: "already being deleted", pod: failedPod(func(p *corev1.Pod) { now := metav1.Now(); p.DeletionTimestamp = &now })},
		{name: "finished pod of a Job", pod: failedPod(validator(terminated(1), corev1.ContainerState{}), func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed })},

		{name: "started after the plugin was installed", pod: failedPod(startedAt(time.Minute)), reported: true},
		{name: "no owner", pod: failedPod(func(p *corev1.Pod) { p.OwnerReferences = nil }), reported: true},
		{name: "owner is not a controller", pod: failedPod(func(p *corev1.Pod) { p.OwnerReferences[0].Controller = nil }), reported: true},
		{name: "static pod", pod: failedPod(func(p *corev1.Pod) { p.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "x"} }), reported: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakePodClient{pods: []corev1.Pod{tt.pod}}
			r := newPodRecoverer(client, "node-1", testInstalledAt)
			r.sweep(context.Background())

			assert.Equal(t, "node-1", client.node)
			assert.Equal(t, "gopher.cni/enabled=true", client.selector)
			assert.Equal(t, tt.evicted, len(client.evicted) == 1, "evicted: %v", client.evicted)
			assert.Equal(t, tt.reported, r.reported["uid-1"], "reported")
		})
	}
}

func TestPodRecoverer_ErrorsDoNotStopTheSweep(t *testing.T) {
	second := failedPod(func(p *corev1.Pod) { p.Name, p.UID = "app-2", "uid-2" })
	for name, err := range map[string]error{
		"api error": errors.New("boom"),
		"conflict":  apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, "app", errors.New("changed")),
		"not found": apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "app"),
	} {
		t.Run(name, func(t *testing.T) {
			client := &fakePodClient{pods: []corev1.Pod{failedPod(), second}, evictErr: err}
			newPodRecoverer(client, "node-1", testInstalledAt).sweep(context.Background())
			assert.Equal(t, []string{"app", "app-2"}, client.evicted)
		})
	}
}

func TestPodRecoverer_ForgetsReportedPodsOnceGone(t *testing.T) {
	client := &fakePodClient{pods: []corev1.Pod{failedPod(startedAt(time.Minute))}}
	r := newPodRecoverer(client, "node-1", testInstalledAt)
	r.sweep(context.Background())
	assert.Equal(t, map[types.UID]bool{"uid-1": true}, r.reported)

	// A failed list says nothing about which pods still exist.
	client.pods, client.listErr = nil, errors.New("boom")
	r.sweep(context.Background())
	assert.Len(t, r.reported, 1)

	client.listErr = nil
	r.sweep(context.Background())
	assert.Empty(t, r.reported)
}

func TestPodRecoverer_RunStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		newPodRecoverer(&fakePodClient{}, "node-1", time.Now()).run(ctx)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not stop")
	}
}
