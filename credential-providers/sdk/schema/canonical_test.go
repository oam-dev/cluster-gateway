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
	)
})
