package machinemanagement

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	machinev1beta1 "github.com/openshift/api/machine/v1beta1"
	fakemachineclientset "github.com/openshift/client-go/machine/clientset/versioned/fake"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	ctrlcommon "github.com/openshift/machine-config-operator/pkg/controller/common"
)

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

func newFakeDynamicClient(objects ...runtime.Object) *fakedynamic.FakeDynamicClient {
	return fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			ClusterAPIMachineSetGVR:        "MachineSetList",
			ClusterAPIMachineDeploymentGVR: "MachineDeploymentList",
		},
		objects...)
}

func failListReactor(err error) k8stesting.ReactionFunc {
	return func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, err
	}
}

func TestHasFunctionalClusterAPI(t *testing.T) {

	tests := []struct {
		name string
		// objects are the Cluster API objects known to the fake dynamic client
		objects []runtime.Object
		// listErrors makes listing the given resource fail with the given error
		listErrors map[string]error
		expected   bool
	}{
		{
			name:     "no Cluster API resources",
			expected: false,
		},
		{
			name:     "MachineSet in the Cluster API namespace",
			objects:  []runtime.Object{getCAPIMachineSet("worker-a")},
			expected: true,
		},
		{
			name:     "only a MachineDeployment in the Cluster API namespace",
			objects:  []runtime.Object{getCAPIMachineDeployment("worker")},
			expected: true,
		},
		{
			name: "Cluster API resources only in other namespaces",
			objects: []runtime.Object{
				getCAPIResource("MachineSet", "worker-a", ctrlcommon.MachineAPINamespace),
				getCAPIResource("MachineDeployment", "worker", "openshift-cluster-api-guests"),
			},
			expected: false,
		},
		{
			name: "Cluster API CRDs not installed",
			listErrors: map[string]error{
				"machinesets":        k8serrors.NewNotFound(ClusterAPIMachineSetGVR.GroupResource(), ""),
				"machinedeployments": k8serrors.NewNotFound(ClusterAPIMachineDeploymentGVR.GroupResource(), ""),
			},
			expected: false,
		},
		{
			name:       "listing fails",
			objects:    []runtime.Object{getCAPIMachineSet("worker-a")},
			listErrors: map[string]error{"machinesets": fmt.Errorf("connection refused"), "machinedeployments": fmt.Errorf("connection refused")},
			expected:   false,
		},
		{
			name:       "MachineSet listing fails but a MachineDeployment exists",
			objects:    []runtime.Object{getCAPIMachineDeployment("worker")},
			listErrors: map[string]error{"machinesets": fmt.Errorf("connection refused")},
			expected:   true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dynamicClient := newFakeDynamicClient(test.objects...)
			for resource, err := range test.listErrors {
				dynamicClient.PrependReactor("list", resource, failListReactor(err))
			}
			require.Equal(t, test.expected, HasFunctionalClusterAPI(context.TODO(), dynamicClient))
		})
	}
}

func TestHasFunctionalMachineAPI(t *testing.T) {
	tests := []struct {
		name     string
		objects  []runtime.Object
		listErr  error
		expected bool
	}{
		{
			name:     "no MachineSets",
			expected: false,
		},
		{
			name:     "MachineSet in the Machine API namespace",
			objects:  []runtime.Object{getMachineSet("worker-a")},
			expected: true,
		},
		{
			name:     "Machine API CRDs not installed",
			listErr:  k8serrors.NewNotFound(machinev1beta1.Resource("machinesets"), ""),
			expected: false,
		},
		{
			name:     "listing fails",
			objects:  []runtime.Object{getMachineSet("worker-a")},
			listErr:  fmt.Errorf("connection refused"),
			expected: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			machineClient := fakemachineclientset.NewSimpleClientset(test.objects...)
			if test.listErr != nil {
				machineClient.PrependReactor("list", "machinesets", failListReactor(test.listErr))
			}
			require.Equal(t, test.expected, HasFunctionalMachineAPI(context.TODO(), machineClient))
		})
	}
}
