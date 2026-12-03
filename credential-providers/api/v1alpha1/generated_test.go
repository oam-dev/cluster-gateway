package v1alpha1

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Generated contract", func() {
	It("names the service", func() {
		Expect(CredentialProvider_ServiceDesc.ServiceName).To(Equal("credentialprovider.cluster.core.oam.dev.v1alpha1.CredentialProvider"))
	})

	It("has two methods", func() {
		Expect(CredentialProvider_ServiceDesc.Methods).To(HaveLen(2))
	})

	It("exposes the token oneof getter", func() {
		c := &Credential{Value: &Credential_Token{Token: "t"}}
		Expect(c.GetToken()).To(Equal("t"))
	})

	It("numbers PHASE_UNAVAILABLE as 4", func() {
		Expect(int32(Phase_PHASE_UNAVAILABLE)).To(Equal(int32(4)))
	})
})
