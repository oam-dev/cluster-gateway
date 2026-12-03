package schema

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const awsSchema = `{"type":"object","additionalProperties":false,
 "required":["clusterName","region","roleArn","externalId"],
 "properties":{
   "clusterName":{"type":"string","minLength":1},
   "region":{"type":"string","minLength":1},
   "roleArn":{"type":"string","pattern":"^arn:aws[a-z-]*:iam::[0-9]{12}:role/.+$"},
   "externalId":{"type":"string","minLength":1},
   "accountRoleArn":{"type":"string","pattern":"^arn:aws[a-z-]*:iam::[0-9]{12}:role/.+$"},
   "identity":{"type":"string","enum":["podIdentity","irsa"]}},
 "x-kubernetes-validations":[]}`

const celSchema = `{"type":"object",
 "properties":{"region":{"type":"string"}},
 "x-kubernetes-validations":[{"rule":"self.region != 'us-gov-west-1'","message":"region not allowed"}]}`

const validConfig = `{"clusterName":"c1","region":"us-east-1","roleArn":"arn:aws:iam::123456789012:role/r","externalId":"x"}`

var _ = Describe("Validator", func() {
	var v *Validator

	BeforeEach(func() {
		var err error
		v, err = Compile([]byte(awsSchema))
		Expect(err).NotTo(HaveOccurred())
	})

	It("accepts a config with the four required keys", func() {
		Expect(v.Validate([]byte(validConfig))).To(Succeed())
	})

	It("names the missing required key", func() {
		err := v.Validate([]byte(`{"clusterName":"c1","roleArn":"arn:aws:iam::123456789012:role/r","externalId":"x"}`))
		Expect(err).To(MatchError(ContainSubstring("region")))
	})

	DescribeTable("rejects invalid configs",
		func(config string) {
			Expect(v.Validate([]byte(config))).NotTo(Succeed())
		},
		Entry("roleArn not an ARN", `{"clusterName":"c1","region":"us-east-1","roleArn":"not-an-arn","externalId":"x"}`),
		Entry("unknown key", `{"clusterName":"c1","region":"us-east-1","roleArn":"arn:aws:iam::123456789012:role/r","externalId":"x","foo":"bar"}`),
		Entry("identity outside the enum", `{"clusterName":"c1","region":"us-east-1","roleArn":"arn:aws:iam::123456789012:role/r","externalId":"x","identity":"other"}`),
		Entry("empty bytes", ``),
		Entry("not JSON", `not json`),
		Entry("a JSON array", `[1,2]`),
		Entry("JSON null", `null`),
	)

	Context("with a CEL rule", func() {
		BeforeEach(func() {
			var err error
			v, err = Compile([]byte(celSchema))
			Expect(err).NotTo(HaveOccurred())
		})

		It("rejects the forbidden region with the rule message", func() {
			Expect(v.Validate([]byte(`{"region":"us-gov-west-1"}`))).To(MatchError(ContainSubstring("region not allowed")))
		})

		It("accepts another region", func() {
			Expect(v.Validate([]byte(`{"region":"us-east-1"}`))).To(Succeed())
		})

		It("rejects a non-object without panicking", func() {
			Expect(v.Validate([]byte(`[1,2]`))).NotTo(Succeed())
		})
	})

	DescribeTable("Compile rejects bad schemas",
		func(schema string) {
			_, err := Compile([]byte(schema))
			Expect(err).To(HaveOccurred())
		},
		Entry("not JSON", `not json`),
		Entry("root type is not object", `{"type":"string"}`),
		Entry("CEL rule does not compile", `{"type":"object","properties":{"region":{"type":"string"}},"x-kubernetes-validations":[{"rule":"self.("}]}`),
		Entry("nested CEL rule does not compile", `{"type":"object","properties":{"region":{"type":"string","x-kubernetes-validations":[{"rule":"self.("}]}}}`),
		Entry("root CEL rule uses a resource-root field", `{"type":"object","properties":{"region":{"type":"string"}},"x-kubernetes-validations":[{"rule":"!has(self.kind)"}]}`),
		Entry("CEL rule inside allOf", `{"type":"object","properties":{"region":{"type":"string"}},"allOf":[{"x-kubernetes-validations":[{"rule":"false","message":"never"}]}]}`),
		Entry("CEL rule inside anyOf", `{"type":"object","properties":{"region":{"type":"string"}},"anyOf":[{"x-kubernetes-validations":[{"rule":"false"}]}]}`),
		Entry("CEL rule inside oneOf", `{"type":"object","properties":{"region":{"type":"string"}},"oneOf":[{"x-kubernetes-validations":[{"rule":"false"}]}]}`),
		Entry("CEL rule inside not", `{"type":"object","properties":{"region":{"type":"string"}},"not":{"x-kubernetes-validations":[{"rule":"false"}]}}`),
		Entry("CEL rule nested under allOf properties", `{"type":"object","properties":{"region":{"type":"string"}},"allOf":[{"properties":{"region":{"x-kubernetes-validations":[{"rule":"false"}]}}}]}`),
		Entry("CEL rule inside allOf of a property", `{"type":"object","properties":{"region":{"type":"string","allOf":[{"x-kubernetes-validations":[{"rule":"false"}]}]}}}`),
	)
})
