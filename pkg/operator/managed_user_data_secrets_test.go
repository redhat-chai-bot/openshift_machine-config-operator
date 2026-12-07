package operator

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	mcfgv1 "github.com/openshift/api/machineconfiguration/v1"
	fakeclientmachineconfigv1 "github.com/openshift/client-go/machineconfiguration/clientset/versioned/fake"
	mcfginformers "github.com/openshift/client-go/machineconfiguration/informers/externalversions"
	"github.com/openshift/library-go/pkg/operator/events"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/clock"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	ctrlcommon "github.com/openshift/machine-config-operator/pkg/controller/common"
	"github.com/openshift/machine-config-operator/pkg/controller/common/machinemanagement"
)

// pointerConfigTemplate is a pointer config as rendered by syncRenderConfig, trusting the given CA source.
func pointerConfigTemplate(caSource string) string {
	return `{"ignition":{"config":{"merge":[{"source":"https://api-int.example.com:22623/config/{{.Role}}"}]},` +
		`"security":{"tls":{"certificateAuthorities":[{"source":"` + caSource + `"}]}},"version":"3.5.0"}}`
}

func newCAPIMachineSet(name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(clusterv1.GroupVersion.String())
	obj.SetKind("MachineSet")
	obj.SetName(name)
	obj.SetNamespace(ctrlcommon.ClusterAPINamespace)
	return obj
}

type managedUserDataSecretsFixture struct {
	kubeClient    *fake.Clientset
	dynamicClient *fakedynamic.FakeDynamicClient
	operator      *Operator
	pools         []*mcfgv1.MachineConfigPool
}

// newManagedUserDataSecretsFixture returns an operator for a cluster with the master, worker and a
// custom infra pool, and the given Cluster API objects.
func newManagedUserDataSecretsFixture(t *testing.T, capiObjects ...runtime.Object) *managedUserDataSecretsFixture {
	t.Helper()
	f := &managedUserDataSecretsFixture{
		kubeClient: fake.NewSimpleClientset(),
		dynamicClient: fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{
				machinemanagement.ClusterAPIMachineSetGVR:        "MachineSetList",
				machinemanagement.ClusterAPIMachineDeploymentGVR: "MachineDeploymentList",
			},
			capiObjects...),
	}

	mcpInformer := mcfginformers.NewSharedInformerFactory(fakeclientmachineconfigv1.NewSimpleClientset(), 0).Machineconfiguration().V1().MachineConfigPools()
	for _, name := range []string{"master", "worker", "infra"} {
		pool := &mcfgv1.MachineConfigPool{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name + "-uid")}}
		require.NoError(t, mcpInformer.Informer().GetIndexer().Add(pool))
		f.pools = append(f.pools, pool)
	}

	f.operator = &Operator{
		kubeClient:    f.kubeClient,
		dynamicClient: f.dynamicClient,
		mcpLister:     mcpInformer.Lister(),
		libgoRecorder: events.NewInMemoryRecorder("test", clock.RealClock{}),
	}
	return f
}

func (f *managedUserDataSecretsFixture) sync(t *testing.T, caSource string) {
	t.Helper()
	require.NoError(t, f.operator.syncManagedUserDataSecrets(&renderConfig{PointerConfig: pointerConfigTemplate(caSource)}))
}

func (f *managedUserDataSecretsFixture) getSecret(t *testing.T, namespace, name string) *corev1.Secret {
	t.Helper()
	secret, err := f.kubeClient.CoreV1().Secrets(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return secret
}

// verifyCAPISecrets checks that every pool has a Cluster API managed user-data secret that matches its
// Machine API counterpart.
func (f *managedUserDataSecretsFixture) verifyCAPISecrets(t *testing.T, caSource string) {
	t.Helper()
	for _, pool := range f.pools {
		name := pool.Name + "-user-data-managed"
		mapiSecret := f.getSecret(t, ctrlcommon.MachineAPINamespace, name)
		capiSecret := f.getSecret(t, ctrlcommon.ClusterAPINamespace, name)

		userData := string(capiSecret.Data[ctrlcommon.CAPIUserDataKey])
		require.Equal(t, string(mapiSecret.Data[ctrlcommon.UserDataKey]), userData, "%s should hold the same ignition config as its Machine API counterpart", name)
		require.Contains(t, userData, "https://api-int.example.com:22623/config/"+pool.Name)
		require.Contains(t, userData, caSource)
		require.Equal(t, map[string][]byte{
			ctrlcommon.CAPIUserDataKey:       []byte(userData),
			ctrlcommon.CAPIUserDataFormatKey: []byte(ctrlcommon.CAPIUserDataFormatIgnition),
		}, capiSecret.Data, "%s should only hold the Cluster API bootstrap data keys", name)

		require.Equal(t, mapiSecret.Type, capiSecret.Type)
		require.Contains(t, capiSecret.Labels, ctrlcommon.MachineConfigServerCAManagedByConfigMapKey, "%s should be skipped by the cert rotation controller", name)
		require.Equal(t, []metav1.OwnerReference{{
			APIVersion: mcfgv1.GroupVersion.String(),
			Kind:       "MachineConfigPool",
			Name:       pool.Name,
			UID:        pool.UID,
		}}, capiSecret.OwnerReferences, "%s should be garbage collected with its pool", name)
	}
}

func (f *managedUserDataSecretsFixture) verifyNoCAPISecrets(t *testing.T) {
	t.Helper()
	secrets, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.ClusterAPINamespace).List(context.TODO(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, secrets.Items)
	for _, pool := range f.pools {
		// The Machine API secrets are always applied
		f.getSecret(t, ctrlcommon.MachineAPINamespace, pool.Name+"-user-data-managed")
	}
}

const (
	testCASource    = "data:text/plain;charset=utf-8;base64,Q0EgMQo="
	rotatedCASource = "data:text/plain;charset=utf-8;base64,Q0EgMgo="
)

func TestSyncManagedUserDataSecrets(t *testing.T) {
	t.Run("secrets are created in the Cluster API namespace for every pool when Cluster API MachineSets exist", func(t *testing.T) {
		t.Parallel()
		f := newManagedUserDataSecretsFixture(t, newCAPIMachineSet("worker-a"))
		f.sync(t, testCASource)
		f.verifyCAPISecrets(t, testCASource)
	})

	t.Run("secrets are not created in the Cluster API namespace without Cluster API MachineSets", func(t *testing.T) {
		t.Parallel()
		f := newManagedUserDataSecretsFixture(t)
		f.sync(t, testCASource)
		f.verifyNoCAPISecrets(t)
	})

	t.Run("missing Cluster API CRDs are not an error", func(t *testing.T) {
		t.Parallel()
		f := newManagedUserDataSecretsFixture(t)
		f.dynamicClient.PrependReactor("list", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, k8serrors.NewNotFound(action.GetResource().GroupResource(), "")
		})
		f.sync(t, testCASource)
		f.verifyNoCAPISecrets(t)
	})

	t.Run("secrets are created once Cluster API MachineSets appear", func(t *testing.T) {
		t.Parallel()
		f := newManagedUserDataSecretsFixture(t)
		f.sync(t, testCASource)
		f.verifyNoCAPISecrets(t)

		_, err := f.dynamicClient.Resource(machinemanagement.ClusterAPIMachineSetGVR).Namespace(ctrlcommon.ClusterAPINamespace).
			Create(context.TODO(), newCAPIMachineSet("worker-a"), metav1.CreateOptions{})
		require.NoError(t, err)
		f.sync(t, testCASource)
		f.verifyCAPISecrets(t, testCASource)
	})

	t.Run("secrets follow the MCS CA bundle", func(t *testing.T) {
		t.Parallel()
		f := newManagedUserDataSecretsFixture(t, newCAPIMachineSet("worker-a"))
		f.sync(t, testCASource)
		f.verifyCAPISecrets(t, testCASource)

		f.sync(t, rotatedCASource)
		f.verifyCAPISecrets(t, rotatedCASource)
		for _, pool := range f.pools {
			capiSecret := f.getSecret(t, ctrlcommon.ClusterAPINamespace, pool.Name+"-user-data-managed")
			require.False(t, strings.Contains(string(capiSecret.Data[ctrlcommon.CAPIUserDataKey]), testCASource), "the previous CA should no longer be trusted")
		}
	})

	t.Run("secrets modified in the Cluster API namespace are restored", func(t *testing.T) {
		t.Parallel()
		f := newManagedUserDataSecretsFixture(t, newCAPIMachineSet("worker-a"))
		f.sync(t, testCASource)

		modified := f.getSecret(t, ctrlcommon.ClusterAPINamespace, "infra-user-data-managed")
		modified.Data[ctrlcommon.CAPIUserDataKey] = []byte("modified")
		_, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.ClusterAPINamespace).Update(context.TODO(), modified, metav1.UpdateOptions{})
		require.NoError(t, err)

		f.sync(t, testCASource)
		f.verifyCAPISecrets(t, testCASource)
	})
}

func TestSyncManagedUserDataSecretsRepeatSyncIsNoop(t *testing.T) {
	t.Parallel()
	f := newManagedUserDataSecretsFixture(t, newCAPIMachineSet("worker-a"))
	f.sync(t, testCASource)
	f.verifyCAPISecrets(t, testCASource)

	// The operator watches both namespaces, so writing unchanged secrets again would make it sync forever
	f.kubeClient.ClearActions()
	f.sync(t, testCASource)
	for _, action := range f.kubeClient.Actions() {
		require.NotContains(t, []string{"create", "update", "patch", "delete"}, action.GetVerb(),
			"a repeat sync should not write, got %s %s in %s", action.GetVerb(), action.GetResource().Resource, action.GetNamespace())
	}
}

func TestSyncManagedUserDataSecretsCAPIApplyFailure(t *testing.T) {
	t.Parallel()
	f := newManagedUserDataSecretsFixture(t, newCAPIMachineSet("worker-a"))
	f.kubeClient.PrependReactor("create", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == ctrlcommon.ClusterAPINamespace {
			return true, nil, fmt.Errorf("injected create failure")
		}
		return false, nil, nil
	})

	err := f.operator.syncManagedUserDataSecrets(&renderConfig{PointerConfig: pointerConfigTemplate(testCASource)})
	require.ErrorContains(t, err, "injected create failure")

	// A Cluster API failure neither holds back the Machine API secrets nor the other pools' copies
	f.verifyNoCAPISecrets(t)
	capiCreates := 0
	for _, action := range f.kubeClient.Actions() {
		if action.GetVerb() == "create" && action.GetNamespace() == ctrlcommon.ClusterAPINamespace {
			capiCreates++
		}
	}
	require.Equal(t, len(f.pools), capiCreates, "every pool's Cluster API copy should have been attempted")
}

func TestCAPIManagedUserDataSecret(t *testing.T) {
	mapiSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "worker-user-data-managed",
			Namespace:       ctrlcommon.MachineAPINamespace,
			Labels:          map[string]string{ctrlcommon.MachineConfigServerCAManagedByConfigMapKey: ""},
			OwnerReferences: []metav1.OwnerReference{{Kind: "MachineConfigPool", Name: "worker", UID: "worker-uid"}},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"disableTemplating":    []byte("true\n"),
			ctrlcommon.UserDataKey: []byte(`{"ignition":{"version":"3.5.0"}}`),
		},
	}
	original := mapiSecret.DeepCopy()

	capiSecret := capiManagedUserDataSecret(mapiSecret)

	require.Equal(t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "worker-user-data-managed",
			Namespace:       ctrlcommon.ClusterAPINamespace,
			Labels:          map[string]string{ctrlcommon.MachineConfigServerCAManagedByConfigMapKey: ""},
			OwnerReferences: []metav1.OwnerReference{{Kind: "MachineConfigPool", Name: "worker", UID: "worker-uid"}},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			ctrlcommon.CAPIUserDataKey:       []byte(`{"ignition":{"version":"3.5.0"}}`),
			ctrlcommon.CAPIUserDataFormatKey: []byte(ctrlcommon.CAPIUserDataFormatIgnition),
		},
	}, capiSecret)

	// The copy must not share metadata with the Machine API secret
	capiSecret.Labels["changed"] = ""
	capiSecret.OwnerReferences[0].Name = "changed"
	require.Equal(t, original, mapiSecret)
}
