package servingcert

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// rolloutDeployment is the gateway's own Deployment (--cluster-gateway-deployment), or nil. While it is set,
// an APIService in insecure TLS mode is switched to verified TLS only once this Deployment has finished its
// rollout. Before that, pods of the previous release may still be behind the Service, serving a throwaway
// self-signed certificate that no caBundle can include; switching earlier would fail every request routed to
// them. An APIService that already verifies TLS is not affected: the staged CA overlap keeps it working.
var rolloutDeployment atomic.Pointer[types.NamespacedName]

// SetRolloutDeployment sets the Deployment whose rollout gates the switch to verified TLS; nil switches at once.
func SetRolloutDeployment(d *types.NamespacedName) { rolloutDeployment.Store(d) }

// rolloutComplete reports whether the Deployment has finished its rollout: the controller observed the current
// generation, and every replica it wants is updated and available, with no pod of an older ReplicaSet left.
// A Deployment scaled to zero is complete: no pod serves anything. A read error is not complete.
// misconfigured is set when the read fails in a way that does not fix itself: the Deployment does not exist
// (a wrong --cluster-gateway-deployment) or the gateway may not get it (missing RBAC). Other read errors,
// such as a timeout, are treated like a rollout in progress.
func rolloutComplete(ctx context.Context, c client.Client, nn types.NamespacedName) (done bool, reason string, misconfigured error) {
	d := &appsv1.Deployment{}
	if err := c.Get(ctx, nn, d); err != nil {
		switch {
		case apierrors.IsNotFound(err):
			return false, fmt.Sprintf("Deployment %s does not exist: check --cluster-gateway-deployment", nn), err
		case apierrors.IsForbidden(err):
			return false, fmt.Sprintf("the gateway may not get Deployment %s: grant get on it to the gateway ServiceAccount", nn), err
		}
		return false, fmt.Sprintf("cannot read Deployment %s: %v", nn, err), nil
	}
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	s := d.Status
	switch {
	case s.ObservedGeneration < d.Generation:
		return false, fmt.Sprintf("Deployment %s: generation %d not observed yet (observed %d)", nn, d.Generation, s.ObservedGeneration), nil
	case s.UpdatedReplicas != want:
		return false, fmt.Sprintf("Deployment %s: %d of %d replicas updated", nn, s.UpdatedReplicas, want), nil
	case s.Replicas != want:
		return false, fmt.Sprintf("Deployment %s: %d replicas, %d wanted (pods of the previous release remain)", nn, s.Replicas, want), nil
	case s.AvailableReplicas != want:
		return false, fmt.Sprintf("Deployment %s: %d of %d replicas available", nn, s.AvailableReplicas, want), nil
	}
	return true, "", nil
}

// waitLog logs why the switch to verified TLS waits, once per distinct reason, so a rollout that never
// completes leaves one line per state instead of one per reconcile.
var waitLog struct {
	sync.Mutex
	last string
}

func logRolloutWait(apiServiceName, reason string, misconfigured error) {
	waitLog.Lock()
	defer waitLog.Unlock()
	if waitLog.last == reason {
		return
	}
	waitLog.last = reason
	if misconfigured != nil {
		// Not a rollout in progress: it stays like this until the flag or the RBAC is fixed.
		klog.ErrorS(misconfigured, "Cannot read the gateway Deployment: keeping the APIService in insecure TLS mode until it can be read",
			"apiService", apiServiceName, "reason", reason)
		return
	}
	klog.InfoS("Keeping the APIService in insecure TLS mode until the gateway rollout is complete",
		"apiService", apiServiceName, "reason", reason)
}

// readyToVerify reports whether an APIService in insecure TLS mode may be switched to verified TLS now.
func readyToVerify(ctx context.Context, c client.Client, apiServiceName string) bool {
	nn := rolloutDeployment.Load()
	if nn == nil {
		return true
	}
	done, reason, misconfigured := rolloutComplete(ctx, c, *nn)
	if !done {
		logRolloutWait(apiServiceName, reason, misconfigured)
		return false
	}
	return true
}
