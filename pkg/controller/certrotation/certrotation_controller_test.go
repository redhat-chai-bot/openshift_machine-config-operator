package certrotationcontroller

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vincent-petithory/dataurl"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/api/features"
	configinformers "github.com/openshift/client-go/config/informers/externalversions"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/crypto"
	"github.com/openshift/library-go/pkg/operator/certrotation"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"

	"k8s.io/apimachinery/pkg/runtime"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	kubeinformers "k8s.io/client-go/informers"

	fakearoclientset "github.com/Azure/ARO-RP/pkg/operator/clientset/versioned/fake"
	fakeconfigv1client "github.com/openshift/client-go/config/clientset/versioned/fake"
	fakemachineclientset "github.com/openshift/client-go/machine/clientset/versioned/fake"
	fakemcfgclientset "github.com/openshift/client-go/machineconfiguration/clientset/versioned/fake"

	ctrlcommon "github.com/openshift/machine-config-operator/pkg/controller/common"
	"github.com/openshift/machine-config-operator/pkg/controller/common/machinemanagement"
)

var (
	noResyncPeriodFunc = func() time.Duration { return 0 }
)

type fixture struct {
	t *testing.T

	kubeClient    *fake.Clientset
	configClient  *fakeconfigv1client.Clientset
	machineClient *fakemachineclientset.Clientset
	dynamicClient *fakedynamic.FakeDynamicClient
	mcfgClient    *fakemcfgclientset.Clientset
	aroClient     *fakearoclientset.Clientset

	maoSecretLister    []*corev1.Secret
	capiSecretLister   []*corev1.Secret
	mcoSecretLister    []*corev1.Secret
	mcoConfigMapLister []*corev1.ConfigMap
	infraLister        []*configv1.Infrastructure

	objects        []runtime.Object
	configObjects  []runtime.Object
	machineObjects []runtime.Object
	capiObjects    []runtime.Object
	mcfgObjects    []runtime.Object
	aroObjects     []runtime.Object
	k8sI           kubeinformers.SharedInformerFactory
	infraInformer  configinformers.SharedInformerFactory

	controller *CertRotationController
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{}
	f.t = t
	f.objects = []runtime.Object{}
	f.configObjects = []runtime.Object{}
	f.machineObjects = []runtime.Object{}
	f.capiObjects = []runtime.Object{}
	f.mcfgObjects = []runtime.Object{}
	f.aroObjects = []runtime.Object{}
	return f
}

func (f *fixture) newController() *CertRotationController {

	// Only set platform to Azure for the ARO test case
	var platformStatus *configv1.PlatformStatus
	if len(f.aroObjects) > 0 {
		platformStatus = &configv1.PlatformStatus{
			Type: configv1.AzurePlatformType,
		}
	}

	f.configObjects = append(f.configObjects, &configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Status: configv1.InfrastructureStatus{
			ControlPlaneTopology: configv1.HighlyAvailableTopologyMode,
			PlatformStatus:       platformStatus,
			APIServerInternalURL: "https://10.0.0.1:6443"},
	})

	f.kubeClient = fake.NewSimpleClientset(f.objects...)
	f.configClient = fakeconfigv1client.NewSimpleClientset(f.configObjects...)
	f.machineClient = fakemachineclientset.NewSimpleClientset(f.machineObjects...)
	f.dynamicClient = newFakeDynamicClient(f.capiObjects...)
	f.mcfgClient = fakemcfgclientset.NewSimpleClientset(f.mcfgObjects...)
	f.aroClient = fakearoclientset.NewSimpleClientset(f.aroObjects...)
	f.k8sI = kubeinformers.NewSharedInformerFactory(f.kubeClient, noResyncPeriodFunc())
	f.infraInformer = configinformers.NewSharedInformerFactory(f.configClient, noResyncPeriodFunc())

	for _, secret := range f.maoSecretLister {
		f.k8sI.Core().V1().Secrets().Informer().GetIndexer().Add(secret)
	}

	for _, secret := range f.capiSecretLister {
		f.k8sI.Core().V1().Secrets().Informer().GetIndexer().Add(secret)
	}

	for _, secret := range f.mcoSecretLister {
		f.k8sI.Core().V1().Secrets().Informer().GetIndexer().Add(secret)
	}

	for _, configMap := range f.mcoConfigMapLister {
		f.k8sI.Core().V1().ConfigMaps().Informer().GetIndexer().Add(configMap)
	}

	for _, infra := range f.configObjects {
		f.infraInformer.Config().V1().Infrastructures().Informer().GetIndexer().Add(infra)
		f.infraLister = append(f.infraLister, infra.(*configv1.Infrastructure))
	}

	fgHandler := ctrlcommon.NewFeatureGatesHardcodedHandler(nil, nil)
	c, err := New(f.kubeClient, f.configClient, f.machineClient, f.dynamicClient, f.aroClient, f.k8sI.Core().V1().Secrets(), f.k8sI.Core().V1().Secrets(), f.k8sI.Core().V1().Secrets(), f.k8sI.Core().V1().ConfigMaps(), f.infraInformer.Config().V1().Infrastructures(), nil, fgHandler, f.mcfgClient)
	require.NoError(f.t, err)

	c.StartInformers()
	require.NoError(f.t, err)

	return c
}

func (f *fixture) sync() error {
	syncCtx := factory.NewSyncContext("mco-cert-rotation-sync", f.controller.recorder)

	if err := f.controller.syncHostnames(); err != nil {
		return err
	}

	for _, certRotator := range f.controller.certRotators {
		if err := certRotator.Sync(context.TODO(), syncCtx); err != nil {
			return err
		}
	}
	return nil

}

func (f *fixture) runController() {

	err := f.sync()
	require.NoError(f.t, err)

	f.controller.reconcileUserDataSecrets()
}

func (f *fixture) verifyUserDataSecretUpdateCount(expectedCount int) {
	f.verifySecretUpdateCount(ctrlcommon.MachineAPINamespace, expectedCount)
}

func (f *fixture) verifySecretUpdateCount(namespace string, expectedCount int) {
	f.t.Helper()
	for _, action := range f.kubeClient.Actions() {
		f.t.Log(action.GetVerb(), action.GetResource(), action.GetNamespace(), action.GetSubresource())
	}
	require.Equal(f.t, expectedCount, f.secretUpdateCount(namespace), "unexpected number of secret updates in namespace %s", namespace)
}

// secretUpdateCount returns the number of secret updates attempted in the given namespace.
func (f *fixture) secretUpdateCount(namespace string) int {
	count := 0
	for _, action := range f.kubeClient.Actions() {
		if action.GetVerb() == "update" && action.GetResource().Resource == "secrets" && action.GetNamespace() == namespace {
			count++
		}
	}
	return count
}

// verifyUserDataSecretCA checks that the ignition stub of a user-data secret trusts the current MCS
// CA bundle.
func (f *fixture) verifyUserDataSecretCA(t *testing.T, namespace, name, userDataKey string) {
	t.Helper()
	caBundle, err := f.kubeClient.CoreV1().ConfigMaps(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.MachineConfigServerCAName, metav1.GetOptions{})
	require.NoError(t, err)
	caData, err := ctrlcommon.GetCAsFromConfigMap(caBundle, "ca-bundle.crt")
	require.NoError(t, err)

	secret, err := f.kubeClient.CoreV1().Secrets(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{dataurl.EncodeBytes(caData)}, getIgnitionCASources(t, secret.Data[userDataKey]),
		"user-data secret %s/%s should trust the current MCS CA bundle", namespace, name)
}

func getIgnitionCASources(t *testing.T, userData []byte) []string {
	t.Helper()
	var ign struct {
		Ignition struct {
			Security struct {
				TLS struct {
					CertificateAuthorities []struct {
						Source string `json:"source"`
					} `json:"certificateAuthorities"`
				} `json:"tls"`
			} `json:"security"`
		} `json:"ignition"`
	}
	require.NoError(t, json.Unmarshal(userData, &ign))
	sources := []string{}
	for _, ca := range ign.Ignition.Security.TLS.CertificateAuthorities {
		sources = append(sources, ca.Source)
	}
	return sources
}

func (f *fixture) verifyAROIPInTLSCertificate(t *testing.T, expectedIP string) {
	// Get the TLS secret that should contain the certificate with ARO IP
	tlsSecret, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.MachineConfigServerTLSSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, tlsSecret)

	// Get the certificate data from the secret
	certData, exists := tlsSecret.Data["tls.crt"]
	require.True(t, exists, "TLS certificate should exist in secret")
	require.NotEmpty(t, certData, "TLS certificate data should not be empty")

	// Decode PEM block to get the certificate
	block, _ := pem.Decode(certData)
	require.NotNil(t, block, "Should be able to decode PEM certificate")
	require.Equal(t, "CERTIFICATE", block.Type, "PEM block should be a certificate")

	// Parse the certificate
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err, "Should be able to parse TLS certificate")

	// Verify the ARO IP is present in the certificate's Subject Alternative Names
	expectedIPAddr := net.ParseIP(expectedIP)
	require.NotNil(t, expectedIPAddr, "Expected ARO IP should be valid")

	found := false
	for _, ip := range cert.IPAddresses {
		if ip.Equal(expectedIPAddr) {
			found = true
			break
		}
	}
	require.True(t, found, "ARO IP %s should be present in certificate SAN IP addresses", expectedIP)
	t.Logf("Successfully verified ARO IP %s is present in TLS certificate", expectedIP)
}

func TestInfraUpdateTriggersCertResync(t *testing.T) {
	f := newFixture(t)
	f.objects = append(f.objects, getGoodMAOSecret("test-user-data"))
	f.maoSecretLister = append(f.maoSecretLister, getGoodMAOSecret("test-user-data"))
	f.machineObjects = append(f.machineObjects, getMachineSet("test-machine"))

	f.controller = f.newController()

	// Perform initial sync to create initial certificates
	f.runController()

	// Update the Infrastructure object with a new APIServerInternalURL
	infraObj := &configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Status: configv1.InfrastructureStatus{
			ControlPlaneTopology: configv1.HighlyAvailableTopologyMode,
			APIServerInternalURL: "https://10.0.0.2:6443", // Changed from 10.0.0.1 to 10.0.0.2
		},
	}

	// Update the Infrastructure object
	_, err := f.configClient.ConfigV1().Infrastructures().Update(context.TODO(), infraObj, metav1.UpdateOptions{})
	require.NoError(t, err)

	// Update the informer with the new Infrastructure object
	f.infraInformer.Config().V1().Infrastructures().Informer().GetIndexer().Update(infraObj)

	// Trigger the sync after Infrastructure update
	f.syncListers(t)
	f.runController()

	// Verify that the TLS certificate was regenerated with the new hostname
	tlsSecret, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.MachineConfigServerTLSSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, tlsSecret)

	// Verify certificate contains new hostname
	certData, exists := tlsSecret.Data["tls.crt"]
	require.True(t, exists, "TLS certificate should exist in secret")
	require.NotEmpty(t, certData, "TLS certificate data should not be empty")

	// Decode and parse certificate
	block, _ := pem.Decode(certData)
	require.NotNil(t, block, "Should be able to decode PEM certificate")

	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err, "Should be able to parse TLS certificate")

	// Verify the new hostname is in the certificate's DNS names
	expectedHostname := "10.0.0.2"
	found := false
	for _, dnsName := range cert.DNSNames {
		if dnsName == expectedHostname {
			found = true
			break
		}
	}
	require.True(t, found, "New hostname %s should be present in certificate DNS names", expectedHostname)
	t.Logf("Successfully verified hostname %s is present in TLS certificate after Infrastructure update", expectedHostname)

	// Verify that user data secrets were updated (should be 1 total update)
	f.verifyUserDataSecretUpdateCount(1)
}

func TestMCSCARotation(t *testing.T) {
	tests := []struct {
		name                      string
		forceRotation             bool
		machineObjects            []runtime.Object
		capiObjects               []runtime.Object
		maoSecrets                []runtime.Object
		capiSecrets               []runtime.Object
		aroObjects                []runtime.Object
		expectedSecretUpdateCount int
		// expectedCAPISecretUpdateCount is the number of updates to Cluster API user-data secrets
		expectedCAPISecretUpdateCount int
		expectedAROIP                 string
	}{
		{
			name:                      "Creation and no rotation expected",
			maoSecrets:                []runtime.Object{getGoodMAOSecret("test-user-data")},
			machineObjects:            []runtime.Object{getMachineSet("test-machine")},
			forceRotation:             false,
			expectedSecretUpdateCount: 1,
		},
		{
			name:                      "Creation and rotation expected",
			maoSecrets:                []runtime.Object{getGoodMAOSecret("test-user-data")},
			machineObjects:            []runtime.Object{getMachineSet("test-machine")},
			forceRotation:             true,
			expectedSecretUpdateCount: 2,
		},
		{
			name:                      "user-data secret in bad format, no user data update expected",
			maoSecrets:                []runtime.Object{getBadMAOSecret("bad-user-data")},
			machineObjects:            []runtime.Object{getMachineSet("test-machine")},
			forceRotation:             false,
			expectedSecretUpdateCount: 0,
		},
		{
			name:                      "no machine-api objects, no user data update expected",
			maoSecrets:                []runtime.Object{getGoodMAOSecret("test-user-data")},
			machineObjects:            []runtime.Object{},
			forceRotation:             false,
			expectedSecretUpdateCount: 0,
		},
		{
			name:                          "cluster-api MachineSets only, creation and no rotation expected",
			maoSecrets:                    []runtime.Object{getGoodMAOSecret("test-user-data")},
			capiSecrets:                   []runtime.Object{getGoodCAPISecret("test-user-data"), getCAPIKubeconfigSecret()},
			capiObjects:                   []runtime.Object{getCAPIMachineSet("test-machine")},
			forceRotation:                 false,
			expectedSecretUpdateCount:     1,
			expectedCAPISecretUpdateCount: 1,
		},
		{
			name:                          "cluster-api MachineSets only, creation and rotation expected",
			maoSecrets:                    []runtime.Object{getGoodMAOSecret("test-user-data")},
			capiSecrets:                   []runtime.Object{getGoodCAPISecret("test-user-data"), getCAPIKubeconfigSecret()},
			capiObjects:                   []runtime.Object{getCAPIMachineSet("test-machine")},
			forceRotation:                 true,
			expectedSecretUpdateCount:     2,
			expectedCAPISecretUpdateCount: 2,
		},
		{
			name:                          "cluster-api MachineDeployments only, creation and rotation expected",
			maoSecrets:                    []runtime.Object{getGoodMAOSecret("test-user-data")},
			capiSecrets:                   []runtime.Object{getGoodCAPISecret("test-user-data")},
			capiObjects:                   []runtime.Object{getCAPIMachineDeployment("test-machine")},
			forceRotation:                 true,
			expectedSecretUpdateCount:     2,
			expectedCAPISecretUpdateCount: 2,
		},
		{
			name:                          "cluster-api user-data secret only, creation and rotation expected",
			capiSecrets:                   []runtime.Object{getGoodCAPISecret("test-user-data")},
			capiObjects:                   []runtime.Object{getCAPIMachineSet("test-machine")},
			forceRotation:                 true,
			expectedSecretUpdateCount:     0,
			expectedCAPISecretUpdateCount: 2,
		},
		{
			name:                          "machine-api cluster with a cluster-api user-data secret, creation and rotation expected",
			maoSecrets:                    []runtime.Object{getGoodMAOSecret("test-user-data")},
			capiSecrets:                   []runtime.Object{getGoodCAPISecret("test-user-data")},
			machineObjects:                []runtime.Object{getMachineSet("test-machine")},
			forceRotation:                 true,
			expectedSecretUpdateCount:     2,
			expectedCAPISecretUpdateCount: 2,
		},
		{
			name:                          "no machine-api or cluster-api objects, no user data update expected",
			maoSecrets:                    []runtime.Object{getGoodMAOSecret("test-user-data")},
			capiSecrets:                   []runtime.Object{getGoodCAPISecret("test-user-data")},
			forceRotation:                 false,
			expectedSecretUpdateCount:     0,
			expectedCAPISecretUpdateCount: 0,
		},
		{
			name:                      "ARO cluster with APIIntIP, creation and no rotation expected",
			maoSecrets:                []runtime.Object{getGoodMAOSecret("test-user-data")},
			machineObjects:            []runtime.Object{getMachineSet("test-machine")},
			aroObjects:                []runtime.Object{getAROCluster("10.0.0.4")},
			forceRotation:             false,
			expectedSecretUpdateCount: 1,
			expectedAROIP:             "10.0.0.4",
		},
	}

	for _, test := range tests {
		t.Run(fmt.Sprintf("case %s", test.name), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.machineObjects = append(f.machineObjects, test.machineObjects...)
			f.capiObjects = append(f.capiObjects, test.capiObjects...)
			f.aroObjects = append(f.aroObjects, test.aroObjects...)
			f.objects = append(f.objects, test.maoSecrets...)
			for _, obj := range test.maoSecrets {
				f.maoSecretLister = append(f.maoSecretLister, obj.(*corev1.Secret))
			}
			f.objects = append(f.objects, test.capiSecrets...)
			for _, obj := range test.capiSecrets {
				f.capiSecretLister = append(f.capiSecretLister, obj.(*corev1.Secret))
			}
			f.controller = f.newController()

			f.runController()

			if test.forceRotation {
				t.Log("Forcing rotation")
				// Update the CA secret annotation to an expired time to force rotation
				secret, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.MachineConfigServerCAName, metav1.GetOptions{})
				require.NoError(t, err)
				newSecret := secret.DeepCopy()
				newSecret.Annotations[certrotation.CertificateNotAfterAnnotation] = time.Now().Add(-time.Hour).Format(time.RFC3339)
				_, err = f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Update(context.TODO(), newSecret, metav1.UpdateOptions{})
				require.NoError(t, err)
			}

			// No need to sync listers if the MCS cert rotator did not run
			if len(f.controller.certRotators) > 0 {
				f.syncListers(t)
			}
			f.runController()

			f.verifyUserDataSecretUpdateCount(test.expectedSecretUpdateCount)
			f.verifySecretUpdateCount(ctrlcommon.ClusterAPINamespace, test.expectedCAPISecretUpdateCount)

			// The user-data secrets that were updated should trust the current MCS CA bundle
			if test.expectedSecretUpdateCount > 0 {
				f.verifyUserDataSecretCA(t, ctrlcommon.MachineAPINamespace, "test-user-data", ctrlcommon.UserDataKey)
			}
			if test.expectedCAPISecretUpdateCount > 0 {
				f.verifyUserDataSecretCA(t, ctrlcommon.ClusterAPINamespace, "test-user-data", ctrlcommon.CAPIUserDataKey)
				capiSecret, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.ClusterAPINamespace).Get(context.TODO(), "test-user-data", metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, ctrlcommon.CAPIUserDataFormatIgnition, string(capiSecret.Data[ctrlcommon.CAPIUserDataFormatKey]), "the format of the Cluster API user-data secret should be preserved")
			}

			// Special verification for ARO IP inclusion in TLS certificate
			// TODO: add an e2e for this when ARO prow jobs are implemented
			if test.expectedAROIP != "" {
				f.verifyAROIPInTLSCertificate(t, test.expectedAROIP)
			}

		})
	}
}

// waitForCAPIListCall blocks until the controller has checked for Cluster API resources at least
// once since the dynamic client actions were last cleared.
func (f *fixture) waitForCAPIListCall(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, action := range f.dynamicClient.Actions() {
			if action.GetVerb() == "list" {
				return true
			}
		}
		return false
	}, wait.ForeverTestTimeout, 10*time.Millisecond, "the controller should check for Cluster API resources")
}

func (f *fixture) createCAPIMachineSet(t *testing.T, name string) {
	t.Helper()
	_, err := f.dynamicClient.Resource(machinemanagement.ClusterAPIMachineSetGVR).Namespace(ctrlcommon.ClusterAPINamespace).Create(context.TODO(), getCAPIMachineSet(name), metav1.CreateOptions{})
	require.NoError(t, err)
}

// newControllerWithoutMachineSets returns a controller for a cluster that has no MachineSets yet
// and that re-checks for them quickly.
func newControllerWithoutMachineSets(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.objects = append(f.objects, getGoodMAOSecret("test-user-data"))
	f.maoSecretLister = append(f.maoSecretLister, getGoodMAOSecret("test-user-data"))
	f.controller = f.newController()
	f.controller.machineManagementCheckInterval = 10 * time.Millisecond
	require.Empty(t, f.controller.certRotators, "no MachineSets exist yet, so the MCS cert rotator should not be added")
	// Forget the check done by New() so that waitForCAPIListCall only sees later checks
	f.dynamicClient.ClearActions()
	return f
}

func TestWaitForMachineManagement(t *testing.T) {
	t.Run("returns true once Cluster API MachineSets are created", func(t *testing.T) {
		t.Parallel()
		f := newControllerWithoutMachineSets(t)

		ctx, cancel := context.WithTimeout(context.Background(), wait.ForeverTestTimeout)
		defer cancel()
		found := make(chan bool, 1)
		go func() { found <- f.controller.waitForMachineManagement(ctx) }()

		// Only create the MachineSet after a check has found none, as when the CAPI MachineSets
		// are created after the controller started
		f.waitForCAPIListCall(t)
		f.createCAPIMachineSet(t, "test-machine")

		require.True(t, <-found)
	})

	t.Run("returns false if the context is cancelled before MachineSets appear", func(t *testing.T) {
		t.Parallel()
		f := newControllerWithoutMachineSets(t)

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		require.False(t, f.controller.waitForMachineManagement(ctx))
	})
}

func TestRunWaitsForMachineSets(t *testing.T) {
	t.Run("MCS cert rotator starts once Cluster API MachineSets are created", func(t *testing.T) {
		t.Parallel()
		f := newControllerWithoutMachineSets(t)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f.k8sI.Start(ctx.Done())
		f.infraInformer.Start(ctx.Done())
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.controller.Run(ctx, 1)
		}()

		// Run should keep waiting for MachineSets instead of returning, without rotating anything
		f.waitForCAPIListCall(t)
		_, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.MachineConfigServerCAName, metav1.GetOptions{})
		require.True(t, k8serrors.IsNotFound(err), "the MCS CA should not be managed before MachineSets exist, got: %v", err)

		f.createCAPIMachineSet(t, "test-machine")

		require.Eventually(t, func() bool {
			_, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.MachineConfigServerTLSSecretName, metav1.GetOptions{})
			return err == nil
		}, wait.ForeverTestTimeout, 10*time.Millisecond, "the MCS cert rotator should create the MCS TLS secret")

		cancel()
		select {
		case <-done:
		case <-time.After(wait.ForeverTestTimeout):
			t.Fatal("Run did not return after the context was cancelled")
		}
		require.True(t, f.controller.mcsCertRotatorAdded)
		require.Len(t, f.controller.certRotators, 1)
	})

	t.Run("returns when cancelled while waiting for MachineSets", func(t *testing.T) {
		t.Parallel()
		f := newControllerWithoutMachineSets(t)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f.k8sI.Start(ctx.Done())
		f.infraInformer.Start(ctx.Done())
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.controller.Run(ctx, 1)
		}()

		f.waitForCAPIListCall(t)
		cancel()
		select {
		case <-done:
		case <-time.After(wait.ForeverTestTimeout):
			t.Fatal("Run did not return after the context was cancelled")
		}
		require.False(t, f.controller.mcsCertRotatorAdded)
		require.Empty(t, f.controller.certRotators)
	})
}

// ignitionStub returns an ignition stub that trusts the given CA sources.
func ignitionStub(t *testing.T, caSources ...string) []byte {
	t.Helper()
	cas := []interface{}{}
	for _, source := range caSources {
		cas = append(cas, map[string]interface{}{"source": source})
	}
	stub, err := json.Marshal(map[string]interface{}{
		"ignition": map[string]interface{}{
			"config":   map[string]interface{}{"merge": []interface{}{map[string]interface{}{"source": "https://test-cluster-api:22623/config/worker"}}},
			"security": map[string]interface{}{"tls": map[string]interface{}{"certificateAuthorities": cas}},
			"version":  "3.2.0",
		},
	})
	require.NoError(t, err)
	return stub
}

func TestReconcileSecret(t *testing.T) {
	caBundle := []byte("-----BEGIN CERTIFICATE-----\nNEW CA DATA\n-----END CERTIFICATE-----\n")
	newCASource := dataurl.EncodeBytes(caBundle)
	oldCASource := dataurl.EncodeBytes([]byte("-----BEGIN CERTIFICATE-----\nOLD CA DATA\n-----END CERTIFICATE-----\n"))

	mapiSecret := func(userData []byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "worker-user-data", Namespace: ctrlcommon.MachineAPINamespace},
			Data:       map[string][]byte{"disableTemplating": []byte("true"), ctrlcommon.UserDataKey: userData},
		}
	}
	capiSecret := func(userData []byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "worker-user-data", Namespace: ctrlcommon.ClusterAPINamespace},
			Data: map[string][]byte{
				ctrlcommon.CAPIUserDataKey:       userData,
				ctrlcommon.CAPIUserDataFormatKey: []byte(ctrlcommon.CAPIUserDataFormatIgnition),
			},
		}
	}
	otherNamespaceSecret := mapiSecret(ignitionStub(t, oldCASource))
	otherNamespaceSecret.Namespace = ctrlcommon.MCONamespace

	tests := []struct {
		name   string
		secret *corev1.Secret
		// objects are other objects that exist in the cluster
		objects []runtime.Object
		// userDataKey is where the updated ignition stub is expected, if an update is expected
		userDataKey string
		expectErr   bool
	}{
		{
			name:        "Machine API secret is updated in its namespace",
			secret:      mapiSecret(ignitionStub(t, oldCASource)),
			userDataKey: ctrlcommon.UserDataKey,
		},
		{
			name:        "Cluster API secret is updated in its namespace",
			secret:      capiSecret(ignitionStub(t, oldCASource)),
			userDataKey: ctrlcommon.CAPIUserDataKey,
		},
		{
			name:   "secret that already trusts the current CA is not updated",
			secret: capiSecret(ignitionStub(t, newCASource)),
		},
		{
			name:      "secret without a CA is not updated",
			secret:    capiSecret(ignitionStub(t)),
			expectErr: true,
		},
		{
			name:      "secret with additional CAs is not updated",
			secret:    mapiSecret(ignitionStub(t, oldCASource, oldCASource)),
			expectErr: true,
		},
		{
			name:      "secret in another namespace is not updated",
			secret:    otherNamespaceSecret,
			expectErr: true,
		},
		{
			name:      "secret with invalid user data is not updated",
			secret:    mapiSecret([]byte("not json")),
			expectErr: true,
		},
		{
			name:      "secret with non-object user data is not updated",
			secret:    capiSecret([]byte(`["not","an","object"]`)),
			expectErr: true,
		},
		{
			name:      "secret without a certificateAuthorities field is not updated",
			secret:    mapiSecret([]byte(`{"ignition":{"version":"3.2.0"}}`)),
			expectErr: true,
		},
		{
			name:      "secret with null certificateAuthorities is not updated",
			secret:    mapiSecret([]byte(`{"ignition":{"security":{"tls":{"certificateAuthorities":null}},"version":"3.2.0"}}`)),
			expectErr: true,
		},
		{
			name:      "secret with non-list certificateAuthorities is not updated",
			secret:    capiSecret([]byte(`{"ignition":{"security":{"tls":{"certificateAuthorities":"ca"}},"version":"3.2.0"}}`)),
			expectErr: true,
		},
		{
			name:      "secret with a non-object certificateAuthorities entry is not updated",
			secret:    capiSecret([]byte(`{"ignition":{"security":{"tls":{"certificateAuthorities":["ca"]}},"version":"3.2.0"}}`)),
			expectErr: true,
		},
		{
			// cluster-capi-operator would revert the copy to its source
			name:    "Cluster API copy of a Machine API secret that does not trust the current CA is not updated",
			secret:  capiSecret(ignitionStub(t, oldCASource)),
			objects: []runtime.Object{mapiSecret(ignitionStub(t, oldCASource))},
		},
		{
			name:    "Cluster API copy of a Machine API secret that is not a user-data secret is not updated",
			secret:  capiSecret(ignitionStub(t, oldCASource)),
			objects: []runtime.Object{mapiSecret([]byte("not json"))},
		},
		{
			name:        "Cluster API copy of a Machine API secret that trusts the current CA is updated",
			secret:      capiSecret(ignitionStub(t, oldCASource)),
			objects:     []runtime.Object{mapiSecret(ignitionStub(t, newCASource))},
			userDataKey: ctrlcommon.CAPIUserDataKey,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			objects := append([]runtime.Object{test.secret, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: ctrlcommon.MachineConfigServerCAName, Namespace: ctrlcommon.MCONamespace},
				Data:       map[string]string{"ca-bundle.crt": string(caBundle)},
			}}, test.objects...)
			kubeClient := fake.NewSimpleClientset(objects...)
			c := &CertRotationController{kubeClient: kubeClient}
			original := test.secret.DeepCopy()

			err := c.reconcileSecret(*test.secret)
			if test.expectErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, original, test.secret, "the passed in secret must not be mutated")

			var updates []k8stesting.UpdateAction
			for _, action := range kubeClient.Actions() {
				if update, ok := action.(k8stesting.UpdateAction); ok {
					updates = append(updates, update)
				}
			}
			if test.userDataKey == "" {
				require.Empty(t, updates)
				return
			}
			require.Len(t, updates, 1)
			require.Equal(t, test.secret.Namespace, updates[0].GetNamespace())
			updated := updates[0].GetObject().(*corev1.Secret)
			require.Equal(t, []string{newCASource}, getIgnitionCASources(t, updated.Data[test.userDataKey]))
			// Everything else in the secret is preserved
			for key, value := range test.secret.Data {
				if key != test.userDataKey {
					require.Equal(t, value, updated.Data[key])
				}
			}
		})
	}
}

// Cluster API user-data secrets that cluster-capi-operator copies from a Machine API secret must not
// be updated before their source, or the two controllers would keep overwriting each other.
func TestCAPIUserDataSecretWaitsForMachineAPISource(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.machineObjects = append(f.machineObjects, getMachineSet("test-machine"))
	f.objects = append(f.objects, getGoodMAOSecret("worker-user-data"), getGoodCAPISecret("worker-user-data"))
	f.maoSecretLister = append(f.maoSecretLister, getGoodMAOSecret("worker-user-data"))
	f.capiSecretLister = append(f.capiSecretLister, getGoodCAPISecret("worker-user-data"))
	f.controller = f.newController()

	// Fail Machine API secret updates
	var failMachineAPIUpdates atomic.Bool
	failMachineAPIUpdates.Store(true)
	f.kubeClient.PrependReactor("update", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == ctrlcommon.MachineAPINamespace && failMachineAPIUpdates.Load() {
			return true, nil, fmt.Errorf("injected update failure")
		}
		return false, nil, nil
	})

	f.runController()
	require.Equal(t, 1, f.secretUpdateCount(ctrlcommon.MachineAPINamespace), "the Machine API secret update should have been attempted")
	f.verifySecretUpdateCount(ctrlcommon.ClusterAPINamespace, 0)

	// Once the Machine API secret can be updated, both secrets are updated in the same pass
	failMachineAPIUpdates.Store(false)
	f.controller.reconcileUserDataSecrets()
	f.verifySecretUpdateCount(ctrlcommon.MachineAPINamespace, 2)
	f.verifySecretUpdateCount(ctrlcommon.ClusterAPINamespace, 1)
	f.verifyUserDataSecretCA(t, ctrlcommon.ClusterAPINamespace, "worker-user-data", ctrlcommon.CAPIUserDataKey)

	// The copy matches its source, so cluster-capi-operator has nothing to revert
	mapiSecret, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.MachineAPINamespace).Get(context.TODO(), "worker-user-data", metav1.GetOptions{})
	require.NoError(t, err)
	capiSecret, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.ClusterAPINamespace).Get(context.TODO(), "worker-user-data", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, string(mapiSecret.Data[ctrlcommon.UserDataKey]), string(capiSecret.Data[ctrlcommon.CAPIUserDataKey]))
}

func TestUserDataSecretEventHandlers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.capiObjects = append(f.capiObjects, getCAPIMachineSet("test-machine"))
	f.objects = append(f.objects, getGoodCAPISecret("test-user-data"))
	f.controller = f.newController()

	// Create the MCS CA bundle
	require.NoError(t, f.sync())

	waitForCAPISecretUpdates := func(expected int) {
		t.Helper()
		require.Eventually(t, func() bool {
			return f.secretUpdateCount(ctrlcommon.ClusterAPINamespace) == expected
		}, wait.ForeverTestTimeout, 10*time.Millisecond, "expected %d Cluster API secret updates", expected)
	}

	// A Cluster API user-data secret that is added with an outdated CA gets updated
	f.controller.addSecret(getGoodCAPISecret("test-user-data"))
	waitForCAPISecretUpdates(1)
	f.verifyUserDataSecretCA(t, ctrlcommon.ClusterAPINamespace, "test-user-data", ctrlcommon.CAPIUserDataKey)

	// So does one that is changed back to an outdated CA
	oldSecret := getGoodCAPISecret("test-user-data")
	oldSecret.ResourceVersion = "1"
	newSecret := getGoodCAPISecret("test-user-data")
	newSecret.ResourceVersion = "2"
	f.controller.updateSecret(oldSecret, newSecret)
	waitForCAPISecretUpdates(2)
}

func TestIRICertificateRotation(t *testing.T) {
	t.Run("IRI secret is updated on CA rotation", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		maoSecret := getGoodMAOSecret("test-user-data")
		f.machineObjects = append(f.machineObjects, getMachineSet("test-machine"))
		f.mcfgObjects = append(f.mcfgObjects, getIRIClusterResource())
		f.objects = append(f.objects, maoSecret)
		f.maoSecretLister = append(f.maoSecretLister, maoSecret)
		f.controller = f.newController()

		// Initial sync to create CA and MCS TLS cert
		f.runController()

		// Create the IRI cert under the current CA
		f.createIRISecret(t)
		f.controller.reconcileIRICertificate()
		existingSecret, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.InternalReleaseImageTLSSecretName, metav1.GetOptions{})
		require.NoError(t, err, "IRI TLS secret should exist after initial reconciliation")
		originalCertData := existingSecret.Data[corev1.TLSCertKey]

		// Force CA rotation
		t.Log("Forcing CA rotation")
		secret, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.MachineConfigServerCAName, metav1.GetOptions{})
		require.NoError(t, err)
		newSecret := secret.DeepCopy()
		newSecret.Annotations[certrotation.CertificateNotAfterAnnotation] = time.Now().Add(-time.Hour).Format(time.RFC3339)
		_, err = f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Update(context.TODO(), newSecret, metav1.UpdateOptions{})
		require.NoError(t, err)
		f.syncListers(t)
		f.runController()

		// Reconcile the IRI certificate
		f.controller.reconcileIRICertificate()

		// Verify the IRI TLS secret was updated
		iriSecret, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.InternalReleaseImageTLSSecretName, metav1.GetOptions{})
		require.NoError(t, err, "IRI TLS secret should exist after reconciliation")
		require.Equal(t, corev1.SecretTypeTLS, iriSecret.Type, "IRI secret should be of type TLS")
		require.NotEqual(t, originalCertData, iriSecret.Data[corev1.TLSCertKey], "IRI certificate data should have changed after CA rotation")

		f.verifyIRICertificate(t)
	})

	// Verifies idempotency: if the IRI cert is already valid under the
	// current CA, reconcileIRICertificate should skip regeneration.
	t.Run("IRI secret is not regenerated when already valid", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		maoSecret := getGoodMAOSecret("test-user-data")
		f.machineObjects = append(f.machineObjects, getMachineSet("test-machine"))
		f.mcfgObjects = append(f.mcfgObjects, getIRIClusterResource())
		f.objects = append(f.objects, maoSecret)
		f.maoSecretLister = append(f.maoSecretLister, maoSecret)
		f.controller = f.newController()

		// Initial sync to create CA and MCS TLS cert
		f.runController()

		// Create the IRI secret and reconcile to populate it
		f.createIRISecret(t)
		f.controller.reconcileIRICertificate()

		// Get the IRI secret after first reconciliation
		iriSecret, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.InternalReleaseImageTLSSecretName, metav1.GetOptions{})
		require.NoError(t, err, "IRI TLS secret should exist after first reconciliation")
		originalResourceVersion := iriSecret.ResourceVersion
		originalCertData := iriSecret.Data[corev1.TLSCertKey]

		// Second reconciliation should skip regeneration
		f.controller.reconcileIRICertificate()

		// Verify the secret was not updated
		iriSecret, err = f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.InternalReleaseImageTLSSecretName, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, originalResourceVersion, iriSecret.ResourceVersion, "IRI secret should not have been updated")
		require.Equal(t, originalCertData, iriSecret.Data[corev1.TLSCertKey], "IRI certificate data should not have changed")

		t.Logf("Successfully verified IRI certificate was not regenerated when already valid")
	})
}

func TestNewWithConfigurablePKI(t *testing.T) {
	testCases := []struct {
		name           string
		enablePKI      bool
		maoSecrets     []runtime.Object
		machineObjects []runtime.Object
	}{
		{
			name:           "ConfigurablePKI enabled wires PKI informer and syncs certs",
			enablePKI:      true,
			maoSecrets:     []runtime.Object{getGoodMAOSecret("test-user-data")},
			machineObjects: []runtime.Object{getMachineSet("test-machine")},
		},
		{
			name:           "ConfigurablePKI disabled with configInformerFactory does not wire PKI informer",
			enablePKI:      false,
			maoSecrets:     []runtime.Object{getGoodMAOSecret("test-user-data")},
			machineObjects: []runtime.Object{getMachineSet("test-machine")},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			objects := []runtime.Object{}
			objects = append(objects, tc.maoSecrets...)

			infraObj := &configv1.Infrastructure{
				ObjectMeta: metav1.ObjectMeta{
					Name: "cluster",
				},
				Status: configv1.InfrastructureStatus{
					ControlPlaneTopology: configv1.HighlyAvailableTopologyMode,
					APIServerInternalURL: "https://10.0.0.1:6443",
				},
			}

			kubeClient := fake.NewSimpleClientset(objects...)
			configClient := fakeconfigv1client.NewSimpleClientset(infraObj)
			machineClient := fakemachineclientset.NewSimpleClientset(tc.machineObjects...)
			mcfgClient := fakemcfgclientset.NewSimpleClientset()
			aroClient := fakearoclientset.NewSimpleClientset()
			k8sI := kubeinformers.NewSharedInformerFactory(kubeClient, noResyncPeriodFunc())
			infraInformer := configinformers.NewSharedInformerFactory(configClient, noResyncPeriodFunc())

			for _, obj := range tc.maoSecrets {
				k8sI.Core().V1().Secrets().Informer().GetIndexer().Add(obj)
			}
			infraInformer.Config().V1().Infrastructures().Informer().GetIndexer().Add(infraObj)

			var enabledGates []configv1.FeatureGateName
			if tc.enablePKI {
				enabledGates = append(enabledGates, features.FeatureGateConfigurablePKI)
			}
			fgHandler := ctrlcommon.NewFeatureGatesHardcodedHandler(enabledGates, nil)

			configInformerFactory := configinformers.NewSharedInformerFactory(configClient, noResyncPeriodFunc())

			c, err := New(kubeClient, configClient, machineClient, newFakeDynamicClient(), aroClient,
				k8sI.Core().V1().Secrets(), k8sI.Core().V1().Secrets(), k8sI.Core().V1().Secrets(),
				k8sI.Core().V1().ConfigMaps(), infraInformer.Config().V1().Infrastructures(),
				configInformerFactory, fgHandler, mcfgClient)
			require.NoError(t, err)

			if tc.enablePKI {
				// 6 caches: maoSecret, capiSecret, mcoSecret, mcoConfigMap, infra, pki
				require.Len(t, c.cachesToSync, 6, "PKI informer HasSynced should be registered in cachesToSync")
			} else {
				// 5 caches: maoSecret, capiSecret, mcoSecret, mcoConfigMap, infra
				require.Len(t, c.cachesToSync, 5, "PKI informer should not be registered when feature gate is disabled")
			}

			err = c.StartInformers()
			require.NoError(t, err)

			// Verify the controller can perform a cert sync
			syncCtx := factory.NewSyncContext("test-sync", c.recorder)
			require.NoError(t, c.syncHostnames())
			for _, certRotator := range c.certRotators {
				require.NoError(t, certRotator.Sync(context.TODO(), syncCtx))
			}

			// Verify the CA and TLS secrets were created
			_, err = kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.MachineConfigServerCAName, metav1.GetOptions{})
			require.NoError(t, err, "MCS CA secret should be created")

			_, err = kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.MachineConfigServerTLSSecretName, metav1.GetOptions{})
			require.NoError(t, err, "MCS TLS secret should be created")
		})
	}
}

func TestIsIRICertValid(t *testing.T) {
	caConfig, err := crypto.MakeSelfSignedCAConfig("test-ca", 24*time.Hour)
	require.NoError(t, err)
	certBytes, keyBytes, err := caConfig.GetPEMBytes()
	require.NoError(t, err)
	ca, err := crypto.GetCAFromBytes(certBytes, keyBytes)
	require.NoError(t, err)

	makeSecret := func(hostnames []string) *corev1.Secret {
		certCfg, err := ca.MakeServerCert(sets.New(hostnames...), time.Hour)
		require.NoError(t, err)
		certPEM, keyPEM, err := certCfg.GetPEMBytes()
		require.NoError(t, err)
		return &corev1.Secret{
			Data: map[string][]byte{
				corev1.TLSCertKey:       certPEM,
				corev1.TLSPrivateKeyKey: keyPEM,
			},
		}
	}

	ctrl := &CertRotationController{}

	tests := []struct {
		name              string
		certHostnames     []string
		expectedHostnames []string
		expectValid       bool
	}{
		{
			name:              "matching SANs",
			certHostnames:     []string{"api-int.example.com", "localhost", "127.0.0.1", "::1"},
			expectedHostnames: []string{"api-int.example.com", "localhost", "127.0.0.1", "::1"},
			expectValid:       true,
		},
		{
			name:              "missing expected DNS SAN",
			certHostnames:     []string{"localhost", "127.0.0.1", "::1"},
			expectedHostnames: []string{"api-int.example.com", "localhost", "127.0.0.1", "::1"},
			expectValid:       false,
		},
		{
			name:              "missing expected IP SAN",
			certHostnames:     []string{"api-int.example.com", "localhost", "::1"},
			expectedHostnames: []string{"api-int.example.com", "localhost", "127.0.0.1", "::1"},
			expectValid:       false,
		},
		{
			name:              "cert has extra SANs beyond expected",
			certHostnames:     []string{"api-int.example.com", "extra.host", "localhost", "127.0.0.1", "::1"},
			expectedHostnames: []string{"api-int.example.com", "localhost", "127.0.0.1", "::1"},
			expectValid:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			secret := makeSecret(tt.certHostnames)
			got := ctrl.isIRICertValid(secret, ca, tt.expectedHostnames)
			require.Equal(t, tt.expectValid, got)
		})
	}
}

// verifyIRICertificate checks that the IRI TLS certificate is signed by the current
// MCS CA and contains the expected SANs (apiInt hostname + localhost SANs).
func (f *fixture) verifyIRICertificate(t *testing.T) {
	t.Helper()

	iriSecret, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.InternalReleaseImageTLSSecretName, metav1.GetOptions{})
	require.NoError(t, err, "IRI TLS secret should exist")

	iriCertData := iriSecret.Data[corev1.TLSCertKey]
	require.NotEmpty(t, iriCertData, "IRI certificate data should not be empty")

	block, _ := pem.Decode(iriCertData)
	require.NotNil(t, block, "Should be able to decode IRI PEM certificate")

	iriCert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err, "Should be able to parse IRI certificate")

	// Verify the IRI cert is signed by the MCS CA
	caSecret, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.MachineConfigServerCAName, metav1.GetOptions{})
	require.NoError(t, err)
	caCertData := caSecret.Data[corev1.TLSCertKey]
	require.NotEmpty(t, caCertData, "CA certificate data should not be empty")

	caBlock, _ := pem.Decode(caCertData)
	require.NotNil(t, caBlock, "Should be able to decode CA PEM certificate")
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	require.NoError(t, err, "Should be able to parse CA certificate")

	err = iriCert.CheckSignatureFrom(caCert)
	require.NoError(t, err, "IRI certificate should be signed by the MCS CA")

	// Verify the IRI cert has the correct SANs (apiInt hostname + localhost SANs)
	expectedHostnames, err := f.controller.getIRIHostnames()
	require.NoError(t, err, "Should be able to get IRI hostnames")

	for _, hostname := range expectedHostnames {
		ip := net.ParseIP(hostname)
		if ip != nil {
			found := false
			for _, certIP := range iriCert.IPAddresses {
				if certIP.Equal(ip) {
					found = true
					break
				}
			}
			require.True(t, found, "IP %s should be present in IRI certificate SAN IP addresses", hostname)
		} else {
			found := false
			for _, dnsName := range iriCert.DNSNames {
				if dnsName == hostname {
					found = true
					break
				}
			}
			require.True(t, found, "Hostname %s should be present in IRI certificate SAN DNS names", hostname)
		}
	}

	t.Logf("Successfully verified IRI certificate: signed by MCS CA, correct SANs")
}

// Update the controller's indexers to capture the new secrets and configmaps
func (f *fixture) syncListers(t *testing.T) {
	signingSecret, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.MachineConfigServerCAName, metav1.GetOptions{})
	require.NoError(t, err)
	f.k8sI.Core().V1().Secrets().Informer().GetIndexer().Add(signingSecret)

	configMap, err := f.kubeClient.CoreV1().ConfigMaps(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.MachineConfigServerCAName, metav1.GetOptions{})
	require.NoError(t, err)
	f.k8sI.Core().V1().ConfigMaps().Informer().GetIndexer().Add(configMap)

	tlsSecret, err := f.kubeClient.CoreV1().Secrets(ctrlcommon.MCONamespace).Get(context.TODO(), ctrlcommon.MachineConfigServerTLSSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	f.k8sI.Core().V1().Secrets().Informer().GetIndexer().Add(tlsSecret)

	// Pick up the user-data secret updates made by the controller, as the informers would
	for _, namespace := range []string{ctrlcommon.MachineAPINamespace, ctrlcommon.ClusterAPINamespace} {
		userDataSecrets, err := f.kubeClient.CoreV1().Secrets(namespace).List(context.TODO(), metav1.ListOptions{})
		require.NoError(t, err)
		for i := range userDataSecrets.Items {
			f.k8sI.Core().V1().Secrets().Informer().GetIndexer().Add(&userDataSecrets.Items[i])
		}
	}
}
