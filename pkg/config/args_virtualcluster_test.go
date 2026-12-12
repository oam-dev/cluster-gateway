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

package config

import (
	"testing"

	"github.com/spf13/pflag"
)

func TestAddVirtualClusterFlags(t *testing.T) {
	orig := VirtualClusterWithControlPlane
	defer func() {
		VirtualClusterWithControlPlane = orig
	}()

	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	AddVirtualClusterFlags(fs)

	flag := fs.Lookup("virtual-cluster-with-control-plane")
	if flag == nil {
		t.Fatalf("expected flag --virtual-cluster-with-control-plane to be registered")
	}
	if !VirtualClusterWithControlPlane {
		t.Fatalf("expected VirtualClusterWithControlPlane default to be true")
	}

	if err := fs.Parse([]string{"--virtual-cluster-with-control-plane=false"}); err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	if VirtualClusterWithControlPlane {
		t.Fatalf("expected VirtualClusterWithControlPlane to be false after parsing flag")
	}
}
