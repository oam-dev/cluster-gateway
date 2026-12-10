package sdk

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
)

var _ = Describe("Convert", func() {
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	It("converts a token credential to the token oneof with its expiry", func() {
		p := credentialToProto(Credential{Token: "tok", Expiration: at})
		Expect(p.Value).To(BeAssignableToTypeOf(&v1alpha1.Credential_Token{}))
		Expect(p.GetToken()).To(Equal("tok"))
		Expect(p.Expiration).NotTo(BeNil())
		Expect(p.Expiration.AsTime()).To(BeTemporally("==", at))
	})

	It("converts a certificate credential to the client certificate oneof", func() {
		p := credentialToProto(Credential{ClientCertPEM: []byte("cert"), ClientKeyPEM: []byte("key")})
		Expect(p.Value).To(BeAssignableToTypeOf(&v1alpha1.Credential_ClientCertificate{}))
		Expect(p.GetClientCertificate().CertPem).To(Equal([]byte("cert")))
		Expect(p.GetClientCertificate().KeyPem).To(Equal([]byte("key")))
	})

	It("leaves the proto expiration nil for a zero Expiration", func() {
		Expect(credentialToProto(Credential{Token: "tok"}).Expiration).To(BeNil())
	})

	It("converts a credential request", func() {
		r := credentialRequestFromProto(&v1alpha1.CredentialRequest{
			Cluster: "c", ConfigJson: []byte(`{}`), Endpoint: "https://e", RequestId: "id", TriggeredBy: "u",
		})
		Expect(r).To(Equal(CredentialRequest{Cluster: "c", ConfigJSON: []byte(`{}`), Endpoint: "https://e", RequestID: "id", TriggeredBy: "u"}))
	})

	It("round-trips MaxAge from a proto duration", func() {
		r := describeRequestFromProto(&v1alpha1.DescribeClusterRequest{
			Cluster: "c", ConfigJson: []byte(`{}`), RequestId: "id", MaxAge: durationpb.New(90 * time.Second),
		})
		Expect(r).To(Equal(DescribeRequest{Cluster: "c", ConfigJSON: []byte(`{}`), RequestID: "id", MaxAge: 90 * time.Second}))
		Expect(describeRequestFromProto(&v1alpha1.DescribeClusterRequest{}).MaxAge).To(BeZero())
	})

	It("converts a cluster description", func() {
		p := descriptionToProto(ClusterDescription{
			Endpoint: "https://e", CAPEM: []byte("ca"), Phase: PhaseReady, Version: "1.31",
			Issues:      []Issue{{Code: "c", Message: "m", Severity: "Warning"}},
			DetailsJSON: []byte(`{}`), ObservedAt: at,
		})
		Expect(p.Endpoint).To(Equal("https://e"))
		Expect(p.CaPem).To(Equal([]byte("ca")))
		Expect(p.Phase).To(Equal(v1alpha1.Phase_PHASE_READY))
		Expect(p.Version).To(Equal("1.31"))
		Expect(p.Issues).To(HaveLen(1))
		Expect(p.Issues[0].Code).To(Equal("c"))
		Expect(p.Issues[0].Message).To(Equal("m"))
		Expect(p.Issues[0].Severity).To(Equal("Warning"))
		Expect(p.DetailsJson).To(Equal([]byte(`{}`)))
		Expect(p.ObservedAt.AsTime()).To(BeTemporally("==", at))
		Expect(descriptionToProto(ClusterDescription{}).ObservedAt).To(BeNil())
	})

	DescribeTable("maps each Phase to its PHASE_* value",
		func(phase Phase, want v1alpha1.Phase) {
			Expect(descriptionToProto(ClusterDescription{Phase: phase}).Phase).To(Equal(want))
		},
		Entry("Unknown", PhaseUnknown, v1alpha1.Phase_PHASE_UNKNOWN),
		Entry("Ready", PhaseReady, v1alpha1.Phase_PHASE_READY),
		Entry("Updating", PhaseUpdating, v1alpha1.Phase_PHASE_UPDATING),
		Entry("Degraded", PhaseDegraded, v1alpha1.Phase_PHASE_DEGRADED),
		Entry("Unavailable", PhaseUnavailable, v1alpha1.Phase_PHASE_UNAVAILABLE),
		Entry("unknown string", Phase("Bogus"), v1alpha1.Phase_PHASE_UNKNOWN),
		Entry("empty string", Phase(""), v1alpha1.Phase_PHASE_UNKNOWN),
	)
})
