package singleton

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/server"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	corev1informer "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	corev1lister "k8s.io/client-go/listers/core/v1"
	clientgorest "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	ocmclient "open-cluster-management.io/api/client/cluster/clientset/versioned"
	clusterinformers "open-cluster-management.io/api/client/cluster/informers/externalversions"
	clusterv1Lister "open-cluster-management.io/api/client/cluster/listers/cluster/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerruntimeconfig "sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
	"github.com/oam-dev/cluster-gateway/pkg/config"
	"github.com/oam-dev/cluster-gateway/pkg/credentialprovider"
	"github.com/oam-dev/cluster-gateway/pkg/featuregates"
	"github.com/oam-dev/cluster-gateway/pkg/util/cert"
	clusterutil "github.com/oam-dev/cluster-gateway/pkg/util/cluster"
	"github.com/oam-dev/cluster-gateway/pkg/util/loopback"
	"github.com/oam-dev/cluster-gateway/pkg/util/scheme"
)

var kubeClient kubernetes.Interface
var ocmClient ocmclient.Interface
var ctrlClient client.Client

var secretInformer cache.SharedIndexInformer
var secretLister corev1lister.SecretLister

var secretControl cert.SecretControl

var clusterInformer cache.SharedIndexInformer
var clusterLister clusterv1Lister.ManagedClusterLister
var clusterControl clusterutil.OCMClusterControl

var credentialResolver *credentialprovider.Resolver

// GetCredentialResolver returns the resolver for Provider clusters, nil before the post-start hook ran.
func GetCredentialResolver() *credentialprovider.Resolver {
	return credentialResolver
}

// SetCredentialResolver is for test only
func SetCredentialResolver(r *credentialprovider.Resolver) {
	credentialResolver = r
}

func GetSecretControl() cert.SecretControl {
	return secretControl
}

func GetOCMClient() ocmclient.Interface {
	return ocmClient
}

func GetKubeClient() kubernetes.Interface {
	return kubeClient
}

func GetCtrlClient() client.Client {
	return ctrlClient
}

func SetCtrlClient(cli client.Client) {
	ctrlClient = cli
}

func InitLoopbackClient(ctx server.PostStartHookContext) error {
	var err error
	cfg := loopback.GetLoopbackMasterClientConfig()
	if cfg == nil {
		if cfg, err = controllerruntimeconfig.GetConfig(); err != nil {
			return err
		}
	}
	copiedCfg := clientgorest.CopyConfig(cfg)
	copiedCfg.RateLimiter = nil
	kubeClient, err = kubernetes.NewForConfig(copiedCfg)
	if err != nil {
		return err
	}
	ocmClient, err = ocmclient.NewForConfig(copiedCfg)
	if err != nil {
		return err
	}
	ctrlClient, err = client.New(copiedCfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		return err
	}
	if utilfeature.DefaultMutableFeatureGate.Enabled(featuregates.SecretCache) {
		if err := setInformer(kubeClient, ctx.Done()); err != nil {
			return err
		}
		secretControl = cert.NewCachedSecretControl(config.SecretNamespace, secretLister)
	}
	if secretControl == nil {
		secretControl = cert.NewDirectApiSecretControl(config.SecretNamespace, kubeClient)
	}
	credentialResolver = credentialprovider.New(credentialprovider.Options{
		Enabled: func() bool {
			return utilfeature.DefaultMutableFeatureGate.Enabled(featuregates.ClusterCredentialProviders)
		},
		Secrets:  listRegistrations,
		Client:   kubeClient,
		Identity: credentialprovider.MountedIdentity,
	})

	if utilfeature.DefaultMutableFeatureGate.Enabled(featuregates.OCMClusterCache) {
		installed, err := clusterutil.IsOCMManagedClusterInstalled(ocmClient)
		if err != nil {
			klog.Error(err)
		} else if !installed {
			klog.Infof("OCM ManagedCluster CRD not installed, skip bootstrapping informer for OCM ManagedCluster")
		} else if err := setOCMClusterInformer(ocmClient, ctx.Done()); err != nil {
			return err
		} else {
			clusterControl = clusterutil.NewCacheOCMClusterControl(clusterLister)
		}
	}
	if clusterControl == nil {
		clusterControl = clusterutil.NewDirectOCMClusterControl(ocmClient)
	}

	return nil
}

// listRegistrations lists the provider's registration Secrets in the secret namespace, through the Secret
// informer when the SecretCache gate is on and the API otherwise.
func listRegistrations(ctx context.Context, provider string) ([]*corev1.Secret, error) {
	selector := labels.SelectorFromSet(labels.Set{registration.LabelProvider: provider})
	if secretLister != nil {
		return secretLister.Secrets(config.SecretNamespace).List(selector)
	}
	l, err := kubeClient.CoreV1().Secrets(config.SecretNamespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return nil, err
	}
	out := make([]*corev1.Secret, 0, len(l.Items))
	for i := range l.Items {
		out = append(out, &l.Items[i])
	}
	return out, nil
}

func setInformer(k kubernetes.Interface, stopCh <-chan struct{}) error {
	secretInformer = corev1informer.NewSecretInformer(k, config.SecretNamespace, 0, cache.Indexers{
		cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
	})
	secretLister = corev1lister.NewSecretLister(secretInformer.GetIndexer())
	go secretInformer.Run(stopCh)
	return wait.PollImmediateUntil(time.Second, func() (done bool, err error) {
		return secretInformer.HasSynced(), nil
	}, stopCh)
}

// SetSecretControl is for test only
func SetSecretControl(ctrl cert.SecretControl) {
	secretControl = ctrl
}

// SetOCMClient is for test only
func SetOCMClient(c ocmclient.Interface) {
	ocmClient = c
}

// SetKubeClient is for test only
func SetKubeClient(k kubernetes.Interface) {
	kubeClient = k
}

func setOCMClusterInformer(c ocmclient.Interface, stopCh <-chan struct{}) error {
	ocmClusterInformers := clusterinformers.NewSharedInformerFactory(c, 0)
	clusterInformer = ocmClusterInformers.Cluster().V1().ManagedClusters().Informer()
	clusterLister = ocmClusterInformers.Cluster().V1().ManagedClusters().Lister()
	go clusterInformer.Run(stopCh)
	return wait.PollImmediateUntil(time.Second, func() (done bool, err error) {
		return clusterInformer.HasSynced(), nil
	}, stopCh)
}

func GetClusterControl() clusterutil.OCMClusterControl {
	return clusterControl
}
