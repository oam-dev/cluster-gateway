package schema

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Canonicalize", func() {
	It("sorts keys at every level", func() {
		out, err := Canonicalize([]byte(`{"b":1,"a":{"d":2,"c":3}}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(out)).To(Equal(`{"a":{"c":3,"d":2},"b":1}`))
	})

	It("ignores whitespace differences", func() {
		a, err := Canonicalize([]byte(`{"b":1,"a":{"d":2,"c":3}}`))
		Expect(err).NotTo(HaveOccurred())
		b, err := Canonicalize([]byte("{ \"b\" : 1,\n  \"a\" : { \"d\": 2, \"c\": 3 } }\n"))
		Expect(err).NotTo(HaveOccurred())
		Expect(b).To(Equal(a))
	})

	It("keeps large integers exact", func() {
		out, err := Canonicalize([]byte(`{"n":123456789012345678901}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(out)).To(Equal(`{"n":123456789012345678901}`))
	})

	DescribeTable("rejects invalid JSON",
		func(in string) {
			_, err := Canonicalize([]byte(in))
			Expect(err).To(HaveOccurred())
		},
		Entry("garbage", `not json`),
		Entry("empty", ``),
		Entry("trailing data", `{"a":1} {"b":2}`),
		Entry("duplicate key", `{"roleArn":"a","roleArn":"b"}`),
		Entry("duplicate key in a nested object", `{"a":{"b":1,"b":2}}`),
		Entry("duplicate key in an object inside an array", `{"a":[{"b":1},{"c":1,"c":2}]}`),
		Entry("a missing comma in an array", `[1 2]`),
		Entry("a lone comma in an array", `[,]`),
		Entry("a missing comma in a nested array", `{"a":[1 2]}`),
		Entry("a missing comma between object members", `{"a":1 "b":2}`),
	)

	It("accepts the same key in different objects", func() {
		out, err := Canonicalize([]byte(`{"a":{"x":1},"b":{"x":2},"c":[{"x":3},{"x":4}]}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(out)).To(Equal(`{"a":{"x":1},"b":{"x":2},"c":[{"x":3},{"x":4}]}`))
	})
})
