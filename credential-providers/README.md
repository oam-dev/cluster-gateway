# Cluster credential providers

This module is the contract and the SDK for credential providers. A credential provider is a small gRPC service that cluster-gateway calls to get a short-lived credential for a spoke cluster. You write the part that talks to your cloud, and the SDK does the rest: TLS, caller authentication, config validation, caching, leader election, registration and health.

## Layout

| Path | What it is |
| --- | --- |
| `proto/` | The gRPC contract, package `credentialprovider.cluster.core.oam.dev.v1alpha1`, service `CredentialProvider`. |
| `api/v1alpha1` | Go code generated from `proto/`. |
| `sdk` | What a provider author uses: the interfaces, the error markers, `Options`, `BindFlags` and `Run`. |
| `sdk/auth` | Checks the caller's bearer token with a TokenReview. |
| `sdk/schema` | Compiles the provider's JSON Schema and validates each provider-config. |
| `sdk/cache` | The credential and cluster-description caches. |
| `sdk/leader` | Leader election on a Lease. |
| `sdk/registration` | Writes the registration Secret cluster-gateway reads. |
| `sdk/servingcert` | The serving certificate: from files, or from a Secret that the leader keeps valid and every pod reloads. |
| `examples/fake` | A fake provider backed by an in-memory cloud. Use it as a starting point. |
| `conformance` | Ginkgo specs that check a provider against what cluster-gateway relies on. |

The packages under `sdk/` do not import `sdk` or each other. `sdk` imports all of them, and `conformance` imports `sdk/auth`, `sdk/cache`, `sdk/leader`, `sdk/registration` and `sdk/servingcert` for its fake cluster and its checks. Nothing in the module depends on a cloud SDK. A test at the module root checks both rules.

## Writing a provider

A provider implements `sdk.Provider`. It can also implement any of the three optional interfaces.

```go
// Every provider implements Provider.
type Provider interface {
	Schema() []byte // JSON Schema of the provider-config
	GetCredential(ctx context.Context, req CredentialRequest) (Credential, error)
}

// Optional: describe a cluster (endpoint, CA, phase, version, issues).
type Describer interface {
	DescribeCluster(ctx context.Context, req DescribeRequest) (ClusterDescription, error)
}

// Optional: allow or refuse each call.
type Authorizer interface {
	Authorize(ctx context.Context, req AuthorizeRequest) error
}

// Optional: report whether the provider can reach its cloud.
type HealthChecker interface {
	Check(ctx context.Context) error
}
```

A `Credential` holds either `Token`, or `ClientCertPEM` and `ClientKeyPEM`, never both. Set `Expiration`. A credential without one is not cached. A malformed credential (neither a token nor a certificate, both, a certificate without its key, or one that has already expired) is not returned: the caller gets `Unavailable`, so cluster-gateway reports it as the retryable `ProviderUnavailable`. That is deliberate: a cached credential can still be served while the provider is fixed. A provider that does not use the SDK and sends a credential of the wrong shape (neither a token nor a certificate, both, or a certificate without its key) gets `ProviderIncompatible` from the gateway instead. An expired credential still gets the retryable `ProviderUnavailable`, because the gateway checks expiry first.

Mark errors so the SDK returns the right gRPC code:

| Marker | gRPC code | Meaning |
| --- | --- | --- |
| `sdk.InvalidConfig(err)` | `InvalidArgument` | The provider-config is wrong. The caller should not retry. |
| `sdk.PermissionDenied(err)` | `PermissionDenied` | The cloud refused. The cached credential for that cluster and config is dropped. |
| `sdk.Unavailable(err)` | `Unavailable` | A temporary failure. The caller may retry. |

The SDK checks the caller and validates the provider-config against `Schema()` before it calls your code, so `GetCredential` only sees configs that passed the schema.

`examples/fake/cmd/fake-provider/main.go` shows the wiring. A real provider looks the same with its own provider in place of `fake.NewProvider`:

```go
// Command fake-provider serves the fake credential provider.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/pflag"
	"k8s.io/utils/clock"

	"github.com/oam-dev/cluster-gateway/credential-providers/examples/fake"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk"
)

func main() {
	var o sdk.Options
	sdk.BindFlags(pflag.CommandLine, &o)
	pflag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := sdk.Run(ctx, fake.NewProvider(fake.NewCloud(clock.RealClock{})), o)
	stop()
	if err != nil {
		slog.Error("fake provider stopped", "error", err)
		os.Exit(1)
	}
}
```

`sdk.Run` serves until the context ends and then returns nil. It returns an error at once if the options are invalid or the schema does not compile.

### Rules for provider authors

- **Keep secrets out of error text.** The text of an error you return goes to the caller as the gRPC status message. It must never contain a credential or a secret.
- **Log through `slog.Default()`** or the standard `log` package. The conformance suite's log check only sees those.
- **`HealthChecker.Check` must return within the health check interval and honour its context.** Its context ends at that deadline or when `Run` stops. Every pod runs it, not only the leader. A `Check` that has not returned by the deadline counts as failed: health is `NOT_SERVING`, the SDK logs `health check timed out`, and a later `Check` can recover. Its late result is ignored, but a `Check` that ignores its context keeps running, even after `Run` returns.
- **`Authorizer.Authorize` runs on every call**, including calls answered from the cache. An error it returns that is not marked `Unavailable` or `InvalidConfig` is a refusal: the caller gets `PermissionDenied`. A refusal on a `GetCredential` call also drops the cached credential; an `Unavailable` or `InvalidConfig` error keeps it.
- **An unmarked error from `GetCredential` is treated as temporary.** The caller gets `Unavailable`. If a cached credential for the same cluster and config exists, it is served instead until 30 seconds before it expires.
- **Credentials must expire, and live longer than 60 seconds,** for the conformance suite. The suite checks stale serving, which needs more than twice the SDK's 30-second stale margin.
- **The lease duration must be at least 1 second.** Kubernetes stores it in whole seconds. `Run` rejects a shorter one at startup.

## Options and flags

`sdk.BindFlags` binds these flags to an `sdk.Options`. A zero value takes the default.

| Field | Flag | Default | Notes |
| --- | --- | --- | --- |
| `Name` | `--name` | none, required | A DNS label. `kubeconfig` is reserved. |
| `Namespace` | `--namespace` | the pod's service account namespace | Where the Secret, Lease and Deployment live. |
| `AllowedCaller` | `--allowed-caller` | none, required | The only username allowed to call, for example `system:serviceaccount:vela-system:cluster-gateway`. |
| `ListenAddress` | `--listen-address` | `:8443` | gRPC over TLS. |
| `HealthListenAddress` | `--health-listen-address` | `:8081` | Plaintext gRPC health only. |
| `AdvertiseAddress` | `--advertise-address` | `credential-provider-<name>.<namespace>.svc:8443` | The `host:port` cluster-gateway dials. Written to the registration Secret. |
| `DeploymentName` | `--deployment-name` | env `DEPLOYMENT_NAME` | Required. The Deployment that owns the registration Secret. |
| `Identity` | none | env `POD_NAME`, then the hostname | Required. The holder identity in the Lease. |
| `CertFile` | `--tls-cert-file` | none | Serving certificate. |
| `KeyFile` | `--tls-key-file` | none | Serving key. |
| `CAFile` | `--tls-ca-file` | none | CA bundle that clients must trust. Set all three TLS files or none. With none, `Run` uses the Secret `CertSecretName`. Files are re-read when they change. |
| `CertSecretName` | `--serving-cert-secret` | `credential-provider-<name>-serving-cert` | The Secret that holds the serving certificate when no TLS files are set. See [Serving certificate](#serving-certificate). |
| `CertLifetime` | `--serving-cert-validity` | 8760h (1 year) | Validity of a serving certificate the leader issues. Not longer than `CALifetime`. |
| `CALifetime` | `--ca-validity` | 87600h (10 years) | Validity of a CA the leader creates. |
| `MaxConnectionAge` | `--max-connection-age` | 5m | How long a client connection may live before the pod sends GOAWAY (gRPC adds up to 10% jitter). The client connects again through the Service, so connections spread across the pods, and a pod that is not ready loses its connections within this time plus the jitter (at most 1.1 times it), and then `MaxConnectionAgeGrace` for the calls still running. At least 30s. |
| `MaxConnectionAgeGrace` | `--max-connection-age-grace` | 15s | How long calls still running on an aged connection may take before it is closed. At least 10s, the call timeout of cluster-gateway. |
| `ShutdownDelay` | `--shutdown-delay` | 5s | How long a stopping pod keeps answering, reported `NOT_SERVING`, before it closes its connections. |
| `LeaseDuration` | `--leader-elect-lease-duration` | 15s | At least 1s, and a whole number of seconds (the Lease records seconds). |
| `RenewDeadline` | `--leader-elect-renew-deadline` | 10s | Must be shorter than the lease duration and longer than 1.2 times the retry period. |
| `RetryPeriod` | `--leader-elect-retry-period` | 2s | Positive, and short enough that 1.2 times it stays under the renew deadline. Also the retry interval for writing the registration Secret. |
| `HealthCheckInterval` | `--health-check-interval` | 30s | How often `HealthChecker.Check` runs on every pod, and the deadline of each `Check`. |
| `ExtraRegistrationData` | none | none | Extra keys for the registration Secret. The SDK's own keys are reserved. |

`KubeClient`, `Clock`, `Logger`, `Listener` and `HealthListener` are seams for tests and the conformance suite. Leave them nil in production. By default the SDK uses the in-cluster Kubernetes client and logs to `slog.Default()`, the same logger the packages under `sdk/` use. To log JSON, set the default in `main`, for example `slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))`.

## Ports and health

The provider listens on two ports:

- The TLS port (`:8443`) serves the two RPCs and `grpc.health.v1`. cluster-gateway uses this port.
- The plaintext port (`:8081`) serves only `grpc.health.v1`. It is for the kubelet `grpc:` probe, which cannot use TLS. It has no credential path.

Every pod serves the two RPCs. A pod reports `SERVING` when all three are true:

- its gRPC server accepts connections on the TLS port;
- its serving certificate is loaded;
- the last `HealthChecker.Check` passed.

Otherwise it reports `NOT_SERVING`. Point the readiness probe at the plaintext port, so that the Service sends calls only to pods that can serve them. Do not use this health for liveness: a cloud outage makes every pod `NOT_SERVING`, and restarting them does not help. Use a TCP check of the plaintext port instead:

```yaml
readinessProbe:
  grpc:
    port: 8081
livenessProbe:
  tcpSocket:
    port: 8081
```

The leader of the Lease `credential-provider-<name>` does two more things: it keeps the serving certificate Secret valid, and it writes the registration Secret. A new leader writes the same registration, because the endpoint is the Service and the CA comes from the shared Secret, so a leader change does not change what cluster-gateway sees.

One cluster-gateway connection reaches one pod. Every `MaxConnectionAge` the pod asks the client to connect again, so the load spreads across the pods, and a pod that turned not ready stops getting calls within that time even on connections it already had.

Each pod keeps its own credential and description caches. Two pods may each call the cloud for the same cluster; the answer does not depend on which pod gives it.

## Serving certificate

Without TLS files, every pod serves the certificate in the Secret named by `CertSecretName` (`--serving-cert-secret`, default `credential-provider-<name>-serving-cert`) and reloads it when the Secret changes, without a restart. The leader keeps it valid. A pod that finds the Secret without a usable certificate (none, a broken one, one the bundle does not sign, or an expired one) fills it itself, leader or not, so a new pod serves even while an older leader that does not keep the Secret still holds the Lease (during an upgrade); two pods that fill it at once conflict on its `resourceVersion`, and one certificate wins. The Secret holds:

| Key | Content |
| --- | --- |
| `tls.crt`, `tls.key` | The serving certificate, for the advertise host and the names of the Service `credential-provider-<name>`. |
| `ca.crt` | The trust bundle: every CA a client must trust now. The registration Secret publishes it. |
| `ca-signing.crt`, `ca-signing.key` | The CA that signs the serving certificate. |
| `ca-next.crt`, `ca-next.key`, `ca-previous.crt` | Only during a CA change. |

The leader renews the serving certificate when two thirds of its life have passed, with the same CA, so no trust changes. It changes the CA in three steps, each one stage apart (a twentieth of the CA life, at most 10 minutes):

1. A new CA joins `ca.crt`. The leader writes the new bundle to the registration Secret, and cluster-gateway trusts both CAs. The serving certificate does not change.
2. The new CA signs a new serving certificate. Every pod loads it. The old CA stays in `ca.crt`, so a pod that still serves the old certificate stays trusted.
3. The old CA leaves `ca.crt`.

So cluster-gateway never meets a certificate from a CA that it does not trust. `ca.crt` lists its CAs oldest first, so it changes only in steps 1 and 3; each change makes cluster-gateway open a new connection. If the signing CA or its key is lost but `ca.crt` remains, the leader starts again with a new CA and keeps the still valid CAs of that `ca.crt` for one stage. If the whole Secret is emptied, there is no old bundle to keep: the leader starts with a new CA only, and cluster-gateway refuses a pod that still serves a certificate from the old CA until the pod loads the new one. Pods keep the certificate they loaded while the Secret holds no usable one.

Create the Secret empty before you install, so the provider needs only `get`, `list`, `watch` and `update` on it (a missing Secret is created, which needs `create` on Secrets) (see [RBAC](#rbac)). Keep it when you uninstall the provider, or delete it to start with a new CA. The Secret holds the CA key: anyone who can read it can issue a certificate that cluster-gateway trusts for this provider.

With TLS files (`--tls-cert-file`, `--tls-key-file`, `--tls-ca-file`, for example from cert-manager), every pod serves those files, and the leader registers the CA file. Mount the same Secret in every pod, and issue the certificate for the advertise host.

## Deploying

Run the provider in the namespace where cluster-gateway reads cluster Secrets. The registration Secret `cluster-credential-provider-<name>` is written there, with the label `cluster.core.oam.dev/cluster-credential-provider: <name>`, and is owned by the provider's Deployment.

Set `DEPLOYMENT_NAME` and `POD_NAME` in the container, for example with the downward API for `POD_NAME`.

The caller must present a service account token whose audience is `cluster-gateway.cluster.core.oam.dev/credential-provider/<name>`. The provider checks it with a TokenReview for that audience and admits only `--allowed-caller`. A call without exactly one `authorization: Bearer <token>` header gets `Unauthenticated` (`expected exactly one authorization header` or `expected a bearer token`), and a TokenReview that fails gets `Unavailable` (`token review failed: <API reason>`). A token the TokenReview rejects or that belongs to another caller gets `Unauthenticated` with one of these messages, which never name the allowed caller or the expected audience:

| Message | Cause |
| --- | --- |
| `caller not allowed: token not authenticated` | The TokenReview did not authenticate the token. |
| `caller not allowed: not the allowed caller` | The token belongs to another username. |
| `caller not allowed: token audience not accepted` | The token is not for the provider's audience. |

The provider's log has the details: a `refused a credential provider caller` line with the cause, and for the last two causes also the reviewed username, with the allowed caller or with the token's audiences and the expected one. Look there when a wrong `--allowed-caller` or audience refuses cluster-gateway.

On shutdown a pod reports `NOT_SERVING` at once, keeps answering for `ShutdownDelay` while the Service drops it, then stops the gRPC servers within 5 seconds. Stopping sends GOAWAY, so cluster-gateway connects again through the Service and reaches another pod. `Run` can take up to the renew deadline more to return, because the leader hands the Lease back. Set `terminationGracePeriodSeconds` above the sum. The Kubernetes default of 30 seconds covers the default 10-second renew deadline.

### RBAC

The SDK needs only these permissions. This example is for a provider named `fake` in `vela-system`, with the service account `fake-provider` and the default `CertSecretName`; with another `--serving-cert-secret`, use that name in the serving certificate rule. `create` cannot be limited to a resource name, so the create rules have no `resourceNames`. Create the serving certificate Secret empty in advance, as the example does; the leader then only updates it. Without it, the leader creates the Secret, which the `create` rule for the registration Secret allows.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: credential-provider-fake
  namespace: vela-system
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    verbs: ["create"]
  - apiGroups: [""]
    resources: ["secrets"]
    resourceNames: ["cluster-credential-provider-fake"]
    verbs: ["get", "update"]
  - apiGroups: [""]
    resources: ["secrets"]
    resourceNames: ["credential-provider-fake-serving-cert"]
    verbs: ["get", "list", "watch", "update"]
  - apiGroups: ["apps"]
    resources: ["deployments"]
    resourceNames: ["fake-provider"]
    verbs: ["get"]
  - apiGroups: ["coordination.k8s.io"]
    resources: ["leases"]
    verbs: ["create"]
  - apiGroups: ["coordination.k8s.io"]
    resources: ["leases"]
    resourceNames: ["credential-provider-fake"]
    verbs: ["get", "update"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: credential-provider-fake
  namespace: vela-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: credential-provider-fake
subjects:
  - kind: ServiceAccount
    name: fake-provider
    namespace: vela-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: credential-provider-fake
rules:
  - apiGroups: ["authentication.k8s.io"]
    resources: ["tokenreviews"]
    verbs: ["create"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: credential-provider-fake
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: credential-provider-fake
subjects:
  - kind: ServiceAccount
    name: fake-provider
    namespace: vela-system
---
# Given in advance, empty: the leader fills it.
apiVersion: v1
kind: Secret
metadata:
  name: credential-provider-fake-serving-cert
  namespace: vela-system
type: Opaque
```

The SDK lists and watches only the serving certificate Secret, with a `metadata.name` field selector, which is what lets `resourceNames` cover `list` and `watch`. It never patches or deletes anything.

Front the pods with a Service named `credential-provider-<name>` on port 8443. With the default advertise address, cluster-gateway dials that Service.

## Running the conformance suite

The suite runs your provider with `sdk.Run` against a fake Kubernetes client and a fake clock, and calls it over gRPC. It needs a fake of your cloud that it can control:

```go
type FakeCloud interface {
	Refuse()          // cloud calls are refused until Reset
	MakeUnavailable() // cloud calls fail as unavailable until Reset
	Reset()           // ends Refuse and MakeUnavailable
	Calls() int       // credential mints asked for so far, failed ones included
}
```

Your provider must take every expiry it computes from the clock the suite passes in. `Refuse` and `MakeUnavailable` may also make your `Check` fail: the suite runs `Check` once when the provider starts leading and does not rely on health while the cloud is down. The suite sends `Harness.Endpoint` as the endpoint of every `GetCredential` call, so an `Authorize` that checks the endpoint can allow it. It captures `slog.Default()` and the `log` package before it calls your factory.

Add a Ginkgo suite to a package of yours, then call `conformance.Describe` at the top level of a `_test.go` file in that package. `conformance/conformance_test.go` runs the suite against the fake provider:

```go
var _ = conformance.Describe(func(clk clock.Clock) conformance.Harness {
	cloud := fake.NewCloud(clk)
	return conformance.Harness{
		Provider:      fake.NewProvider(cloud),
		Cloud:         cloud,
		ValidConfig:   []byte(`{"clusterName":"spoke-a"}`),
		InvalidConfig: []byte(`{"clusterName":""}`),
		Cluster:       "spoke-a",
		Endpoint:      "https://spoke-a.fake.invalid",
	}
})
```

The factory runs once per spec, so each spec gets a fresh provider. Run it with `go test`.

## Development

```bash
make tools      # install buf, protoc-gen-go and protoc-gen-go-grpc into bin/
make generate   # regenerate api/v1alpha1 from proto/
make test       # CGO_ENABLED=0 go test ./...
```

Lint with `CGO_ENABLED=0 go vet ./...` and `gofmt -l .`; `make lint` also runs `golangci-lint`, which fails on this module when the installed `golangci-lint` was built with a Go older than 1.27.
