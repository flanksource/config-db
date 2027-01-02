package scrapers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/flanksource/commons/logger"
	"github.com/flanksource/config-db/api"
	v1 "github.com/flanksource/config-db/api/v1"
	dutycontext "github.com/flanksource/duty/context"
	"github.com/flanksource/duty/tests/setup"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	// +kubebuilder:scaffold:imports
)

func TestRunScrapers(t *testing.T) {
	serveIfPlugin()
	RegisterFailHandler(Fail)
	RunSpecs(t, "Scrapers Suite")
}

var (
	DefaultContext dutycontext.Context
	ctx            api.ScrapeContext
)

var _ = BeforeSuite(func() {

	DefaultContext = setup.BeforeSuiteFn().WithDBLogLevel("trace")
	ctx = api.NewScrapeContext(DefaultContext)

	if err := os.Chdir(".."); err != nil {
		Fail(err.Error())
	}

	setupTestK8s()
})

var _ = AfterSuite(func() {
	setup.AfterSuiteFn()
	if err := testEnv.Stop(); err != nil {
		logger.Errorf("Error stopping test environment: %v", err)
	}
})

var (
	cfg            *rest.Config
	k8sClient      client.Client
	testEnv        *envtest.Environment
	kubeConfigPath string
)

func setupTestK8s() {
	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		BinaryAssetsDirectory: ".bin",
		CRDDirectoryPaths:     []string{filepath.Join("chart", "crds")},
	}

	var err error
	cfg, err = testEnv.Start()
	Expect(err).ToNot(HaveOccurred())
	Expect(cfg).ToNot(BeNil())

	err = v1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	// +kubebuilder:scaffold:scheme
	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).ToNot(HaveOccurred())
	Expect(k8sClient).ToNot(BeNil())

	kubeConfigPath, err = createKubeconfigFileForRestConfig(*cfg)
	Expect(err).ToNot(HaveOccurred())
}

func createKubeconfigFileForRestConfig(restConfig rest.Config) (string, error) {
	clusters := make(map[string]*clientcmdapi.Cluster)
	clusters["default-cluster"] = &clientcmdapi.Cluster{
		Server:                   restConfig.Host,
		CertificateAuthorityData: restConfig.CAData,
	}
	contexts := make(map[string]*clientcmdapi.Context)
	contexts["default-context"] = &clientcmdapi.Context{
		Cluster:  "default-cluster",
		AuthInfo: "default-user",
	}
	authinfos := make(map[string]*clientcmdapi.AuthInfo)
	authinfos["default-user"] = &clientcmdapi.AuthInfo{
		ClientCertificateData: restConfig.CertData,
		ClientKeyData:         restConfig.KeyData,
	}
	clientConfig := clientcmdapi.Config{
		Kind:           "Config",
		APIVersion:     "v1",
		Clusters:       clusters,
		Contexts:       contexts,
		CurrentContext: "default-context",
		AuthInfos:      authinfos,
	}
	kubeConfigFile, err := os.CreateTemp("", "kubeconfig-*")
	if err != nil {
		return "", err
	}
	_ = clientcmd.WriteToFile(clientConfig, kubeConfigFile.Name())
	return kubeConfigFile.Name(), nil
}
