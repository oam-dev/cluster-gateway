package sdk

import (
	"errors"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var _ = Describe("Errors", func() {
	e := errors.New("boom")

	DescribeTable("toStatus maps provider errors to gRPC codes",
		func(err error, code codes.Code) {
			s, ok := status.FromError(toStatus(err))
			Expect(ok).To(BeTrue())
			Expect(s.Code()).To(Equal(code))
			Expect(s.Message()).To(Equal(err.Error()))
		},
		Entry("invalid config", InvalidConfig(e), codes.InvalidArgument),
		Entry("permission denied", PermissionDenied(e), codes.PermissionDenied),
		Entry("unavailable", Unavailable(e), codes.Unavailable),
		Entry("plain error", errors.New("x"), codes.Unavailable),
		Entry("wrapped permission denied", fmt.Errorf("ctx: %w", PermissionDenied(e)), codes.PermissionDenied),
	)

	It("toStatus returns nil for nil", func() {
		Expect(toStatus(nil)).To(BeNil())
	})

	It("uses the wrapped error's text as the status message", func() {
		Expect(status.Convert(toStatus(InvalidConfig(e))).Message()).To(Equal("boom"))
	})

	It("keeps the helpers working through wrapping", func() {
		Expect(IsPermissionDenied(fmt.Errorf("ctx: %w", PermissionDenied(e)))).To(BeTrue())
		Expect(IsInvalidConfig(fmt.Errorf("ctx: %w", InvalidConfig(e)))).To(BeTrue())
		Expect(IsUnavailable(fmt.Errorf("ctx: %w", Unavailable(e)))).To(BeTrue())
		Expect(IsPermissionDenied(InvalidConfig(e))).To(BeFalse())
		Expect(IsUnavailable(e)).To(BeFalse())
		Expect(errors.Is(InvalidConfig(e), e)).To(BeTrue())
	})

	It("returns nil from a helper given nil", func() {
		Expect(InvalidConfig(nil)).To(BeNil())
		Expect(PermissionDenied(nil)).To(BeNil())
		Expect(Unavailable(nil)).To(BeNil())
	})

	DescribeTable("authorizeToStatus maps Authorize errors to gRPC codes",
		func(err error, code codes.Code) {
			s := status.Convert(authorizeToStatus(err))
			Expect(s.Code()).To(Equal(code))
			Expect(s.Message()).To(Equal(err.Error()))
		},
		Entry("plain error", errors.New("x"), codes.PermissionDenied),
		Entry("unavailable", Unavailable(e), codes.Unavailable),
		Entry("invalid config", InvalidConfig(e), codes.InvalidArgument),
		Entry("permission denied", PermissionDenied(e), codes.PermissionDenied),
	)

	It("authorizeToStatus returns nil for nil", func() {
		Expect(authorizeToStatus(nil)).To(BeNil())
	})
})

var _ = Describe("validateCredential", func() {
	now := time.Now()
	cert, key := []byte("cert"), []byte("key")

	DescribeTable("rejects invalid credentials",
		func(c Credential) {
			Expect(validateCredential(c, now)).To(HaveOccurred())
		},
		Entry("no token and no certificate", Credential{}),
		Entry("token and certificate", Credential{Token: "t", ClientCertPEM: cert, ClientKeyPEM: key}),
		Entry("certificate without key", Credential{ClientCertPEM: cert}),
		Entry("key without certificate", Credential{ClientKeyPEM: key}),
		Entry("expired", Credential{Token: "t", Expiration: now.Add(-time.Second)}),
		Entry("expires exactly now", Credential{Token: "t", Expiration: now}),
	)

	DescribeTable("accepts valid credentials",
		func(c Credential) {
			Expect(validateCredential(c, now)).To(Succeed())
		},
		Entry("token with zero expiry", Credential{Token: "t"}),
		Entry("token with future expiry", Credential{Token: "t", Expiration: now.Add(time.Hour)}),
		Entry("certificate and key", Credential{ClientCertPEM: cert, ClientKeyPEM: key}),
	)
})
