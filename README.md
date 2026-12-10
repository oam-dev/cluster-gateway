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

### Chart values

| Value | Default | Meaning |
|---|---|---|
| `secretNamespace` | `open-cluster-management-credentials` | the namespace the gateway reads cluster Secrets from |
| `createSecretNamespace` | `true` | create `secretNamespace`; set it to false when something else manages the namespace, as KubeVela does for `vela-system` |
| `spokeDialPolicy` | `""` | `--spoke-dial-policy` (`none`, `metadata` or `private`); empty leaves the flag out, so the gateway default `none` applies. See [Spoke dial policy](#spoke-dial-policy) |
| `commonLabels` | `{}` | labels added to every object the chart renders and to the Deployment's pod template; they are not added to any selector, and an `app` key is ignored on the Deployment and its pods, which keep `app: gateway` |

**Turning off `createSecretNamespace` on an existing release.** The defaults
match earlier versions of this chart, so an upgrade with the defaults, or with
`--reuse-values`, keeps the Namespace and its cluster Secrets. If you set
`createSecretNamespace: false` on a release that created the Namespace, Helm
sees that the Namespace is no longer part of the release and deletes it,
together with every cluster Secret in it. Before such an upgrade, add the
annotation `helm.sh/resource-policy: keep` to the Namespace so that Helm leaves
it in place.

### Serving certificate

With `--cluster-gateway-tls-secret` set, the gateway creates and renews its own
serving certificate and keeps the `caBundle` of its APIService in sync, so no
Job or other controller has to patch it. Without the flag the gateway behaves
as before (a self-signed certificate in memory, or `--tls-cert-file`).

- At startup, before it serves, the gateway reads the Secret. It reuses the
  certificate in it while that certificate is valid for at least 30 more days
  and covers the Service; otherwise it issues a new one (valid for a year)
  signed by the CA in the Secret, or by a new CA (valid for ten years) if that
  CA is missing or about to expire. If the Secret cannot be read or written, it
  retries for about 30 seconds and then exits.
- It then sets the APIService `caBundle` and `insecureSkipTLSVerify: false`. A
  failure here is logged and does not stop the gateway; if the APIService does
  not exist yet, the gateway sets it within about 2 seconds of its creation
  during the first resync period, and within a resync period after that.
- Last, it writes `tls.crt` and `tls.key` to the certificate directory and
  serves from there.
- Every resync period it repeats both steps. The served certificate is reloaded
  from the directory when it changes. An APIService annotated for cert-manager
  injection is left alone, and the gateway logs that once.
- When the CA is replaced, the old CA, and any other CA in the APIService's
  `caBundle`, stays in the `caBundle` for 24 hours, so a Secret whose CA was
  emptied or overwritten does not drop the CA the APIService trusts. A running
  replica writes a renewed certificate signed by the CA it already serves at
  once, but one from a new CA only once the APIService trusts that CA (or does
  not verify TLS); until then it keeps serving the one it has. If it cannot
  read the APIService, also when that is forbidden, it keeps that certificate
  until it is about to expire. A replica that starts during a CA change serves
  the Secret's certificate at once.
- Several replicas are safe: the Secret is written with optimistic concurrency,
  so one replica wins and the others adopt its certificate.

The Secret holds `ca`, `ca.key`, `tls.crt`, `tls.key` and, during a CA change,
`ca.previous` with the annotation `servingcert.oam.dev/previous-ca-until`. This
is the format KubeVela's vela-core uses for the same Secret, so a gateway given
the Secret vela-core wrote keeps its CA and changes nothing on upgrade.

| Flag | Default | Meaning |
|---|---|---|
| `--cluster-gateway-tls-secret` | (unset: mode off) | `[namespace/]name` of the Secret; a bare name uses `--secret-namespace` |
| `--cluster-gateway-service` | the APIService's `spec.service` | `[namespace/]name` of the Service the certificate is for |
| `--cluster-gateway-apiservice` | `v1alpha1.cluster.core.oam.dev` | the APIService whose `caBundle` is set |
| `--cluster-gateway-cert-dir` | `$TMPDIR/cluster-gateway-certs` | where `tls.crt` and `tls.key` are written |
| `--cluster-gateway-tls-resync-period` | `1m` | how often the certificate and the `caBundle` are checked |
| `--cluster-gateway-deployment` | (unset: switch at once) | `[namespace/]name` of the gateway's own Deployment; an APIService still in insecure TLS mode is switched to verified TLS only after this Deployment's rollout is complete. The chart sets it. |

The last five are refused unless `--cluster-gateway-tls-secret` is set, and
`--tls-cert-file` or `--tls-private-key-file` cannot be combined with it.

The gateway needs `get` and `update` on that one Secret and on that one
APIService. It does not need `create` on Secrets (which cannot be limited to a
name): whoever installs it creates the Secret empty, and the gateway fills it.
If the Secret is missing and the gateway may not create it, the gateway exits
with a message that says so.

The standalone chart turns this on by default:

| Value | Default | Meaning |
|---|---|---|
| `tls.autoGenerateCert` | `true` | turn the mode on |
| `tls.secretName` | `cluster-gateway-tls` | the Secret, in `secretNamespace` |

With the mode on, the chart passes the flags, mounts an `emptyDir` at
`/var/run/cluster-gateway/serving-cert` (so a read-only root file system
works), grants the Role `cluster-gateway-serving-cert` (`get`, `update` on the
Secret by name) and, in its ClusterRole, `get` and `update` on the APIService
`v1alpha1.cluster.core.oam.dev` (its name is fixed by the group and version the
gateway serves), and creates the empty Secret unless one already exists. The
Secret carries `helm.sh/resource-policy: keep`, so an upgrade leaves it, and the
CA, in place. `helm uninstall` skips the Secret. If `createSecretNamespace` is
true, it also deletes the `secretNamespace` Namespace and the Secret goes with
it: the next install starts with a new CA. The chart's
`cluster-gateway-secret-reader` Role grants `get`, `list`, `watch` and `update`
on Secrets in `secretNamespace`, for the cluster Secrets; no Role of the chart
lets the gateway create, patch or delete a Secret. The gateway container has a
readiness probe on `/readyz`, so a new pod is not Ready before its certificate
is in place. An upgrade with `--reuse-values` from values without a `tls` block
leaves the mode off.

**The first upgrade from a chart without this mode.** The pods of the previous
release serve an in-memory self-signed certificate that no `caBundle` can
include, so the APIService has to stay in insecure TLS mode until none of them
is left behind the Service. The chart looks up the live APIService: when it is
still `insecureSkipTLSVerify: true`, the upgrade renders it unchanged. The
gateway, started with `--cluster-gateway-deployment`, writes the `caBundle` and
switches to verified TLS in one update, and only once its own Deployment has
finished the rollout (the new generation observed, every replica updated and
available, no pod of the previous ReplicaSet left). Until then it logs
`Keeping the APIService in insecure TLS mode until the gateway rollout is
complete` with the reason, once per change. A rollout that never completes
keeps the old mode. If the Deployment does not exist (a wrong `--cluster-gateway-deployment`) or
the gateway may not `get` it (missing RBAC), the gateway logs the error
`Cannot read the gateway Deployment` once, with the Deployment and what to
fix, and keeps the old mode until it can read it. The switch happens within a minute of the rollout's end
(`--cluster-gateway-tls-resync-period`). The gateway needs `get` on its own
Deployment, which the chart grants by name. A fresh install, or an upgrade of
a release whose APIService already verifies TLS, switches at once, as before:
no old pod serves an untrusted certificate there.

A render without `lookup` (`helm template`, Argo CD) cannot see the live
APIService and renders `insecureSkipTLSVerify: false`, so the sync switches
to verified TLS before any new pod runs: every `cluster.core.oam.dev` request
fails until a new pod has set the `caBundle`, and requests that reach an old
pod fail until the rollout has removed them. To avoid that with Argo CD, keep
the field out of the sync for this upgrade, so the gateway can switch it after
its rollout:

```yaml
ignoreDifferences:
  - group: apiregistration.k8s.io
    kind: APIService
    name: v1alpha1.cluster.core.oam.dev
    jsonPointers: [/spec/insecureSkipTLSVerify]
syncPolicy:
  syncOptions: [RespectIgnoreDifferences=true]
```

Remove it once the APIService verifies TLS. Flux's helm-controller runs Helm,
so it sees the live APIService and needs nothing.

To switch from cert-manager to this mode, delete the cert-manager
`Certificate` and its Secret first: a cert-manager Secret has no `ca` key, so
the gateway would replace its content with a new CA, which cert-manager would
then overwrite.

Apart from that upgrade, the chart renders the APIService with
`insecureSkipTLSVerify: false` and never renders its `caBundle`: the gateway sets it at startup, and its background loop
retries if that fails. Because the field
is in no manifest, neither `helm upgrade` nor a GitOps sync changes it, and no
`ignoreDifferences` is needed for the APIService. On a fresh install the
APIService is unavailable for the few seconds before the gateway sets it.
Turning the mode off on an existing install renders `insecureSkipTLSVerify:
true` with `caBundle: null`, so the upgrade also removes the `caBundle` the
gateway set; the API server refuses the two together.

Flux's helm-controller runs Helm, so it behaves like `helm install`. Argo CD
renders the chart with `helm template`, where `lookup` finds nothing, so it
renders the empty Secret on every sync. Applying it leaves the gateway's `data`
alone; to keep the diff quiet, ignore it:

```yaml
ignoreDifferences:
  - kind: Secret
    name: cluster-gateway-tls
    namespace: open-cluster-management-credentials
    jsonPointers: [/data]
```

### Spoke dial policy

A cluster Secret names the address the gateway connects to. Whoever can write
cluster Secrets, or whoever controls the DNS of the endpoint's host name, can
otherwise point the gateway at the hub itself: its loopback, the cloud metadata
service, or other hosts in the hub's network. `--spoke-dial-policy` refuses
such connections. The gateway checks the IP address it is about to connect to,
after DNS resolution, each time it opens a connection, so a name that resolved
to an allowed address when the cluster was registered and resolves to a refused
one later (DNS rebinding) is still refused. It resolves a name once per
connection and connects only to the addresses it checked; when any address of a
name is refused, the connection is refused.

| Value | Refuses |
|---|---|
| `none` (default) | nothing, for clusters with a `Const` endpoint. Existing installs see no change. |
| `metadata` | loopback (`127.0.0.0/8`, `::1`), link-local (`169.254.0.0/16`, which holds `169.254.169.254`, and `fe80::/10`), unspecified, multicast, `0.0.0.0/8`, and the cloud metadata addresses `fd00:ec2::/32` (AWS IPv6) and `100.100.100.200` (Alibaba Cloud), also in IPv4-mapped form |
| `private` | everything `metadata` refuses, plus `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `100.64.0.0/10` (CGNAT) and `fc00::/7` (IPv6 unique local) |

The check covers every request the proxy subresource sends to a cluster with a
`Const` endpoint, whatever its credential type, including upgrade requests
(exec, attach, port-forward over SPDY or WebSocket). With a `proxy-url` in the
cluster Secret, or a proxy from `HTTPS_PROXY`, the gateway connects to the proxy,
so the proxy's address is checked; the proxy resolves the spoke's name itself,
and the gateway cannot check that address. `Provider` clusters always refuse
what `metadata` refuses, never use a proxy, and also refuse the private ranges
with `private`. Clusters with a `ClusterProxy` endpoint connect through the OCM
cluster proxy and are not checked.

A refused request fails with `403 Forbidden` and an API Status whose cause type
is `DialDenied`, for example:

```text
DialDenied: cluster spoke-a: the gateway refuses the address of this cluster under --spoke-dial-policy=private; the gateway log names it
```

The status leaves out the address, the host and the range, so a caller does not
learn how the hub resolves names. The gateway logs them in a `Refused a spoke
dial` line with `cluster`, `host`, `address`, `policy` and `range`.

Use `metadata` on every hub where spokes have public or in-VPC endpoints, and
`private` when every spoke, and every proxy in front of one, has a public
address.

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

Reads of a `ClusterGateway` (get and list; watch is not supported) show the credential type and,
when the gateway holds a description of the cluster, its endpoint, its CA bundle
(`spec.access.endpoint.const.caBundle`) and its cloud status (`status.cloud`).
Reads use what is in memory. They never call the provider and never return a
credential. The provider is called only on the proxy path, after the request is
authorized.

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
| The spoke's certificate failed verification and the CA bundle has changed since the request used it | 503, `Retry-After: 1` | `ProviderUnavailable` |
| The spoke's certificate failed verification and a fresh describe returned the same CA and endpoint, or a describe in the last minute succeeded | 503 | `CAMismatch` |
| Provider denied access | 403 | `AccessDenied` |
| Config fails the schema, provider rejected it, endpoint refused, no endpoint or CA, more than 16 CAs, the `provider` key is missing or not a DNS-1123 label, or the endpoint type is `ClusterProxy` | 503 | `ConfigInvalid` |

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

**Two schedules.** The gateway keeps two things per cluster in memory, and
refreshes each on its own schedule:

- The credential (token or certificate and key). It is renewed at the token
  refresh interval. Renewing it never calls `DescribeCluster`.
- The description: the endpoint, the CA bundle and the cloud status. On the
  first request to a cluster the gateway describes it, then fetches the
  credential. After that it describes the cluster again on the first request
  that comes once the describe interval has passed. That request does not wait:
  it is served with what is held, while one shared call per cluster runs. A
  cluster that gets no requests is not described. The gateway asks for an
  answer no older than half the describe interval (`max_age`).

A describe that fails, returns no CA, or returns an endpoint the checks above
refuse changes nothing in memory. It is tried again on a later request, after a
wait of 5 seconds that doubles up to 60 seconds. When a describe returns a new
endpoint, the gateway fetches a credential for it and switches the endpoint and
the credential together. If that fetch fails, the old endpoint stays.

**CA bundle.** A CA comes only from `DescribeCluster`, never from the spoke's
TLS handshake. The gateway trusts every CA in the bundle it holds: the CAs the
provider returned last, plus the CAs it returned before and has stopped
returning. Those older CAs stay for the CA retention, counted from the moment
the newest CA was first seen. They are removed at the next describe after that.
With a CA retention of 0 the bundle is exactly what the provider returned last.
The bundle holds at most 16 CAs: those the provider returned last, then the
newest older ones. A describe that returns more than 16 CAs counts as failed.
The same limit applies to the `caData` of a provider without the describe
capability: a cluster whose `caData` holds more than 16 CAs fails with
`ConfigInvalid` on first use.
After a restart the bundle holds only what the provider returns then. So when
the cloud rotates the spoke's CA and the provider returns both CAs for a while,
requests keep working through the switch.

**A rejected certificate.** When the spoke's certificate fails verification on
a proxied request (normal or upgrade), the gateway does not retry the request,
because its body may not be replayable. It answers:

- `ProviderUnavailable` with `Retry-After: 1` when the bundle held now differs
  from the one the request used. No provider call is made.
- Otherwise it describes the cluster with `max_age` 0, at most once a minute
  per cluster:
  - The CA bundle or the endpoint changed: `ProviderUnavailable` with
    `Retry-After: 1`. The next request uses the new bundle.
  - Nothing changed, or the cluster was already described this way in the last
    minute and that describe succeeded: `CAMismatch`, with no retry hint. The
    message names the cluster and the endpoint. This points to a
    misconfiguration or to something intercepting the connection, not to a
    rotation.
  - The describe failed: `ProviderUnavailable` with `Retry-After: 5`. The same
    answer is given for the rest of that minute.

**Settings.** Three settings control the schedules. A flag sets the default for
the hub. An annotation on the cluster Secret overrides it for one cluster. The
values are Go durations, such as `90s`, `10m` or `24h`.

| Setting | Flag | Annotation on the cluster Secret | Built-in default | Limits |
| --- | --- | --- | --- | --- |
| Token refresh interval | `--token-refresh-interval` | `cluster.core.oam.dev/token-refresh-interval` | 80% of the credential's life | Can only renew sooner. A value above 80% of the life falls back to 80%, with one log line. At least `1m`: the flag refuses less, and a smaller annotation is raised to `1m`, with one log line. |
| Describe interval | `--describe-interval` | `cluster.core.oam.dev/describe-interval` | `5m` | At least `1m`: the flag refuses less, and a smaller annotation is raised to `1m`, with one log line. |
| CA retention | `--ca-retention` | `cluster.core.oam.dev/ca-retention` | `168h` | 0 drops a CA as soon as the provider stops returning it. |

- The annotation wins over the flag, and the flag wins over the built-in
  default.
- An annotation that is not a Go duration, or is negative, is ignored and the
  hub default applies. The gateway logs this once per cluster and value.
- An annotation of `0` for the token refresh or describe interval means the hub
  default. An annotation of `0` for the CA retention means 0.
- A flag of `0` for the token refresh or describe interval means the built-in
  default. A negative flag stops the gateway at start-up.
- A changed annotation takes effect on the next request to that cluster.

With the chart, the flags are set by these values. Each flag is passed only
when its value is set, so an empty value keeps the built-in default:

```yaml
clusterCredentialProviders:
  tokenRefreshInterval: 5m
  describeInterval: 10m
  caRetention: 24h
```

A cluster Secret that overrides two of them:

```yaml
metadata:
  annotations:
    cluster.core.oam.dev/describe-interval: 2m
    cluster.core.oam.dev/ca-retention: 12h
```

**Cloud status.** For a provider with the `describe` capability, reads of the
`ClusterGateway` show what the cloud last said about the cluster's control
plane:

```yaml
status:
  cloud:
    phase: Updating          # Ready, Updating, Degraded, Unavailable or Unknown
    version: "1.35"
    issues:
    - code: NodeGroupDegraded
      message: one node group is degraded
      severity: Warning      # Error or Warning
    observedAt: "2026-12-01T10:15:00Z"
```

`observedAt` is the time the provider gives for its answer. It is absent when
the provider gives none. At most 20 issues are kept, and each message is cut to
256 characters. The version and each issue's code and severity are cut to 64
characters. The provider's free-form details are not shown. The field is
absent until the gateway has described the cluster, and for a provider without
the `describe` capability. Reads take it from memory and never call the
provider.
