package reconcilers

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-logr/logr"
	infrctrl "github.com/kubeflow/hub/pkg/inferenceservice-controller"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/opendatahub-io/odh-model-controller/internal/controller/constants"
	"github.com/opendatahub-io/odh-model-controller/internal/controller/utils"
)

var (
	errGetDSC                = errors.New("failed to get DataScienceCluster")
	errGetMRNamespaceFromDSC = errors.New("failed to get Model Registry Namespace from DataScienceCluster")
)

// mrNamespaceFields lists the DataScienceCluster paths that may hold the Model Registry
// namespace, in the order they are probed. DataScienceCluster v3 folded Model Registry into the
// AI Hub component and renamed the field; v1 and v2 use the legacy path. The operator converts
// between the two, so only the field belonging to the served version is present. Probing by field
// rather than by version number keeps this working across future API versions.
var mrNamespaceFields = [][]string{
	{"spec", "components", "aiHub", "instancesNamespace"},
	{"spec", "components", "modelregistry", "registriesNamespace"},
}

// modelRegistryNamespace reads the Model Registry namespace from a DataScienceCluster of any
// served version.
func modelRegistryNamespace(dsc *unstructured.Unstructured) (string, error) {
	for _, fields := range mrNamespaceFields {
		namespace, found, err := unstructured.NestedString(dsc.Object, fields...)
		if err != nil {
			return "", fmt.Errorf("%w: %w", errGetMRNamespaceFromDSC, err)
		}
		if found && namespace != "" {
			return namespace, nil
		}
	}

	return "", fmt.Errorf("%w: invalid namespace", errGetMRNamespaceFromDSC)
}

// Shared HTTP clients for Model Registry calls, built once so connections are
// reused across reconciles. A dedicated transport is used so that skipping TLS
// verification never leaks into http.DefaultClient.
var mrHTTPClients = map[bool]*http.Client{
	false: newModelRegistryHTTPClient(false),
	true:  newModelRegistryHTTPClient(true),
}

func newModelRegistryHTTPClient(skipTLSVerify bool) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if skipTLSVerify {
		transport.TLSClientConfig = &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // opt-in via MR_SKIP_TLS_VERIFY
			MinVersion:         tls.VersionTLS12,
		}
	}

	return &http.Client{
		Transport: transport,
		// Requests carry the controller credentials; never follow redirects.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func NewModelRegistryInferenceServiceReconciler(client client.Client, log logr.Logger, skipTLSVerify bool, bearerToken string) (*infrctrl.InferenceServiceController, error) {
	dscList, err := utils.ListUnstructuredByGroupKind(context.Background(), client, utils.GroupKind.DataScienceCluster)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errGetDSC, err)
	}

	if len(dscList.Items) != 1 {
		return nil, fmt.Errorf("%w: only one DataScienceCluster is allowed", errGetDSC)
	}

	mrNamespaceFromDSC, err := modelRegistryNamespace(&dscList.Items[0])
	if err != nil {
		return nil, err
	}

	log.Info("Model Registry Namespace from DataScienceCluster", "Namespace", mrNamespaceFromDSC)

	// The Model Registry endpoint must only be resolved from Services in the
	// namespace configured in the DataScienceCluster. The namespace label and the
	// URL annotation on the InferenceService are user-controlled, so their keys are
	// intentionally left empty to make the library ignore them.
	mrController := infrctrl.NewInferenceServiceController(
		client,
		log,
		false, // TLS settings are applied by OverrideHTTPClient below
		bearerToken,
		constants.ModelRegistryInferenceServiceIdLabel,
		constants.ModelRegistryRegisteredModelIdLabel,
		constants.ModelRegistryModelVersionIdLabel,
		"", // namespace label: not honored
		constants.ModelRegistryNameLabel,
		"", // URL annotation: not honored
		constants.ModelRegistryFinalizer,
		constants.ModelRegistryServiceAnnotation,
		mrNamespaceFromDSC,
	)
	mrController.OverrideHTTPClient(mrHTTPClients[skipTLSVerify])

	return mrController, nil
}
