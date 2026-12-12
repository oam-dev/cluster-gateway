# Cluster Gateway

## Overall

"Cluster Gateway" is a gateway apiserver for routing kubernetes api traffic
to multiple kubernetes clusters. Additionally, the gateway is completely 
pluggable for a running kubernetes cluster natively because it is developed
based on the native api extensibility named [apiserver-aggregation](https://kubernetes.io/docs/concepts/extend-kubernetes/api-extension/apiserver-aggregation/).
A new extended resource "cluster.core.oam.dev/ClusterGateway" will be 
registered into the hosting cluster after properly applying corresponding 
`APIService` objects, and a new subresource named "proxy" will be available 
for every existing "Cluster Gateway" resource which is inspired by the 
original kubernetes "service/proxy", "pod/proxy" subresource.

Overall our "Cluster Gateway" also has the following merits as a multi-cluster 
api-gateway solution:

- __Etcd Free__: Normally an aggregated apiserver must be deployed along 
  with a dedicated etcd cluster which is bringing extra costs for the admins. 
  While our "Cluster Gateway" can be running completely without etcd instances,
  because the extended "ClusterGateway" resource are virtual read-only 
  kubernetes resource which is converted from secret resources from a namespace
  in the hosting cluster.
  
- __Scalability__: Our "Cluster Gateway" can scale out to arbitrary instances
  to deal with the increasing loads 
  
![Arch](./docs/images/arch.png)


## Image

```shell
$ docker pull oamdev/cluster-gateway:v1.9.2 # or the release your KubeVela line uses (below)
```

Images are also published to `ghcr.io/oam-dev/cluster-gateway`, for `linux/amd64` and `linux/arm64`.

## Releases

| KubeVela | cluster-gateway branch | Release |
| --- | --- | --- |
| `master`, 1.12 | `release-1.10` | `v1.10.0-alpha.1` |
| 1.10, 1.11 | `release-1.9` | `v1.9.2` |

[RELEASE.md](RELEASE.md) describes the branches, backports, what each workflow publishes, and how to make a release.

## Documentation

- __Run locally__: https://github.com/oam-dev/cluster-gateway/blob/master/docs/local-run.md
- __Sample cluster-gateway converting secret__:
  - __ServiceAccountToken type secret__: https://github.com/oam-dev/cluster-gateway/blob/master/hack/samples/cluster-gateway-secret-serviceaccount-token.yaml
  - __X.509 certificate type secret__: https://github.com/oam-dev/cluster-gateway/blob/master/hack/samples/cluster-gateway-secret-x509.yaml

### Direct Connection Mode (VirtualCluster)

In the standard delegated mode, `cluster-gateway` acts as an aggregated APIServer (`APIService`). Client requests route through the host cluster's `kube-apiserver`, which proxies calls through `/apis/cluster.core.oam.dev/v1alpha1/clustergateways/<cluster-name>/proxy/...`. While this provides native RBAC alignment and cluster discovery via `kubectl`, routing all multi-cluster traffic through the root APIServer introduces delegation overhead and extra load on the hub control plane.

To achieve higher throughput and lower latency, `cluster-gateway` provides a **Direct Connection Mode** using the `VirtualCluster` resource and `VirtualClusterClient`:

1. **Reduced Latency**: Controllers and clients connect to `cluster-gateway`'s proxy endpoint directly rather than delegating through the Kubernetes APIServer, significantly reducing request roundtrip latency (e.g. from ~11ms to ~6ms) and decreasing the burden on the hub APIServer.
2. **Simplified Network Topology**: Direct mode does not require mutual two-way connectivity between the hub `kube-apiserver` and `cluster-gateway`. Only `cluster-gateway` needs to be able to reach the hub APIServer.
3. **Safe Metadata Exposure**: Unlike `ClusterGateway`, `VirtualCluster` exposes cluster metadata without returning sensitive raw credential secrets.
4. **Local Control Plane Access**: `VirtualCluster` can automatically treat the hub control plane itself as the `local` cluster (configured via `--virtual-cluster-with-control-plane`, enabled by default).

#### Using VirtualClusterClient in Go

Go clients and controllers can retrieve managed-cluster metadata using `VirtualClusterClient`:

```go
import (
	clusterClient "github.com/oam-dev/cluster-gateway/pkg/apis/cluster/v1alpha1"
)

// Create a VirtualClusterClient from an existing controller-runtime client
vcClient := clusterClient.NewVirtualClusterClient(k8sClient, secretNamespace, true)

// Retrieve cluster metadata
cluster, err := vcClient.Get(ctx, "cluster-1")
if err != nil {
	// handle error
}

// List all registered virtual clusters
clusterList, err := vcClient.List(ctx)
if err != nil {
	// handle error
}
```

In KubeVela, direct connection mode can be enabled with `--set multicluster.clusterGateway.direct=true` in `vela-core`.

### Performance

Compile the e2e benchmark suite by:

```shell
$ make e2e-benchmark-binary
```

The benchmark suite will be creating-updating-deleting configmaps in a flow
repeatly for 100 times. Here's a comparison of the performance we observed
in a local experiment:


|  Bandwidth  |  Direct          |  ClusterGateway  | ClusterGateway(over Konnectivity) |
|-------------|------------------|------------------|-----------------------------------|
|  Fastest    |  0.059s          |  0.190s          | 0.428s                            |
|  Slowest    |  0.910s          |  0.856s          | 1.356s                            |
|  Average    |  0.583s ± 0.104s |  0.581s ± 0.087s | 0.608s ± 0.135s                   |

### Open-Cluster-Management Integration

Cluster-gateway has native integration with [Open-Cluster-Management(OCM)](https://open-cluster-management.io/)
to provide the KubeVela admin a more coherent user experience in distributing
applications across multiple clusters:

#### Enabling OCM seamlessly in your KubeVela environment

The official vela addon named [ocm-cluster-manager](https://github.com/oam-dev/catalog/tree/master/addons/ocm-cluster-manager)
will help you easily bootstrap the OCM control plane (in the hosting cluster
where your KubeVela control plane lives). Note that the OCM environment 
installed from the addon above will not take any effect until we opt-in to
enable the functional integration between KubeVela and OCM as is elaborated 
below. It's just a minimal trial setup to try out OCM instantly, while in order
to enable the further integration with OCM, we will need to adjust the 
configuration of cluster-gateway to make it detect and aware of the local OCM
environment.

#### Aligning ClusterGateway to OCM's cluster registry

By opt-in to the flag `--ocm-integration=true`, the cluster-gateway will be
detecting and loading the OCM environment in the hosting cluster and connecting
each `ClusterGateway` custom resource from cluster-gateway to OCM's original
cluster model in OCM named `ManagedCluster`. The `ClusterGateway` is a
gateway "ingress" abstraction for the Kubernetes clusters managed by KubeVela,
so after integrating with OCM it's intuitive to regard the gateway resource
as a "satellite" child resource around `ManagedCluster`. Setting the flag will
make the cluster-gateway filter out those dangling `ClusterGateway` that doesn't
have a valid `ManagedCluster` bound with. In addition to that, we won't need to
explicitly set the master URL in the cluster secret because the cluster-gateway
will be merging the URL list from the corresponding `ManagedCluster`. 

Furthermore, by enabling the integration, we will also reflect/aggregate the 
healthiness of the corresponding clusters by partially merging the original
healthiness status from OCM's `ManagedCluster`. So we can save the troubles 
before attempting to talk to an unavailable cluster.

#### Delegating the upgrading/rotation of cluster-gateway to OCM

Installing the cluster-gateway via the [standalone chart](https://github.com/oam-dev/cluster-gateway/tree/master/charts/cluster-gateway)
or [KubeVela's chart](https://github.com/oam-dev/kubevela/tree/master/charts/vela-core)
provides us a one-time light-weighting setup of cluster-gateway, but sadly 
there are still some missing puzzles we should notice before we bring the 
cluster-gateway into sustainable production environment:

- The rotation of cluster-gateway's server TLS certificate.
- Automatic addition/removal of the `ClusterGateway` resource upon cluster 
  discovery.

In order to fill the blanks in cluster-gateway above, optionally we can delegate
the management of cluster-gateway to OCM by introducing a new component named [cluster-gateway-addon-manager](https://github.com/oam-dev/cluster-gateway/tree/master/cmd/addon-manager)
to the hosting cluster which is basically responsible for:

1. Sustainable installation as a typical "operator" dedicated for
   cluster-gateway.
2. Modelling cluster-gateway as an [OCM addon](https://open-cluster-management.io/concepts/addon/).

The addon-manager can be installed via simple helm commands, please refer to
the installation guide [here](https://open-cluster-management.io/scenarios/pushing-kube-api-requests/#installation).

### Identity Passing

When feature flag `ClientIdentityPenetration` is enabled, cluster-gateway will 
recognize the identity in the incoming requests and use the [impersonation mechanism](https://kubernetes.io/docs/reference/access-authn-authz/authentication/#user-impersonation)
to send requests to managed clusters with identity impersonated. By default,
the impersonated identity is consistent with the identity in the incoming requests.

To pass the identity of some callers only, leave the feature flag off and list their groups under
`spec.clientIdentityPenetration.groups` in the global proxy configuration (`--cluster-gateway-proxy-config`, below). A caller
in any listed group is impersonated. Every other caller keeps the current behaviour: it is impersonated only when it asks with
`impersonate=true`. The exchange rules still apply first, so a caller matched by a rule gets that rule's identity, and a matched
rule that fails refuses the request. See the [example](https://github.com/oam-dev/cluster-gateway/tree/master/examples/client-identity-penetration/config.yaml).

In the cases that the identity in different clusters are not aligned, the [ClientIdentityExchanger](https://github.com/oam-dev/cluster-gateway/issues/120)
feature would be helpful to make projections. You can use either the global configuration
or the cluster configuration for declaring the identity exchange rules, like the given 
[example](https://github.com/oam-dev/cluster-gateway/tree/master/examples/client-identity-exchanger/config.yaml).
For global configuration, you need to set up the `--cluster-gateway-proxy-config=<the configuration file path>`
to enable it. For cluster configuration, you can set the annotation `cluster.core.oam.dev/cluster-gateway-proxy-configuration`
value to enable the configuration for the requests to the attached cluster.

The global configuration is read once, at startup: the gateway logs the groups it impersonates, warns about keys it does not
know, and does not start with an empty group, a group with surrounding spaces, or an exchange rule that cannot produce an
identity (an unknown type, a static mapping without a target user, or a pattern that is not a valid regular expression).
An `ExternalIdentityExchanger` rule, which is not implemented, is accepted at startup and refuses the requests it matches. In
a cluster configuration, such a pattern matches no caller, and a static mapping without a target, or whose identity has no
user name, refuses the requests it matches. Impersonation headers sent by the caller are not forwarded, and a caller with no user name is refused when its
identity would be passed.