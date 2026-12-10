package credentialproviders_test

import (
	"os/exec"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const sdkPath = "github.com/oam-dev/cluster-gateway/credential-providers/sdk"

func goList(args ...string) []string {
	GinkgoHelper()
	out, err := exec.Command("go", append([]string{"list"}, args...)...).Output()
	Expect(err).NotTo(HaveOccurred(), "go list: %s", out)
	return strings.Split(strings.TrimSpace(string(out)), "\n")
}

var _ = Describe("module dependencies", func() {
	It("has no cloud SDK in the module's dependency graph, test imports included", func() {
		clouds := []string{
			"github.com/aws/", "cloud.google.com/", "google.golang.org/api/", "github.com/Azure/",
			"github.com/aliyun/", "github.com/alibabacloud-go/", "github.com/tencentcloud/",
			"github.com/oracle/oci-go-sdk", "github.com/IBM/", "github.com/huaweicloud/",
		}
		for _, dep := range goList("-deps", "-test", "./...") {
			for _, cloud := range clouds {
				Expect(dep).NotTo(ContainSubstring(cloud))
			}
		}
	})

	It("keeps the toolkit packages independent of sdk and of each other", func() {
		lines := goList("-f", `{{.ImportPath}} {{join .Imports " "}}`,
			"./sdk/auth", "./sdk/schema", "./sdk/cache", "./sdk/leader", "./sdk/registration", "./sdk/servingcert")
		Expect(lines).To(HaveLen(6))
		for _, line := range lines {
			fields := strings.Fields(line)
			for _, imp := range fields[1:] {
				Expect(imp == sdkPath || strings.HasPrefix(imp, sdkPath+"/")).
					To(BeFalse(), "%s imports %s", fields[0], imp)
			}
		}
	})
})
