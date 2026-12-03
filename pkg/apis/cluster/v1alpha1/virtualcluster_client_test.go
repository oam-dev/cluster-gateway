/*
Copyright 2023 The KubeVela Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	corev1 "k8s.io/api/core/v1"
	ocmclusterv1 "open-cluster-management.io/api/cluster/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestVirtualClusterClientWithControlPlane(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 scheme: %v", err)
	}
	if err := ocmclusterv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add ocmclusterv1 scheme: %v", err)
	}

	cli := fake.NewClientBuilder().WithScheme(scheme).Build()
	ctx := context.Background()

	withCP := NewVirtualClusterClient(cli, "vela-system", true)
	localCluster, err := withCP.Get(ctx, ClusterLocalName)
	if err != nil {
		t.Fatalf("expected Get(local) to succeed with withControlPlane=true, got: %v", err)
	}
	if localCluster.Name != ClusterLocalName {
		t.Fatalf("expected cluster name %q, got %q", ClusterLocalName, localCluster.Name)
	}
	listWithCP, err := withCP.List(ctx)
	if err != nil {
		t.Fatalf("expected List to succeed with withControlPlane=true, got: %v", err)
	}
	if len(listWithCP.Items) != 1 || listWithCP.Items[0].Name != ClusterLocalName {
		t.Fatalf("expected [local] in List with withControlPlane=true, got %+v", listWithCP.Items)
	}

	withoutCP := NewVirtualClusterClient(cli, "vela-system", false)
	if _, err := withoutCP.Get(ctx, ClusterLocalName); !apierrors.IsNotFound(err) {
		t.Fatalf("expected NotFound for Get(local) with withControlPlane=false, got: %v", err)
	}
	listWithoutCP, err := withoutCP.List(ctx)
	if err != nil {
		t.Fatalf("expected List to succeed with withControlPlane=false, got: %v", err)
	}
	if len(listWithoutCP.Items) != 0 {
		t.Fatalf("expected empty List with withControlPlane=false, got %+v", listWithoutCP.Items)
	}
}
