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
| `sdk/servingcert` | The serving certificate: from files, or self-signed. |
| `examples/fake` | A fake provider backed by an in-memory cloud. Use it as a starting point. |
| `conformance` | Ginkgo specs that check a provider against what cluster-gateway relies on. |

The packages under `sdk/` do not import `sdk` or each other. `sdk` imports all of them, and `conformance` imports `sdk/auth`, `sdk/cache`, `sdk/leader` and `sdk/registration` for its fake cluster and its checks. Nothing in the module depends on a cloud SDK. A test at the module root checks both rules.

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

A `Credential` holds either `Token`, or `ClientCertPEM` and `ClientKeyPEM`, never both. Set `Expiration`. A credential without one is not cached. A malformed credential (neither a token nor a certificate, both, a certificate without its key, or one that has already expired) is not returned: the caller gets `Unavailable`, so cluster-gateway reports it as the retryable `ProviderUnavailable`. That is deliberate: a cached credential can still be served while the provider is fixed. A provider that does not use the SDK and sends a malformed credential gets `ProviderIncompatible` from the gateway instead.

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
- **`HealthChecker.Check` must return within the health check interval and honour its context.** Its context ends at that deadline or when the leader term ends. A `Check` that has not returned by the deadline counts as failed: health is `NOT_SERVING`, the SDK logs `health check timed out`, and a later `Check` can recover. Its late result is ignored, but a `Check` that ignores its context keeps running, even after `Run` returns.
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
| `CAFile` | `--tls-ca-file` | none | CA that clients must trust. Set all three TLS files or none. With none, `Run` uses a self-signed certificate for the advertise host. Files are re-read when they change. |
| `LeaseDuration` | `--leader-elect-lease-duration` | 15s | At least 1s. |
| `RenewDeadline` | `--leader-elect-renew-deadline` | 10s | Must be shorter than the lease duration. |
| `RetryPeriod` | `--leader-elect-retry-period` | 2s | Also the retry interval for writing the registration Secret. |
| `HealthCheckInterval` | `--health-check-interval` | 30s | How often `HealthChecker.Check` runs on the leader, and the deadline of each `Check`. |
| `ExtraRegistrationData` | none | none | Extra keys for the registration Secret. The SDK's own keys are reserved. |

`KubeClient`, `Clock`, `Logger`, `Listener` and `HealthListener` are seams for tests and the conformance suite. Leave them nil in production. By default the SDK uses the in-cluster Kubernetes client and logs to `slog.Default()`, the same logger the packages under `sdk/` use. To log JSON, set the default in `main`, for example `slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))`.

## Ports and health

The provider listens on two ports:

- The TLS port (`:8443`) serves the two RPCs and `grpc.health.v1`. cluster-gateway uses this port.
- The plaintext port (`:8081`) serves only `grpc.health.v1`. It is for the kubelet `grpc:` probe, which cannot use TLS. It has no credential path.

Only the leader of the Lease `credential-provider-<name>` serves. It first writes the registration Secret, then runs `Check`, then reports `SERVING`. A standby pod reports `NOT_SERVING` and answers the RPCs with `Unavailable`. Point the readiness probe at the plaintext port:

```yaml
readinessProbe:
  grpc:
    port: 8081
```

## Deploying

Run the provider in the namespace where cluster-gateway reads cluster Secrets. The registration Secret `cluster-credential-provider-<name>` is written there, with the label `cluster.core.oam.dev/cluster-credential-provider: <name>`, and is owned by the provider's Deployment.

Set `DEPLOYMENT_NAME` and `POD_NAME` in the container, for example with the downward API for `POD_NAME`.

The caller must present a service account token whose audience is `cluster-gateway.cluster.core.oam.dev/credential-provider/<name>`. The provider checks it with a TokenReview for that audience and admits only `--allowed-caller`.

On shutdown the gRPC servers stop within 5 seconds. `Run` can take up to the renew deadline to return, because it hands the Lease back. Set `terminationGracePeriodSeconds` above both. The Kubernetes default of 30 seconds covers the default 10-second renew deadline.

### RBAC

The SDK needs only these permissions. This example is for a provider named `fake` in `vela-system`, with the service account `fake-provider`. `create` cannot be limited to a resource name, so the create rules have no `resourceNames`.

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
```

The SDK never lists, watches, patches or deletes anything.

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
