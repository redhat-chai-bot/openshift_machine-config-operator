package certrotationcontroller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	machinev1beta1 "github.com/openshift/api/machine/v1beta1"
	mcfgv1 "github.com/openshift/api/machineconfiguration/v1"
	ctrlcommon "github.com/openshift/machine-config-operator/pkg/controller/common"
	"github.com/openshift/machine-config-operator/pkg/controller/common/machinemanagement"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	arov1alpha1 "github.com/Azure/ARO-RP/pkg/operator/apis/aro.openshift.io/v1alpha1"
)

func getGoodMAOSecret(name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ctrlcommon.MachineAPINamespace,
		},
		Data: map[string][]byte{"disableTemplating": []byte("true"), "userData": []byte(`{"ignition":{"config":{"merge":[{"source":"https://test-cluster-api:22623/config/worker"}]},"security":{"tls":{"certificateAuthorities":[{"source":"data:text/plain;charset=utf-8;base64,LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tClJPT1QgQ0EgREFUQQotLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tCg=="}]}},"version":"3.2.0"}}`)},
	}
}

// getGoodCAPISecret returns a Cluster API user-data secret, as synced by cluster-capi-operator from
// the Machine API user-data secret of the same name.
func getGoodCAPISecret(name string) *corev1.Secret {
	maoSecret := getGoodMAOSecret(name)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ctrlcommon.ClusterAPINamespace,
		},
		Data: map[string][]byte{
			ctrlcommon.CAPIUserDataKey:       maoSecret.Data[ctrlcommon.UserDataKey],
			ctrlcommon.CAPIUserDataFormatKey: []byte(ctrlcommon.CAPIUserDataFormatIgnition),
		},
	}
}

// getCAPIKubeconfigSecret returns a Cluster API kubeconfig secret, which uses the same data key as the
// Cluster API user-data secrets but is not one.
func getCAPIKubeconfigSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-kubeconfig",
			Namespace: ctrlcommon.ClusterAPINamespace,
		},
		Type: "cluster.x-k8s.io/secret",
		Data: map[string][]byte{ctrlcommon.CAPIUserDataKey: []byte("apiVersion: v1\nkind: Config\n")},
	}
}

func getBadMAOSecret(name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ctrlcommon.MachineAPINamespace,
		},
		Data: map[string][]byte{"disableTemplating": []byte("true"), "userData": []byte(`bad data`)},
	}
}

func getMachineSet(name string) *machinev1beta1.MachineSet {
	return &machinev1beta1.MachineSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ctrlcommon.MachineAPINamespace,
		},
	}
}

func getCAPIResource(kind, name, namespace string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(clusterv1.GroupVersion.String())
	obj.SetKind(kind)
	obj.SetName(name)
	obj.SetNamespace(namespace)
	return obj
}

func getCAPIMachineSet(name string) *unstructured.Unstructured {
	return getCAPIResource("MachineSet", name, ctrlcommon.ClusterAPINamespace)
}

func getCAPIMachineDeployment(name string) *unstructured.Unstructured {
	return getCAPIResource("MachineDeployment", name, ctrlcommon.ClusterAPINamespace)
}

// newFakeDynamicClient returns a fake dynamic client that can list the Cluster API resources
// checked by machinemanagement.HasFunctionalClusterAPI.
func newFakeDynamicClient(objects ...runtime.Object) *fakedynamic.FakeDynamicClient {
	return fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			machinemanagement.ClusterAPIMachineSetGVR:        "MachineSetList",
			machinemanagement.ClusterAPIMachineDeploymentGVR: "MachineDeploymentList",
		},
		objects...)
}

func TestIsUserDataSecret(t *testing.T) {
	managedSecret := getGoodMAOSecret("worker-user-data-managed")
	managedSecret.Labels = map[string]string{ctrlcommon.MachineConfigServerCAManagedByConfigMapKey: ""}

	cloudConfigCAPISecret := getGoodCAPISecret("cloud-config-user-data")
	cloudConfigCAPISecret.Data[ctrlcommon.CAPIUserDataFormatKey] = []byte("cloud-config")

	noFormatCAPISecret := getGoodCAPISecret("no-format-user-data")
	delete(noFormatCAPISecret.Data, ctrlcommon.CAPIUserDataFormatKey)

	// Secrets that hold an ignition stub under the key used by the other API
	mapiStyleCAPISecret := getGoodMAOSecret("worker-user-data")
	mapiStyleCAPISecret.Namespace = ctrlcommon.ClusterAPINamespace
	capiStyleMAOSecret := getGoodCAPISecret("worker-user-data")
	capiStyleMAOSecret.Namespace = ctrlcommon.MachineAPINamespace

	otherNamespaceSecret := getGoodMAOSecret("worker-user-data")
	otherNamespaceSecret.Namespace = ctrlcommon.MCONamespace

	notAnIgnitionObject := getGoodMAOSecret("worker-user-data")
	notAnIgnitionObject.Data[ctrlcommon.UserDataKey] = []byte(`["not","an","object"]`)

	tests := []struct {
		name     string
		secret   *corev1.Secret
		expected bool
	}{
		{name: "Machine API user-data secret", secret: getGoodMAOSecret("worker-user-data"), expected: true},
		{name: "Machine API managed user-data secret", secret: managedSecret, expected: false},
		{name: "Machine API secret with invalid user data", secret: getBadMAOSecret("worker-user-data"), expected: false},
		{name: "Machine API secret with non-object user data", secret: notAnIgnitionObject, expected: false},
		{name: "Machine API secret with the Cluster API data key", secret: capiStyleMAOSecret, expected: false},
		{name: "Cluster API user-data secret", secret: getGoodCAPISecret("worker-user-data"), expected: true},
		{name: "Cluster API kubeconfig secret", secret: getCAPIKubeconfigSecret(), expected: false},
		{name: "Cluster API cloud-config bootstrap secret", secret: cloudConfigCAPISecret, expected: false},
		{name: "Cluster API secret without a format", secret: noFormatCAPISecret, expected: false},
		{name: "Cluster API secret with the Machine API data key", secret: mapiStyleCAPISecret, expected: false},
		{name: "user-data secret in another namespace", secret: otherNamespaceSecret, expected: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, test.expected, isUserDataSecret(*test.secret))
		})
	}
}

func getAROCluster(apiIntIP string) *arov1alpha1.Cluster {
	return &arov1alpha1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Spec: arov1alpha1.ClusterSpec{
			APIIntIP: apiIntIP,
		},
	}
}

func getIRIClusterResource() *mcfgv1.InternalReleaseImage {
	return &mcfgv1.InternalReleaseImage{
		ObjectMeta: metav1.ObjectMeta{
			Name: ctrlcommon.InternalReleaseImageInstanceName,
		},
	}
}

// createIRISecret creates an empty IRI TLS secret, simulating what the IRI controller
// would create during cluster bootstrap.
func (f *fixture) createIRISecret(t *testing.T) {
	t.Helper()
	_, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Create(context.TODO(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ctrlcommon.InternalReleaseImageTLSSecretName,
			Namespace: ctrlcommon.MCONamespace,
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       {},
			corev1.TLSPrivateKeyKey: {},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
}
