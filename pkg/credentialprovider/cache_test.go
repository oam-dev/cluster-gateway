package credentialprovider

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("cacheKey", func() {
	It("does not let one part's text run into the next", func() {
		config := []byte(`{"clusterName":"spoke"}`)
		keys := []string{
			cacheKey("aws/prod", "spoke", config),
			cacheKey("aws", "prod/spoke", config),
			cacheKey("aws", "prod", []byte(`spoke/{"clusterName":"spoke"}`)),
			cacheKey("aws", "prod/spoke/", config),
			cacheKey("ab", "c", config),
			cacheKey("a", "bc", config),
		}

		Expect(keys).To(HaveLen(6))
		for i := range keys {
			for j := range keys {
				if i != j {
					Expect(keys[i]).NotTo(Equal(keys[j]), "keys %d and %d", i, j)
				}
			}
		}
	})

	It("does not put the names or the config in the key", func() {
		key := cacheKey("aws", "prod-cluster", []byte(`{"externalId":"s3cr3t"}`))

		Expect(key).NotTo(ContainSubstring("prod-cluster"))
		Expect(key).NotTo(ContainSubstring("s3cr3t"))
	})
})
