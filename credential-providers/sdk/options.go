package sdk

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/utils/clock"

	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/leader"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/servingcert"
)

// ProtocolVersion is the credential provider protocol version this SDK serves.
const ProtocolVersion = "v1alpha1"

const serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// Options configures Run. Zero values take the defaults noted on each field.
type Options struct {
	Name                      string
	Namespace                 string // default: the pod's service account namespace
	AllowedCaller             string
	ListenAddress             string        // default ":8443"
	HealthListenAddress       string        // default ":8081"
	AdvertiseAddress          string        // default "credential-provider-<Name>.<Namespace>.svc:8443"
	DeploymentName            string        // default from env DEPLOYMENT_NAME
	Identity                  string        // default from env POD_NAME, then os.Hostname()
	CertFile, KeyFile, CAFile string        // serve this certificate; else the Secret CertSecretName
	CertSecretName            string        // default "credential-provider-<Name>-serving-cert"
	CertLifetime              time.Duration // of a certificate in CertSecretName; default 1 year
	CALifetime                time.Duration // of a CA in CertSecretName; default 10 years
	ShutdownDelay             time.Duration // default 5s; how long a stopping pod still serves before GOAWAY
	// MaxConnectionAge is how long a client connection may live before the server sends GOAWAY
	// (gRPC adds up to 10% jitter). The client then connects again through the Service, so the
	// connections spread across the pods and leave a pod that is not ready. Default 5m.
	MaxConnectionAge time.Duration
	// MaxConnectionAgeGrace is how long calls still running on such a connection may take before
	// the server closes it. Default 15s, above cluster-gateway's 10s call timeout.
	MaxConnectionAgeGrace time.Duration
	LeaseDuration         time.Duration // default 15s
	RenewDeadline         time.Duration // default 10s
	RetryPeriod           time.Duration // default 2s
	HealthCheckInterval   time.Duration // default 30s
	ExtraRegistrationData map[string]string

	// Seams for tests and the conformance suite. Leave nil in production.
	KubeClient     kubernetes.Interface // default: in-cluster client
	Clock          clock.WithTicker     // default: clock.RealClock{}
	Logger         *slog.Logger         // default: slog.Default(), the sink the toolkit packages log to
	Listener       net.Listener         // overrides ListenAddress
	HealthListener net.Listener         // overrides HealthListenAddress
}

// BindFlags registers the command-line flags for o on fs.
func BindFlags(fs *pflag.FlagSet, o *Options) {
	fs.StringVar(&o.Name, "name", o.Name, "provider name, a DNS label")
	fs.StringVar(&o.Namespace, "namespace", o.Namespace, "namespace of the provider (default: the pod's namespace)")
	fs.StringVar(&o.AllowedCaller, "allowed-caller", o.AllowedCaller, "username allowed to call, e.g. system:serviceaccount:vela-system:cluster-gateway")
	fs.StringVar(&o.ListenAddress, "listen-address", o.ListenAddress, "gRPC TLS listen address (default \":8443\")")
	fs.StringVar(&o.HealthListenAddress, "health-listen-address", o.HealthListenAddress, "plaintext gRPC health listen address (default \":8081\")")
	fs.StringVar(&o.AdvertiseAddress, "advertise-address", o.AdvertiseAddress, "host:port cluster-gateway dials (default \"credential-provider-<name>.<namespace>.svc:8443\")")
	fs.StringVar(&o.DeploymentName, "deployment-name", o.DeploymentName, "Deployment that owns the registration Secret (default: env DEPLOYMENT_NAME)")
	fs.StringVar(&o.CertFile, "tls-cert-file", o.CertFile, "serving certificate file; set with --tls-key-file and --tls-ca-file, else every pod serves the certificate in --serving-cert-secret")
	fs.StringVar(&o.KeyFile, "tls-key-file", o.KeyFile, "serving key file")
	fs.StringVar(&o.CAFile, "tls-ca-file", o.CAFile, "CA file clients must trust")
	fs.StringVar(&o.CertSecretName, "serving-cert-secret", o.CertSecretName, "Secret that holds the serving certificate when no --tls-cert-file is set; the leader keeps it valid (default \"credential-provider-<name>-serving-cert\")")
	fs.DurationVar(&o.CertLifetime, "serving-cert-validity", o.CertLifetime, "validity of a serving certificate the leader issues (default 8760h)")
	fs.DurationVar(&o.CALifetime, "ca-validity", o.CALifetime, "validity of a CA the leader creates (default 87600h)")
	fs.DurationVar(&o.MaxConnectionAge, "max-connection-age", o.MaxConnectionAge, "how long a client connection may live before the server asks the client to connect again (default 5m)")
	fs.DurationVar(&o.MaxConnectionAgeGrace, "max-connection-age-grace", o.MaxConnectionAgeGrace, "how long calls still running on an aged connection may take before it is closed (default 15s)")
	fs.DurationVar(&o.ShutdownDelay, "shutdown-delay", o.ShutdownDelay, "how long a stopping pod keeps serving, reported NOT_SERVING, before it closes its connections (default 5s)")
	fs.DurationVar(&o.LeaseDuration, "leader-elect-lease-duration", o.LeaseDuration, "leader Lease duration (default 15s)")
	fs.DurationVar(&o.RenewDeadline, "leader-elect-renew-deadline", o.RenewDeadline, "leader renew deadline (default 10s)")
	fs.DurationVar(&o.RetryPeriod, "leader-elect-retry-period", o.RetryPeriod, "leader retry period (default 2s)")
	fs.DurationVar(&o.HealthCheckInterval, "health-check-interval", o.HealthCheckInterval, "interval of the provider health check (default 30s)")
}

func (o *Options) setDefaults() {
	if o.Namespace == "" {
		if b, err := os.ReadFile(serviceAccountNamespaceFile); err == nil {
			o.Namespace = strings.TrimSpace(string(b))
		}
	}
	if o.ListenAddress == "" {
		o.ListenAddress = ":8443"
	}
	if o.HealthListenAddress == "" {
		o.HealthListenAddress = ":8081"
	}
	if o.AdvertiseAddress == "" {
		o.AdvertiseAddress = fmt.Sprintf("credential-provider-%s.%s.svc:8443", o.Name, o.Namespace)
	}
	if o.CertSecretName == "" {
		o.CertSecretName = fmt.Sprintf("credential-provider-%s-serving-cert", o.Name)
	}
	if o.MaxConnectionAge == 0 {
		o.MaxConnectionAge = 5 * time.Minute
	}
	if o.MaxConnectionAgeGrace == 0 {
		o.MaxConnectionAgeGrace = 15 * time.Second
	}
	if o.ShutdownDelay == 0 {
		o.ShutdownDelay = 5 * time.Second
	}
	if o.DeploymentName == "" {
		o.DeploymentName = os.Getenv("DEPLOYMENT_NAME")
	}
	if o.Identity == "" {
		o.Identity = os.Getenv("POD_NAME")
	}
	if o.Identity == "" {
		o.Identity, _ = os.Hostname() // an empty identity is rejected by validate
	}
	if o.LeaseDuration == 0 {
		o.LeaseDuration = 15 * time.Second
	}
	if o.RenewDeadline == 0 {
		o.RenewDeadline = 10 * time.Second
	}
	if o.RetryPeriod == 0 {
		o.RetryPeriod = 2 * time.Second
	}
	if o.HealthCheckInterval == 0 {
		o.HealthCheckInterval = 30 * time.Second
	}
	if o.Clock == nil {
		o.Clock = clock.RealClock{}
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
}

// certHosts are the names a certificate in CertSecretName is issued for: the host of
// AdvertiseAddress and the names of the Service credential-provider-<Name>.
func (o *Options) certHosts() []string {
	svc := "credential-provider-" + o.Name
	hosts := []string{svc + "." + o.Namespace + ".svc", svc, svc + "." + o.Namespace, svc + "." + o.Namespace + ".svc.cluster.local"}
	if host, _, err := net.SplitHostPort(o.AdvertiseAddress); err == nil && host != "" && !slices.Contains(hosts, host) {
		hosts = append([]string{host}, hosts...)
	}
	return hosts
}

// manageConfig configures the serving certificate Secret CertSecretName.
func (o *Options) manageConfig() servingcert.ManageConfig {
	return servingcert.ManageConfig{
		Client: o.KubeClient, Namespace: o.Namespace, Name: o.CertSecretName,
		Hosts: o.certHosts(), Lifetimes: servingcert.Lifetimes{Cert: o.CertLifetime, CA: o.CALifetime},
		Clock: o.Clock, Logger: o.Logger, RetryPeriod: o.RetryPeriod,
	}
}

// The smallest MaxConnectionAge and MaxConnectionAgeGrace validate accepts. The grace matches cluster-gateway's
// 10s call timeout. Variables so specs can age connections out in milliseconds.
var (
	minMaxConnectionAge      = 30 * time.Second
	minMaxConnectionAgeGrace = 10 * time.Second
)

func (o *Options) validate() error {
	var errs []error
	switch {
	case o.Name == "":
		errs = append(errs, errors.New("Name is required"))
	case o.Name == "kubeconfig":
		errs = append(errs, errors.New("Name \"kubeconfig\" is reserved"))
	default:
		for _, msg := range validation.IsDNS1123Label(o.Name) {
			errs = append(errs, fmt.Errorf("Name %q: %s", o.Name, msg))
		}
	}
	for _, f := range [][2]string{
		{"Namespace", o.Namespace}, {"AllowedCaller", o.AllowedCaller}, {"DeploymentName", o.DeploymentName}, {"Identity", o.Identity},
	} {
		if f[1] == "" {
			errs = append(errs, fmt.Errorf("%s is required", f[0]))
		}
	}
	if host, port, err := net.SplitHostPort(o.AdvertiseAddress); err != nil || host == "" || !validPort(port) {
		errs = append(errs, fmt.Errorf("AdvertiseAddress %q must be host:port with a port from 1 to 65535", o.AdvertiseAddress))
	} else if label := longLabel(host); label != "" {
		// The default host is credential-provider-<Name>.<Namespace>.svc, so a long Name lands here.
		errs = append(errs, fmt.Errorf("AdvertiseAddress host %q has a label longer than 63 characters (%q): shorten Name or set AdvertiseAddress", host, label))
	}
	anyTLS := o.CertFile != "" || o.KeyFile != "" || o.CAFile != ""
	allTLS := o.CertFile != "" && o.KeyFile != "" && o.CAFile != ""
	if anyTLS && !allTLS {
		errs = append(errs, errors.New("CertFile, KeyFile and CAFile must be set together"))
	}
	if !anyTLS {
		for _, msg := range validation.IsDNS1123Subdomain(o.CertSecretName) {
			errs = append(errs, fmt.Errorf("CertSecretName %q: %s", o.CertSecretName, msg))
		}
		if err := (servingcert.Lifetimes{Cert: o.CertLifetime, CA: o.CALifetime}).Validate(); err != nil {
			errs = append(errs, err)
		}
	}
	// A grace under the caller's call timeout cuts calls still running; a very short age makes every call reconnect.
	if o.MaxConnectionAge < minMaxConnectionAge {
		errs = append(errs, fmt.Errorf("MaxConnectionAge %s must be at least %s", o.MaxConnectionAge, minMaxConnectionAge))
	}
	if o.MaxConnectionAgeGrace < minMaxConnectionAgeGrace {
		errs = append(errs, fmt.Errorf("MaxConnectionAgeGrace %s must be at least %s, the call timeout of cluster-gateway", o.MaxConnectionAgeGrace, minMaxConnectionAgeGrace))
	}
	if o.ShutdownDelay < 0 {
		errs = append(errs, fmt.Errorf("ShutdownDelay %s must not be negative", o.ShutdownDelay))
	}
	for _, k := range []string{
		registration.KeyEndpoint, registration.KeyCA, registration.KeyProtocolVersions, registration.KeyCapabilities, registration.KeySchema,
	} {
		if _, ok := o.ExtraRegistrationData[k]; ok {
			errs = append(errs, fmt.Errorf("ExtraRegistrationData key %q is reserved", k))
		}
	}
	for _, d := range []struct {
		field string
		value time.Duration
	}{
		{"HealthCheckInterval", o.HealthCheckInterval}, {"LeaseDuration", o.LeaseDuration},
		{"RenewDeadline", o.RenewDeadline}, {"RetryPeriod", o.RetryPeriod},
	} {
		if d.value <= 0 {
			errs = append(errs, fmt.Errorf("%s %s must be positive", d.field, d.value))
		}
	}
	if err := leader.ValidateLeaseDuration(o.LeaseDuration); err != nil {
		errs = append(errs, fmt.Errorf("LeaseDuration: %w", err))
	}
	if o.RenewDeadline >= o.LeaseDuration {
		errs = append(errs, fmt.Errorf("RenewDeadline %s must be shorter than LeaseDuration %s", o.RenewDeadline, o.LeaseDuration))
	}
	if o.RenewDeadline <= time.Duration(leaderelection.JitterFactor*float64(o.RetryPeriod)) {
		errs = append(errs, fmt.Errorf("RenewDeadline %s must be longer than %v times RetryPeriod %s",
			o.RenewDeadline, leaderelection.JitterFactor, o.RetryPeriod))
	}
	return errors.Join(errs...)
}

// validPort reports whether port is a decimal number from 1 to 65535.
func validPort(port string) bool {
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == port
}

// longLabel returns the first DNS label of host longer than 63 characters, or "" if there is none
// or host is an IP address.
func longLabel(host string) string {
	if net.ParseIP(host) != nil {
		return ""
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) > validation.DNS1123LabelMaxLength {
			return label
		}
	}
	return ""
}
