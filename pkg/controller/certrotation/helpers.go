package certrotationcontroller

import (
	"encoding/json"
	"fmt"

	"github.com/vincent-petithory/dataurl"

	ctrlcommon "github.com/openshift/machine-config-operator/pkg/controller/common"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"
)

// userDataKeyForSecret returns the data key that holds the ignition stub of a user-data secret,
// and false if the secret cannot be a user-data secret.
func userDataKeyForSecret(secret *corev1.Secret) (string, bool) {
	switch secret.Namespace {
	case ctrlcommon.MachineAPINamespace:
		return ctrlcommon.UserDataKey, true
	case ctrlcommon.ClusterAPINamespace:
		// Cluster API bootstrap data secrets declare the format of their data. Other secrets in this
		// namespace, such as the cluster kubeconfig, also use the same data key but are not ignition.
		if string(secret.Data[ctrlcommon.CAPIUserDataFormatKey]) != ctrlcommon.CAPIUserDataFormatIgnition {
			return "", false
		}
		return ctrlcommon.CAPIUserDataKey, true
	default:
		return "", false
	}
}

func isUserDataSecret(secret corev1.Secret) bool {
	_, hasDerivedFromConfigMapLabel := secret.Labels[ctrlcommon.MachineConfigServerCAManagedByConfigMapKey]
	if hasDerivedFromConfigMapLabel {
		return false
	}
	// These secrets don't really have a label or not, so the determining factor is if they:
	// 1. have a user data field (userData for Machine API, value with an ignition format for Cluster API)
	// 2. is an ignition config
	userDataKey, ok := userDataKeyForSecret(&secret)
	if !ok {
		return false
	}
	userData, exists := secret.Data[userDataKey]
	if !exists {
		return false
	}
	// userData is an ignition config. To save the effort of multiple-version parsing, just parse it as a json
	var userDataIgn interface{}
	if err := json.Unmarshal(userData, &userDataIgn); err != nil {
		klog.Errorf("failed to unmarshal decoded user-data to json (secret %s/%s): %v, skipping secret", secret.Namespace, secret.Name, err)
		return false
	}
	userDataIgnMap, ok := userDataIgn.(map[string]interface{})
	if !ok {
		klog.Infof("user-data is not a JSON object, skipping secret %s/%s", secret.Namespace, secret.Name)
		return false
	}

	_, isIgn, err := unstructured.NestedMap(userDataIgnMap, ctrlcommon.IgnFieldIgnition)
	if !isIgn || err != nil {
		// Didn't find ignition in user-data, warn but continue
		klog.Infof("Unable to find ignition in user-data, skipping secret %s/%s", secret.Namespace, secret.Name)
		return false
	}
	return true
}

// setIgnitionCA returns the given ignition stub with its certificate authority replaced by the given
// CA bundle. Stubs with no or several certificate authorities cannot be modified automatically.
func setIgnitionCA(userData, caData []byte) ([]byte, error) {
	var userDataIgn interface{}
	if err := json.Unmarshal(userData, &userDataIgn); err != nil {
		return nil, fmt.Errorf("failed to unmarshal decoded user-data to json: %w", err)
	}
	userDataIgnMap, ok := userDataIgn.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("user-data is not a JSON object")
	}

	ignCAPath := []string{ctrlcommon.IgnFieldIgnition, "security", "tls", "certificateAuthorities"}
	caSlice, found, err := unstructured.NestedFieldNoCopy(userDataIgnMap, ignCAPath...)
	if err != nil {
		return nil, fmt.Errorf("failed to find certificateauthorities field in ignition: %w", err)
	}
	if !found {
		return nil, fmt.Errorf("certificateauthorities field not found in ignition")
	}
	cas, ok := caSlice.([]interface{})
	if !ok || len(cas) == 0 {
		return nil, fmt.Errorf("no CA found in certificateauthorities field in ignition")
	}
	if len(cas) > 1 {
		return nil, fmt.Errorf("additional CAs detected, cannot modify automatically. Aborting")
	}
	ca, ok := cas[0].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("unexpected certificateauthorities entry in ignition")
	}
	ca[ctrlcommon.IgnFieldSource] = dataurl.EncodeBytes(caData)

	updatedIgnition, err := json.Marshal(userDataIgnMap)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal updated ignition back to json: %w", err)
	}
	return updatedIgnition, nil
}
