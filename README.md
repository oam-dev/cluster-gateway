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

In the cases that the identity in different clusters are not aligned, the [ClientIdentityExchanger](https://github.com/oam-dev/cluster-gateway/issues/120)
feature would be helpful to make projections. You can use either the global configuration
or the cluster configuration for declaring the identity exchange rules, like the given 
[example](https://github.com/oam-dev/cluster-gateway/tree/master/examples/client-identity-exchanger/config.yaml).
For global configuration, you need to set up the `--cluster-gateway-proxy-config=<the configuration file path>`
to enable it. For cluster configuration, you can set the annotation `cluster.core.oam.dev/cluster-gateway-proxy-configuration`
value to enable the configuration for the requests to the attached cluster.

### Credential providers

A cluster Secret with the credential type `Provider` holds no endpoint, CA or
token. To proxy a request to such a cluster, the gateway gets the endpoint, the
CA and a short-lived credential from a credential provider (a separate pod it
calls over gRPC with TLS), caches them in memory, and proxies the request.
Nothing the provider returns is written to the cluster.

The Secret names the provider and carries its config as JSON (the gateway
puts it in canonical form before sending it):

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: spoke-b
  namespace: <secret namespace>
  labels:
    cluster.core.oam.dev/cluster-credential-type: Provider
    cluster.core.oam.dev/cluster-endpoint-type: Const
stringData:
  provider: aws
  provider-config: '{"clusterName":"spoke-b","externalId":"<external id>","region":"us-west-2","roleArn":"arn:aws:iam::222222222222:role/vela-spoke-b"}'
```

The fields of `provider-config` are the provider's own and are checked against
the schema the provider registers before any call. A provider without the
`describe` capability expects `endpoint` and `caData` (base64 PEM, as in a
kubeconfig) in its config. `ClusterProxy` is not supported as the endpoint type
of a `Provider` cluster: such a cluster still reads, but proxied requests to it
fail with `ConfigInvalid`.

The gateway finds a provider through its registration Secret
(`cluster-credential-provider-<name>`) in the secret namespace, looked up by the
label `cluster.core.oam.dev/cluster-credential-provider=<name>`. The gateway
already reads Secrets there. The provider name must be a DNS-1123 label (lower
case letters, digits and `-`, at most 63 characters); any other name fails with
`ConfigInvalid`.

Reads of a `ClusterGateway` (get, list, watch) show the credential type only,
and the endpoint once a proxied request has resolved it; they never call the
provider and never return a credential. The provider is called only on the
proxy path, after the request is authorized.

Endpoints a provider returns must be `https`, carry no user info, come with a
CA, and may not be `localhost` or a name under `.localhost`. They may not
resolve to a loopback, link-local, unspecified or multicast address, to
`0.0.0.0/8`, to the Alibaba Cloud metadata address `100.100.100.200`, or to
AWS's IPv6 service range `fd00:ec2::/32` (these checks also apply to the
IPv4-mapped and zoned forms). A host whose last label is all digits or `0x`
plus hex digits but is not a valid IP address (such as `127.1` or `0x7f.1`) is
refused. Private ranges are allowed. The check runs again at dial time against
every address the name resolves to. Requests to a `Provider` cluster never go
through an HTTP proxy set in the gateway's environment.

**Turning it on.** The feature gate `ClusterCredentialProviders` is off by
default. With the chart, set:

```yaml
featureGate:
  clusterCredentialProviders: true
```

This adds `ClusterCredentialProviders=true` to `--feature-gates`, next to any
other gate the chart sets, and renders a Role and RoleBinding in the release
namespace that let the gateway's ServiceAccount `create` `serviceaccounts/token`
for itself only (by resource name). The gateway uses those tokens to
authenticate to the provider.

**Errors.** A proxied request that cannot be resolved fails with an API
`Status`; the reason is at `details.causes[0].reason`.

| Cause | HTTP | Reason |
| --- | --- | --- |
| Gate off | 503 | `FeatureDisabled` |
| No registration, more than one, or an incomplete one | 503 | `ProviderNotRegistered` |
| No shared protocol version, the provider does not implement the call, or the credential is neither a token nor a complete certificate and key | 503 | `ProviderIncompatible` |
| Provider unreachable, timed out, rejected the gateway's token, the token request failed, the credential is already expired, the registrations cannot be listed, or the credential resolver is not initialized yet | 503, `Retry-After: 5` | `ProviderUnavailable` |
| Provider denied access | 403 | `AccessDenied` |
| Config fails the schema, provider rejected it, endpoint refused, no endpoint or CA, the `provider` key is missing or not a DNS-1123 label, or the endpoint type is `ClusterProxy` | 503 | `ConfigInvalid` |

While a provider is unavailable, a credential already cached is still served
until 30 seconds before its expiry, or, for a credential without an expiry, for
one hour after it was fetched. That also holds while the registrations cannot
be listed. A deleted or unusable registration, or the gate turned off, stops
serving at once.

Messages name the provider (except when the `provider` key is missing or
invalid) and carry the provider's own message, cut to 256 characters; an
endpoint quoted in an error is cut to 256 characters too. The gateway's own text
never holds a token, key or certificate; what the provider writes in its message
is up to the provider.

**Trust.** Whoever can write Secrets in the secret namespace can register a
provider, or replace a registration, and point it at any `host:port` with a CA
of their choosing. That endpoint then receives the gateway's token for that
provider's audience (valid for 10 minutes), the cluster name, the full
`provider-config` (for AWS, including `externalId`) and the user name of each
proxied request to the provider's clusters, and the endpoint and credential it
answers with are used for those requests. Grant that write access only to
those you would let edit every cluster Secret, which the same access already
allows; the provider's own allowlist is what limits the clusters it serves.

**Not covered yet:** a schedule for describing clusters, CA rotation with a
retained bundle (and the `CAMismatch` reason), and reporting cloud status on
the `ClusterGateway` object.
