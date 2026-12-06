package credentialprovider

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("Error", func() {
	It("names the reason, the provider and the message", func() {
		err := &Error{Reason: ReasonConfigInvalid, Provider: "aws", Message: "region is required"}
		Expect(err.Error()).To(Equal("ConfigInvalid: provider aws: region is required"))
	})

	DescribeTable("Status",
		func(reason Reason, code int32, statusReason metav1.StatusReason, retryAfter int32) {
			err := &Error{Reason: reason, Provider: "aws", Message: "something happened"}

			status := err.Status()

			Expect(status.Status).To(Equal(metav1.StatusFailure))
			Expect(status.Code).To(Equal(code))
			Expect(status.Reason).To(Equal(statusReason))
			Expect(status.Message).To(Equal(err.Error()))
			Expect(status.Details).NotTo(BeNil())
			Expect(status.Details.RetryAfterSeconds).To(Equal(retryAfter))
			Expect(status.Details.Causes).To(Equal([]metav1.StatusCause{{
				Type:    metav1.CauseType(reason),
				Message: "something happened",
			}}))
		},
		Entry("FeatureDisabled", ReasonFeatureDisabled, int32(http.StatusServiceUnavailable), metav1.StatusReasonServiceUnavailable, int32(0)),
		Entry("ProviderNotRegistered", ReasonProviderNotRegistered, int32(http.StatusServiceUnavailable), metav1.StatusReasonServiceUnavailable, int32(0)),
		Entry("ProviderIncompatible", ReasonProviderIncompatible, int32(http.StatusServiceUnavailable), metav1.StatusReasonServiceUnavailable, int32(0)),
		Entry("ProviderUnavailable", ReasonProviderUnavailable, int32(http.StatusServiceUnavailable), metav1.StatusReasonServiceUnavailable, int32(5)),
		Entry("AccessDenied", ReasonAccessDenied, int32(http.StatusForbidden), metav1.StatusReasonForbidden, int32(0)),
		Entry("ConfigInvalid", ReasonConfigInvalid, int32(http.StatusServiceUnavailable), metav1.StatusReasonServiceUnavailable, int32(0)),
		Entry("CAMismatch", ReasonCAMismatch, int32(http.StatusServiceUnavailable), metav1.StatusReasonServiceUnavailable, int32(0)),
	)

	It("uses the retry hint of a ProviderUnavailable error", func() {
		err := &Error{Reason: ReasonProviderUnavailable, Provider: "aws", Message: "the CA bundle changed", RetryAfterSeconds: 1}

		Expect(err.Status().Details.RetryAfterSeconds).To(Equal(int32(1)))
	})
})
