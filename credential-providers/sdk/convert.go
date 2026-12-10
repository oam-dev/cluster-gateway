package sdk

import (
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
)

var phaseToProto = map[Phase]v1alpha1.Phase{
	PhaseReady:       v1alpha1.Phase_PHASE_READY,
	PhaseUpdating:    v1alpha1.Phase_PHASE_UPDATING,
	PhaseDegraded:    v1alpha1.Phase_PHASE_DEGRADED,
	PhaseUnavailable: v1alpha1.Phase_PHASE_UNAVAILABLE,
}

func timestampOrNil(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func credentialToProto(c Credential) *v1alpha1.Credential {
	p := &v1alpha1.Credential{Expiration: timestampOrNil(c.Expiration)}
	if c.Token != "" {
		p.Value = &v1alpha1.Credential_Token{Token: c.Token}
	} else {
		p.Value = &v1alpha1.Credential_ClientCertificate{ClientCertificate: &v1alpha1.ClientCertificate{
			CertPem: c.ClientCertPEM,
			KeyPem:  c.ClientKeyPEM,
		}}
	}
	return p
}

func credentialRequestFromProto(r *v1alpha1.CredentialRequest) CredentialRequest {
	return CredentialRequest{
		Cluster:     r.GetCluster(),
		ConfigJSON:  r.GetConfigJson(),
		Endpoint:    r.GetEndpoint(),
		RequestID:   r.GetRequestId(),
		TriggeredBy: r.GetTriggeredBy(),
	}
}

func describeRequestFromProto(r *v1alpha1.DescribeClusterRequest) DescribeRequest {
	return DescribeRequest{
		Cluster:    r.GetCluster(),
		ConfigJSON: r.GetConfigJson(),
		RequestID:  r.GetRequestId(),
		MaxAge:     r.GetMaxAge().AsDuration(),
	}
}

func descriptionToProto(d ClusterDescription) *v1alpha1.ClusterDescription {
	issues := make([]*v1alpha1.Issue, len(d.Issues))
	for i, issue := range d.Issues {
		issues[i] = &v1alpha1.Issue{Code: issue.Code, Message: issue.Message, Severity: issue.Severity}
	}
	return &v1alpha1.ClusterDescription{
		Endpoint:    d.Endpoint,
		CaPem:       d.CAPEM,
		Phase:       phaseToProto[d.Phase], // missing key yields PHASE_UNKNOWN
		Version:     d.Version,
		Issues:      issues,
		DetailsJson: d.DetailsJSON,
		ObservedAt:  timestampOrNil(d.ObservedAt),
	}
}
