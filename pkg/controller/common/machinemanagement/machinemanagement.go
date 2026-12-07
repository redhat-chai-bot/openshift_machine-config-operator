// Package machinemanagement detects which machine management APIs, Machine API
// (machine.openshift.io) and Cluster API (cluster.x-k8s.io), provision machines in the cluster.
// Machines provisioned by either boot from user-data secrets that the MCO keeps up to date.
package machinemanagement

import (
	"context"
	"errors"

	machinev1beta1 "github.com/openshift/api/machine/v1beta1"
	machineclientset "github.com/openshift/client-go/machine/clientset/versioned"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/klog/v2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	ctrlcommon "github.com/openshift/machine-config-operator/pkg/controller/common"
)

// Cluster API resources whose presence means the cluster provisions machines through Cluster API.
var (
	ClusterAPIMachineSetGVR        = clusterv1.GroupVersion.WithResource("machinesets")
	ClusterAPIMachineDeploymentGVR = clusterv1.GroupVersion.WithResource("machinedeployments")
)

// HasFunctionalMachineAPI returns true if there is at least one Machine API MachineSet in the
// Machine API namespace. Any error, including the Machine API CRDs not being installed, means
// Machine API is not considered functional.
func HasFunctionalMachineAPI(ctx context.Context, machineClient machineclientset.Interface) bool {
	// Only existence matters, so avoid fetching the whole list
	machinesets, err := machineClient.MachineV1beta1().MachineSets(ctrlcommon.MachineAPINamespace).List(ctx, metav1.ListOptions{Limit: 1})
	if err != nil {
		logListError(machinev1beta1.Resource("machinesets"), ctrlcommon.MachineAPINamespace, err)
		return false
	}
	return len(machinesets.Items) != 0
}

// HasFunctionalClusterAPI returns true if there is at least one Cluster API MachineSet or
// MachineDeployment in the Cluster API namespace. Any error, including the Cluster API CRDs
// not being installed, means Cluster API is not considered functional. A missing Cluster API
// namespace lists as empty.
func HasFunctionalClusterAPI(ctx context.Context, dynamicClient dynamic.Interface) bool {
	for _, gvr := range []schema.GroupVersionResource{ClusterAPIMachineSetGVR, ClusterAPIMachineDeploymentGVR} {
		// Only existence matters, so avoid fetching the whole list
		list, err := dynamicClient.Resource(gvr).Namespace(ctrlcommon.ClusterAPINamespace).List(ctx, metav1.ListOptions{Limit: 1})
		if err != nil {
			logListError(gvr.GroupResource(), ctrlcommon.ClusterAPINamespace, err)
			continue
		}
		if len(list.Items) != 0 {
			return true
		}
	}
	return false
}

// logListError logs a failure to list machine management resources. These checks are repeated,
// so expected failures are only logged at a debug level: the CRDs are missing on clusters that do
// not have that API, and the context is cancelled on shutdown.
func logListError(resource schema.GroupResource, namespace string, err error) {
	if k8serrors.IsNotFound(err) || errors.Is(err, context.Canceled) {
		klog.V(4).Infof("Unable to list %s in namespace %s: %v", resource, namespace, err)
		return
	}
	klog.Warningf("Error listing %s in namespace %s: %v", resource, namespace, err)
}
