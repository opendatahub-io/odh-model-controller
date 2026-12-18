/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package llm

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	kservev1alpha2 "github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
	kserveutils "github.com/kserve/kserve/pkg/utils"
	kuadrantv1 "github.com/kuadrant/kuadrant-operator/api/v1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	istioclientv1alpha3 "istio.io/client-go/pkg/apis/networking/v1alpha3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlbuilder "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/opendatahub-io/odh-model-controller/internal/controller/comparators"
	"github.com/opendatahub-io/odh-model-controller/internal/controller/constants"
	"github.com/opendatahub-io/odh-model-controller/internal/controller/processors"
	"github.com/opendatahub-io/odh-model-controller/internal/controller/resources"
	"github.com/opendatahub-io/odh-model-controller/internal/controller/utils"
	"github.com/opendatahub-io/odh-model-controller/internal/informercache"
)

// Kuadrant excludes pods carrying this label, regardless of its value. Use a
// controller-specific value so cleanup preserves opt-outs with other values.
const gatewayScrapeIgnoreLabel = "istio-prometheus-ignore"
const gatewayScrapeIgnoreOwner = "odh-model-controller"
const kuadrantIstioPodMonitorName = "istio-pod-monitor"
const gatewayPodLabel = "gateway.networking.k8s.io/gateway-name"
const gatewayMetricsPort = "metrics"
const gatewayMetricsPortNumber = 15020
const gatewayMetricsPath = "/stats/prometheus"

// GatewayReconciler reconciles Gateway resources to create EnvoyFilter and AuthPolicy
// independently of LLMInferenceService lifecycle. This ensures that TLS configuration
// for Authorino is available even when no models are deployed.
type GatewayReconciler struct {
	client.Client
	Recorder          events.EventRecorder
	Scheme            *runtime.Scheme
	envoyFilterLoader resources.EnvoyFilterTemplateLoader
	envoyFilterStore  resources.EnvoyFilterStore
	authPolicyLoader  resources.AuthPolicyTemplateLoader
	authPolicyStore   resources.AuthPolicyStore
	deltaProcessor    processors.DeltaProcessor
}

func NewGatewayReconciler(client client.Client, scheme *runtime.Scheme, recorder events.EventRecorder) *GatewayReconciler {
	return &GatewayReconciler{
		Client:            client,
		Recorder:          recorder,
		Scheme:            scheme,
		envoyFilterLoader: resources.NewKServeEnvoyFilterTemplateLoader(client),
		envoyFilterStore:  resources.NewClientEnvoyFilterStore(client),
		authPolicyLoader:  resources.NewKServeAuthPolicyTemplateLoader(client),
		authPolicyStore:   resources.NewClientAuthPolicyStore(client),
		deltaProcessor:    processors.NewDeltaProcessor(),
	}
}

// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=networking.istio.io,resources=envoyfilters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kuadrant.io,resources=authpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=podmonitors,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch

func (r *GatewayReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("Gateway", req.Name, "namespace", req.Namespace)

	gateway := &gatewayapiv1.Gateway{}
	if err := r.Client.Get(ctx, req.NamespacedName, gateway); err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(1).Info("Gateway not found, resources owned by Gateway will be garbage collected")
			return ctrl.Result{}, nil
		}
		logger.Error(err, "Unable to fetch Gateway")
		return ctrl.Result{}, err
	}

	if !gateway.GetDeletionTimestamp().IsZero() {
		logger.V(1).Info("Gateway being deleted, skipping reconciliation")
		return ctrl.Result{}, nil
	}

	referencedByLLMService, err := r.isGatewayReferencedByLLMService(ctx, gateway)
	if err != nil {
		logger.Error(err, "Unable to determine if Gateway is referenced by LLMInferenceService")
		return ctrl.Result{}, err
	}
	// A failed auth reconcile must not prevent restoring or releasing scraping.
	authErr := r.reconcileGatewayAuth(ctx, logger, gateway, referencedByLLMService)
	monitoringErr := r.reconcileGatewayMonitoring(ctx, logger, gateway, referencedByLLMService && gateway.Labels[constants.RhoaiObservabilityLabel] != "false")
	if err := errors.Join(authErr, monitoringErr); err != nil {
		return ctrl.Result{}, err
	}
	logger.V(1).Info("Successfully reconciled Gateway resources")
	return ctrl.Result{}, nil
}

func (r *GatewayReconciler) reconcileGatewayAuth(ctx context.Context, logger logr.Logger, gateway *gatewayapiv1.Gateway, referencedByLLMService bool) error {
	gatewayInUse := utils.IsAuthorinoTLSBootstrapEnabled(gateway) || referencedByLLMService
	shouldCreateEnvoyFilter := gatewayInUse && utils.ShouldCreateEnvoyFilterForGateway(gateway)
	shouldCreateAuthPolicy := gatewayInUse && !utils.IsExplicitlyUnmanaged(gateway) && !utils.IsOwnedByPlatformController(gateway)

	if shouldCreateEnvoyFilter {
		if err := r.reconcileEnvoyFilter(ctx, logger, gateway); err != nil && !meta.IsNoMatchError(err) {
			r.Recorder.Eventf(gateway, nil, corev1.EventTypeWarning, "ReconcileError", "Reconcile", "Failed to reconcile EnvoyFilter: %v", err)
			return err
		}
	} else {
		if err := r.deleteEnvoyFilterIfManaged(ctx, logger, gateway); err != nil && !meta.IsNoMatchError(err) {
			r.Recorder.Eventf(gateway, nil, corev1.EventTypeWarning, "ReconcileError", "Reconcile", "Failed to delete EnvoyFilter: %v", err)
			return err
		}
	}

	if shouldCreateAuthPolicy {
		if err := r.reconcileAuthPolicy(ctx, logger, gateway); err != nil && !meta.IsNoMatchError(err) {
			r.Recorder.Eventf(gateway, nil, corev1.EventTypeWarning, "ReconcileError", "Reconcile", "Failed to reconcile AuthPolicy: %v", err)
			return err
		}
	} else {
		if err := r.deleteAuthPolicyIfManaged(ctx, logger, gateway); err != nil && !meta.IsNoMatchError(err) {
			r.Recorder.Eventf(gateway, nil, corev1.EventTypeWarning, "ReconcileError", "Reconcile", "Failed to delete AuthPolicy: %v", err)
			return err
		}
	}

	return nil
}

func (r *GatewayReconciler) reconcileGatewayMonitoring(ctx context.Context, logger logr.Logger, gateway *gatewayapiv1.Gateway, enabled bool) error {
	if enabled {
		err := r.reconcileGatewayPodMonitor(ctx, logger, gateway)
		if meta.IsNoMatchError(err) {
			// Never leave Kuadrant excluded if our monitoring API is absent.
			return r.reconcileGatewayScrapeExclusion(ctx, gateway, false)
		}
		if err != nil {
			r.Recorder.Eventf(gateway, nil, corev1.EventTypeWarning, "ReconcileError", "Reconcile", "Failed to reconcile gateway PodMonitor: %v", err)
		}
		return err
	}

	// If clearing the exclusion fails, retain the current scraper while retrying.
	if err := r.reconcileGatewayScrapeExclusion(ctx, gateway, false); err != nil {
		return err
	}
	if err := r.deleteGatewayPodMonitorIfManaged(ctx, logger, gateway); err != nil && !meta.IsNoMatchError(err) {
		r.Recorder.Eventf(gateway, nil, corev1.EventTypeWarning, "ReconcileError", "Reconcile", "Failed to delete gateway PodMonitor: %v", err)
		return err
	}
	return nil
}

func (r *GatewayReconciler) reconcileEnvoyFilter(ctx context.Context, logger logr.Logger, gateway *gatewayapiv1.Gateway) error {
	logger.V(1).Info("Reconciling EnvoyFilter for Gateway")

	kuadrantNamespace := utils.GetKuadrantNamespace(ctx, r.Client)
	if !utils.IsAuthorinoTLSEnabled(ctx, r.Client, kuadrantNamespace) {
		logger.V(1).Info("Authorino TLS is not enabled, skipping EnvoyFilter creation")
		return nil
	}

	envoyFilterName := constants.GetGatewayEnvoyFilterName(gateway.Name)
	existing, err := r.envoyFilterStore.Get(ctx, types.NamespacedName{
		Name:      envoyFilterName,
		Namespace: gateway.Namespace,
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get existing EnvoyFilter: %w", err)
	}

	desired, err := r.envoyFilterLoader.Load(ctx, gateway.Namespace, gateway.Name)
	if err != nil {
		return fmt.Errorf("failed to load EnvoyFilter template: %w", err)
	}

	delta := r.deltaProcessor.ComputeDelta(comparators.GetEnvoyFilterComparator(), desired, existing)

	if !delta.HasChanges() {
		logger.V(1).Info("No changes detected for EnvoyFilter", "name", envoyFilterName)
		return nil
	}

	if delta.IsAdded() {
		logger.Info("Creating EnvoyFilter", "name", envoyFilterName)
		if err := controllerutil.SetControllerReference(gateway, desired, r.Scheme); err != nil {
			return fmt.Errorf("failed to set controller reference: %w", err)
		}
		if err := r.envoyFilterStore.Create(ctx, desired); err != nil {
			return fmt.Errorf("failed to create EnvoyFilter: %w", err)
		}
	} else if delta.IsUpdated() {
		logger.Info("Updating EnvoyFilter", "name", envoyFilterName)
		if err := controllerutil.SetControllerReference(gateway, desired, r.Scheme); err != nil {
			return fmt.Errorf("failed to set controller reference: %w", err)
		}
		if err := r.envoyFilterStore.Update(ctx, desired); err != nil {
			return fmt.Errorf("failed to update EnvoyFilter: %w", err)
		}
	}

	return nil
}

func (r *GatewayReconciler) reconcileAuthPolicy(ctx context.Context, logger logr.Logger, gateway *gatewayapiv1.Gateway) error {
	logger.V(1).Info("Reconciling AuthPolicy for Gateway")

	authPolicyName := constants.GetAuthPolicyName(gateway.Name)
	existing, err := r.authPolicyStore.Get(ctx, types.NamespacedName{
		Name:      authPolicyName,
		Namespace: gateway.Namespace,
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get existing AuthPolicy: %w", err)
	}

	if existing != nil && !utils.IsManagedByOpenDataHub(existing) {
		logger.V(1).Info("Skipping AuthPolicy reconciliation - not managed by odh-model-controller", "name", authPolicyName)
		return nil
	}

	audiences := utils.GetAuthAudience(ctx, r.Client, constants.KubernetesAudience)

	objectiveExpression := constants.DefaultObjectiveExpression
	if customExpr, ok := gateway.Annotations[constants.AuthPolicyObjectiveExpressionAnnotation]; ok && customExpr != "" {
		objectiveExpression = customExpr
	}

	gridOptions := []resources.ObjectOption{
		resources.WithLabels(map[string]string{"app.kubernetes.io/name": "llminferenceservice-auth"}),
		resources.WithAudiences(audiences), resources.WithObjectiveExpression(objectiveExpression),
	}
	gridConfig, gridConfigErr := GridConfigFromGateway(gateway)
	if gridConfigErr != nil {
		// Rebuild without the exception before reporting invalid configuration.
		logger.Error(gridConfigErr, "Invalid Gateway Grid configuration")
	} else if gridConfig != nil {
		if cert := gridConfig.ClientCertificate; cert != nil {
			// GridConfigFromGateway already resolved the listener, so the port is known.
			port, _ := gridClientCertificatePort(gateway, cert.Listener)
			gridOptions = append(gridOptions, resources.WithGridClientCertificate(gridConfig.Namespace, gridConfig.ServiceAccount, cert.SiteName, int32(port)))
		}
		gridOptions = append(gridOptions, resources.WithGridFlowControlHeaders(gridConfig.Namespace, gridConfig.ServiceAccount))
	}
	desired, err := r.authPolicyLoader.Load(ctx, resources.AuthPolicyTarget{
		Kind:               "Gateway",
		Name:               gateway.Name,
		Namespace:          gateway.Namespace,
		AuthType:           constants.UserDefined,
		ModelRoutingHeader: utils.GetModelRoutingHeader(ctx, r.Client),
	},
		gridOptions...,
	)
	if err != nil {
		return fmt.Errorf("failed to load AuthPolicy template: %w", err)
	}

	delta := r.deltaProcessor.ComputeDelta(comparators.GetAuthPolicyComparator(), desired, existing)

	if !delta.HasChanges() {
		logger.V(1).Info("No changes detected for AuthPolicy", "name", authPolicyName)
		return gridConfigErr
	}

	if delta.IsAdded() {
		logger.Info("Creating AuthPolicy", "name", authPolicyName)
		if err := controllerutil.SetControllerReference(gateway, desired, r.Scheme); err != nil {
			return fmt.Errorf("failed to set controller reference: %w", err)
		}
		if err := r.authPolicyStore.Create(ctx, desired); err != nil {
			return fmt.Errorf("failed to create AuthPolicy: %w", err)
		}
	} else if delta.IsUpdated() {
		logger.Info("Updating AuthPolicy", "name", authPolicyName)
		if err := controllerutil.SetControllerReference(gateway, desired, r.Scheme); err != nil {
			return fmt.Errorf("failed to set controller reference: %w", err)
		}
		utils.MergeUserLabelsAndAnnotations(desired, existing)
		if err := r.authPolicyStore.Update(ctx, desired); err != nil {
			return fmt.Errorf("failed to update AuthPolicy: %w", err)
		}
	}

	return gridConfigErr
}

func (r *GatewayReconciler) deleteEnvoyFilterIfManaged(ctx context.Context, logger logr.Logger, gateway *gatewayapiv1.Gateway) error {
	envoyFilterName := constants.GetGatewayEnvoyFilterName(gateway.Name)

	existing, err := r.envoyFilterStore.Get(ctx, types.NamespacedName{
		Name:      envoyFilterName,
		Namespace: gateway.Namespace,
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get existing EnvoyFilter: %w", err)
	}

	if !utils.IsManagedByOpenDataHub(existing) {
		logger.V(1).Info("Skipping EnvoyFilter deletion - not managed by odh-model-controller", "name", envoyFilterName)
		return nil
	}

	logger.Info("Deleting EnvoyFilter", "name", envoyFilterName)
	if err := r.envoyFilterStore.Remove(ctx, types.NamespacedName{
		Name:      envoyFilterName,
		Namespace: gateway.Namespace,
	}); err != nil {
		return fmt.Errorf("failed to delete EnvoyFilter: %w", err)
	}

	return nil
}

func (r *GatewayReconciler) deleteAuthPolicyIfManaged(ctx context.Context, logger logr.Logger, gateway *gatewayapiv1.Gateway) error {
	authPolicyName := constants.GetAuthPolicyName(gateway.Name)

	existing, err := r.authPolicyStore.Get(ctx, types.NamespacedName{
		Name:      authPolicyName,
		Namespace: gateway.Namespace,
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get existing AuthPolicy: %w", err)
	}

	if !utils.IsManagedByOpenDataHub(existing) {
		logger.V(1).Info("Skipping AuthPolicy deletion - not managed by odh-model-controller", "name", authPolicyName)
		return nil
	}

	logger.Info("Deleting AuthPolicy", "name", authPolicyName)
	if err := r.authPolicyStore.Remove(ctx, types.NamespacedName{
		Name:      authPolicyName,
		Namespace: gateway.Namespace,
	}); err != nil {
		return fmt.Errorf("failed to delete AuthPolicy: %w", err)
	}

	return nil
}

// kuadrantScrapeTemplate returns the rendered Istio template only if both monitors
// can scrape it and the Kuadrant selector honors the exclusion label.
func (r *GatewayReconciler) kuadrantScrapeTemplate(ctx context.Context, gateway *gatewayapiv1.Gateway) (*corev1.PodTemplateSpec, error) {
	monitor := &monitoringv1.PodMonitor{}
	key := client.ObjectKey{Namespace: gateway.Namespace, Name: kuadrantIstioPodMonitorName}
	if err := r.Client.Get(ctx, key, monitor); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if ns := monitor.Spec.NamespaceSelector; !ns.Any && len(ns.MatchNames) != 0 && !slices.Contains(ns.MatchNames, gateway.Namespace) {
		return nil, nil
	}
	selector, err := metav1.LabelSelectorAsSelector(&monitor.Spec.Selector)
	if err != nil || !slices.ContainsFunc(monitor.Spec.Selector.MatchExpressions, func(req metav1.LabelSelectorRequirement) bool {
		return req.Key == gatewayScrapeIgnoreLabel && req.Operator == metav1.LabelSelectorOpDoesNotExist
	}) {
		return nil, nil
	}
	template, err := r.gatewayMetricsTemplate(ctx, gateway)
	if err != nil || template == nil {
		return nil, err
	}
	endpoints := monitor.Spec.PodMetricsEndpoints
	if len(endpoints) != 1 || !matchesKuadrantEndpoint(endpoints[0], template) {
		return nil, nil
	}
	// Match the labels Istio actually renders, ignoring the marker we manage.
	podLabels := maps.Clone(template.Labels)
	delete(podLabels, gatewayScrapeIgnoreLabel)
	if !selector.Matches(labels.Set(podLabels)) {
		return nil, nil
	}
	return template, nil
}

func (r *GatewayReconciler) gatewayMetricsTemplate(ctx context.Context, gateway *gatewayapiv1.Gateway) (*corev1.PodTemplateSpec, error) {
	deployments := &appsv1.DeploymentList{}
	if err := r.Client.List(ctx, deployments, client.InNamespace(gateway.Namespace), client.MatchingLabels{gatewayPodLabel: gateway.Name}); err != nil {
		return nil, fmt.Errorf("failed to list Gateway Deployments: %w", err)
	}
	var template *corev1.PodTemplateSpec
	for i := range deployments.Items {
		deployment := &deployments.Items[i]
		if !slices.ContainsFunc(deployment.OwnerReferences, func(owner metav1.OwnerReference) bool {
			return owner.UID == gateway.UID && owner.Kind == "Gateway" && owner.Name == gateway.Name
		}) {
			continue
		}
		if template != nil || !deployment.DeletionTimestamp.IsZero() {
			return nil, nil
		}
		template = &deployment.Spec.Template
	}
	if template == nil || template.Labels[gatewayPodLabel] != gateway.Name || template.Labels["gateway.istio.io/managed"] != "istio.io-gateway-controller" {
		return nil, nil
	}
	for _, container := range template.Spec.Containers {
		if container.Name == "istio-proxy" && slices.ContainsFunc(container.Ports, func(port corev1.ContainerPort) bool {
			return port.Name == gatewayMetricsPort && port.ContainerPort == gatewayMetricsPortNumber && port.Protocol == corev1.ProtocolTCP
		}) {
			return template, nil
		}
	}
	return nil, nil
}

//nolint:staticcheck // Older PodMonitor CRDs can populate deprecated transport fields.
func matchesKuadrantEndpoint(endpoint monitoringv1.PodMetricsEndpoint, template *corev1.PodTemplateSpec) bool {
	hasLegacyPort := endpoint.TargetPort != nil
	// OpenShift may default an unused bearerTokenSecret to an empty reference.
	if token := endpoint.BearerTokenSecret; token != nil && token.Name == "" && token.Key == "" {
		endpoint.BearerTokenSecret = nil
	}
	if endpoint.Path != gatewayMetricsPath || ptr.Deref(endpoint.Scheme, "http") != "http" ||
		hasLegacyPort || len(endpoint.Params) != 0 || len(endpoint.MetricRelabelConfigs) != 0 ||
		!reflect.DeepEqual(endpoint.HTTPConfigWithProxy, monitoringv1.HTTPConfigWithProxy{}) {
		return false
	}
	if endpoint.Port != nil || endpoint.PortNumber != nil {
		return len(endpoint.RelabelConfigs) == 0 &&
			(endpoint.Port != nil && *endpoint.Port == gatewayMetricsPort ||
				endpoint.Port == nil && *endpoint.PortNumber == gatewayMetricsPortNumber)
	}
	// Kuadrant release-v1.4 uses annotation-based address relabeling, rather
	// than a named port. Accept its target rules, not arbitrary custom relabeling.
	return template.Annotations["prometheus.io/port"] == "15020" &&
		template.Annotations["prometheus.io/scrape"] != "" && matchesKuadrantRelabeling(endpoint.RelabelConfigs)
}

func matchesKuadrantRelabeling(rules []monitoringv1.RelabelConfig) bool {
	addressSources := []monitoringv1.LabelName{"__meta_kubernetes_pod_annotation_prometheus_io_port", "__meta_kubernetes_pod_ip"}
	expected := []monitoringv1.RelabelConfig{
		{Action: "keep", SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_pod_container_name"}, Regex: "istio-proxy"},
		{Action: "keep", SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_pod_annotationpresent_prometheus_io_scrape"}},
		{Action: "replace", SourceLabels: addressSources, TargetLabel: "__address__", Regex: `(\d+);(([A-Fa-f0-9]{1,4}::?){1,7}[A-Fa-f0-9]{1,4})`, Replacement: ptr.To(`[$2]:$1`)},
		{Action: "replace", SourceLabels: addressSources, TargetLabel: "__address__", Regex: `(\d+);((([0-9]+?)(\.|$)){4})`, Replacement: ptr.To(`$2:$1`)},
		{Action: "labeldrop", Regex: "__meta_kubernetes_pod_label_(.+)"},
		{Action: "replace", SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_namespace"}, TargetLabel: "namespace"},
		{Action: "replace", SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_pod_name"}, TargetLabel: "pod_name"},
	}
	return slices.EqualFunc(rules, expected, func(actual, want monitoringv1.RelabelConfig) bool {
		if want.TargetLabel == "__address__" {
			// The legacy producer double-escapes backslashes in its address regexes.
			actual.Regex = strings.ReplaceAll(actual.Regex, `\\`, `\`)
		}
		return reflect.DeepEqual(actual, want)
	})
}

func (r *GatewayReconciler) reconcileGatewayPodMonitor(ctx context.Context, logger logr.Logger, gateway *gatewayapiv1.Gateway) error {
	logger.V(1).Info("Reconciling PodMonitor for Gateway")

	podMonitorName := constants.GetGatewayPodMonitorName(gateway.Name)
	existing := &monitoringv1.PodMonitor{}
	err := r.Client.Get(ctx, types.NamespacedName{
		Name:      podMonitorName,
		Namespace: gateway.Namespace,
	}, existing)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get existing PodMonitor: %w", err)
	}
	if err != nil {
		existing = nil
	}

	if existing != nil && !utils.IsManagedByOpenDataHub(existing) {
		logger.V(1).Info("Skipping PodMonitor reconciliation - not managed by odh-model-controller", "name", podMonitorName)
		return r.reconcileGatewayScrapeExclusion(ctx, gateway, false)
	}

	template, err := r.kuadrantScrapeTemplate(ctx, gateway)
	if err != nil {
		return fmt.Errorf("failed to check the gateway scrape handoff: %w", err)
	}
	infra := gateway.Spec.Infrastructure
	excluded := false
	if infra != nil {
		_, excluded = infra.Labels[gatewayScrapeIgnoreLabel]
	}
	var renderedExclusion bool
	if template != nil {
		_, renderedExclusion = template.Labels[gatewayScrapeIgnoreLabel]
	}
	if err := r.applyGatewayPodMonitor(ctx, logger, gateway, existing, excluded && renderedExclusion); err != nil {
		return err
	}
	if template == nil {
		return r.reconcileGatewayScrapeExclusion(ctx, gateway, false)
	}
	if excluded {
		return nil
	}
	if infra != nil && len(infra.Labels) >= 8 {
		logger.V(1).Info("Keeping the filtered PodMonitor because the Gateway infrastructure label map is full")
		return nil
	}
	// The Deployment watch triggers another reconcile once Istio renders the exclusion.
	return r.reconcileGatewayScrapeExclusion(ctx, gateway, true)
}

func (r *GatewayReconciler) applyGatewayPodMonitor(ctx context.Context, logger logr.Logger, gateway *gatewayapiv1.Gateway, existing *monitoringv1.PodMonitor, fullScrape bool) error {
	desired := r.desiredGatewayPodMonitor(gateway)
	if fullScrape {
		desired.Spec.PodMetricsEndpoints[0].MetricRelabelConfigs = nil
	}
	podMonitorName := desired.Name
	comparator := comparators.GetPodMonitorComparator()
	delta := r.deltaProcessor.ComputeDelta(comparator, desired, existing)

	if !delta.HasChanges() {
		logger.V(1).Info("No changes detected for PodMonitor", "name", podMonitorName)
		return nil
	}

	if delta.IsAdded() {
		logger.Info("Creating PodMonitor", "name", podMonitorName)
		if err := controllerutil.SetControllerReference(gateway, desired, r.Scheme); err != nil {
			return fmt.Errorf("failed to set controller reference: %w", err)
		}
		if err := r.Client.Create(ctx, desired); err != nil {
			return fmt.Errorf("failed to create PodMonitor: %w", err)
		}
	} else if delta.IsUpdated() {
		logger.Info("Updating PodMonitor", "name", podMonitorName)
		updated := existing.DeepCopy()
		updated.Spec = desired.Spec
		if err := controllerutil.SetControllerReference(gateway, updated, r.Scheme); err != nil {
			return fmt.Errorf("failed to set controller reference: %w", err)
		}
		if err := r.Client.Update(ctx, updated); err != nil {
			return fmt.Errorf("failed to update PodMonitor: %w", err)
		}
	}

	return nil
}

// reconcileGatewayScrapeExclusion makes our PodMonitor the sole scraper. Explicit
// infrastructure labels reach pods even when OpenShift disables Gateway metadata
// inheritance. Updating their source also covers pod replacement.
func (r *GatewayReconciler) reconcileGatewayScrapeExclusion(ctx context.Context, gateway *gatewayapiv1.Gateway, enabled bool) error {
	before := gateway.DeepCopy()
	changed := false
	if enabled {
		if gateway.Spec.Infrastructure == nil {
			gateway.Spec.Infrastructure = &gatewayapiv1.GatewayInfrastructure{}
		}
		infra := gateway.Spec.Infrastructure
		if infra.Labels == nil {
			infra.Labels = make(map[gatewayapiv1.LabelKey]gatewayapiv1.LabelValue)
		}
		if _, exists := infra.Labels[gatewayScrapeIgnoreLabel]; !exists {
			infra.Labels[gatewayScrapeIgnoreLabel] = gatewayScrapeIgnoreOwner
			changed = true
		}
	} else if infra := gateway.Spec.Infrastructure; infra != nil && infra.Labels[gatewayScrapeIgnoreLabel] == gatewayScrapeIgnoreOwner {
		delete(infra.Labels, gatewayScrapeIgnoreLabel)
		changed = true
	}
	if !changed {
		return nil
	}
	if err := r.Client.Patch(ctx, gateway, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("failed to reconcile gateway scrape exclusion: %w", err)
	}
	return nil
}

func (r *GatewayReconciler) deleteGatewayPodMonitorIfManaged(ctx context.Context, logger logr.Logger, gateway *gatewayapiv1.Gateway) error {
	podMonitorName := constants.GetGatewayPodMonitorName(gateway.Name)

	existing := &monitoringv1.PodMonitor{}
	if err := r.Client.Get(ctx, types.NamespacedName{
		Name:      podMonitorName,
		Namespace: gateway.Namespace,
	}, existing); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get existing PodMonitor: %w", err)
	}

	if !utils.IsManagedByOpenDataHub(existing) {
		logger.V(1).Info("Skipping PodMonitor deletion - not managed by odh-model-controller", "name", podMonitorName)
		return nil
	}

	logger.Info("Deleting PodMonitor", "name", podMonitorName)
	if err := r.Client.Delete(ctx, existing); err != nil {
		return fmt.Errorf("failed to delete PodMonitor: %w", err)
	}

	return nil
}

// desiredGatewayPodMonitor returns the desired PodMonitor for scraping Istio/Envoy metrics
// from inference gateway pods. The llm_isvc_gateway="true" sentinel label is added via
// relabeling to disambiguate these metrics from unrelated gateways in dashboard queries.
func (r *GatewayReconciler) desiredGatewayPodMonitor(gateway *gatewayapiv1.Gateway) *monitoringv1.PodMonitor {
	return &monitoringv1.PodMonitor{
		ObjectMeta: metav1.ObjectMeta{
			Name:      constants.GetGatewayPodMonitorName(gateway.Name),
			Namespace: gateway.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/component":      "llm-monitoring",
				"app.kubernetes.io/part-of":        "llminferenceservice",
				"app.kubernetes.io/managed-by":     "odh-model-controller",
				"monitoring.opendatahub.io/scrape": "true",
			},
		},
		Spec: monitoringv1.PodMonitorSpec{
			Selector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					gatewayPodLabel: gateway.Name,
				},
			},
			PodMetricsEndpoints: []monitoringv1.PodMetricsEndpoint{
				{
					Port: ptr.To(gatewayMetricsPort),
					Path: gatewayMetricsPath,
					// Istio exposes stats on port 15020 via plain HTTP regardless of
					// whether the gateway listeners use TLS or not.
					Scheme: ptr.To(monitoringv1.Scheme("http")),
					RelabelConfigs: []monitoringv1.RelabelConfig{
						{
							SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_pod_label_gateway_networking_k8s_io_gateway_name"},
							Action:       "replace",
							TargetLabel:  "gateway_name",
						},
						{
							Replacement: ptr.To("true"),
							TargetLabel: "llm_isvc_gateway",
						},
					},
					MetricRelabelConfigs: []monitoringv1.RelabelConfig{{
						SourceLabels: []monitoringv1.LabelName{"__name__"},
						Regex:        "istio_requests_total|istio_request_duration_milliseconds_(bucket|sum|count)|istio_request_bytes_(bucket|sum|count)|istio_response_bytes_(bucket|sum|count)",
						Action:       "keep",
					}},
				},
			},
		},
	}
}

// isGatewayReferencedByLLMService checks whether the given gateway is the default gateway
// (from ConfigMap or hardcoded fallback) or is explicitly referenced by at least one
// LLMInferenceService (directly or via BaseRef configs). This prevents creating
// EnvoyFilter/AuthPolicy on gateways unrelated to LLM inference.
func (r *GatewayReconciler) isGatewayReferencedByLLMService(ctx context.Context, gateway *gatewayapiv1.Gateway) (bool, error) {
	defaultNs, defaultName, err := utils.GetDefaultGatewayRef(ctx, r.Client)
	if err != nil {
		defaultNs = constants.DefaultGatewayNamespace
		defaultName = constants.DefaultGatewayName
	}
	if gateway.Name == defaultName && gateway.Namespace == defaultNs {
		return true, nil
	}

	llmSvcList := &kservev1alpha2.LLMInferenceServiceList{}
	if err := r.Client.List(ctx, llmSvcList); err != nil {
		return false, fmt.Errorf("failed to list LLMInferenceServices: %w", err)
	}

	for i := range llmSvcList.Items {
		if kserveutils.GetForceStopRuntime(&llmSvcList.Items[i]) {
			continue
		}
		for _, ref := range r.getEffectiveGatewayRefs(ctx, gateway, &llmSvcList.Items[i]) {
			ns := string(ref.Namespace)
			if ns == "" {
				ns = llmSvcList.Items[i].Namespace
			}
			if string(ref.Name) == gateway.Name && ns == gateway.Namespace {
				return true, nil
			}
		}
	}
	return false, nil
}

// getEffectiveGatewayRefs returns the effective gateway references for an LLMInferenceService.
// The service's own gateway refs take precedence over those inherited from BaseRef configs,
// matching the "last one wins" merge semantics used by kserve's MergeSpecs.
func (r *GatewayReconciler) getEffectiveGatewayRefs(ctx context.Context, gateway *gatewayapiv1.Gateway, llmSvc *kservev1alpha2.LLMInferenceService) []kservev1alpha2.GatewayObjectReference {
	nsLabels := r.fetchNamespaceLabels(ctx, llmSvc.Namespace)

	// Service's own refs take precedence (replace config refs)
	if refs := getGatewayRefs(ctx, gateway, llmSvc, nsLabels); len(refs) > 0 {
		return refs
	}

	logger := log.FromContext(ctx)

	// Fall back to config refs; last BaseRef with gateway refs wins
	var refs []kservev1alpha2.GatewayObjectReference
	for _, baseRef := range llmSvc.Spec.BaseRefs {
		cfg, err := r.fetchLLMISvcConfig(ctx, baseRef.Name, llmSvc.Namespace)
		if err != nil {
			logger.Error(err, "Failed to fetch LLMInferenceServiceConfig", "name", baseRef.Name)
			continue
		}

		if cfg.Spec.Router != nil && cfg.Spec.Router.Gateway.HasRefs() {
			refs = cfg.Spec.Router.Gateway.Refs
		}
	}

	return filterAllowedRefs(ctx, gateway, refs, llmSvc.Namespace, nsLabels)
}

// fetchNamespaceLabels retrieves the labels for the given namespace.
// Returns nil if the namespace cannot be fetched.
func (r *GatewayReconciler) fetchNamespaceLabels(ctx context.Context, namespace string) map[string]string {
	ns := &corev1.Namespace{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: namespace}, ns); err != nil {
		log.FromContext(ctx).V(1).Info("Failed to fetch namespace labels, Selector-based allowedRoutes will be denied", "namespace", namespace, "error", err)
		return nil
	}
	return ns.Labels
}

func filterAllowedRefs(ctx context.Context, gateway *gatewayapiv1.Gateway, refs []kservev1alpha2.GatewayObjectReference, targetNS string, nsLabels map[string]string) []kservev1alpha2.GatewayObjectReference {
	if gateway == nil {
		return refs
	}

	var allowed []kservev1alpha2.GatewayObjectReference
	for _, ref := range refs {
		refNs := string(ref.Namespace)
		if refNs == "" {
			refNs = targetNS
		}
		if string(ref.Name) != gateway.Name || refNs != gateway.Namespace {
			// Ref points to a different gateway — keep it, we can't evaluate.
			allowed = append(allowed, ref)
			continue
		}

		if gatewayAllowsNamespace(ctx, gateway, targetNS, nsLabels) {
			allowed = append(allowed, ref)
		}
	}
	return allowed
}

// gatewayAllowsNamespace returns true if at least one listener on the gateway
// permits routes from targetNS according to the Gateway API allowedRoutes spec.
func gatewayAllowsNamespace(ctx context.Context, gateway *gatewayapiv1.Gateway, targetNS string, nsLabels map[string]string) bool {
	for _, listener := range gateway.Spec.Listeners {
		if listenerAllowsNamespace(ctx, listener, gateway.Namespace, targetNS, nsLabels) {
			return true
		}
	}
	return false
}

func listenerAllowsNamespace(ctx context.Context, l gatewayapiv1.Listener, gwNamespace, targetNS string, nsLabels map[string]string) bool {
	if l.AllowedRoutes == nil || l.AllowedRoutes.Namespaces == nil || l.AllowedRoutes.Namespaces.From == nil {
		// Default is "Same" per Gateway API spec.
		return gwNamespace == targetNS
	}

	switch *l.AllowedRoutes.Namespaces.From {
	case gatewayapiv1.NamespacesFromAll:
		return true
	case gatewayapiv1.NamespacesFromSame:
		return gwNamespace == targetNS
	case gatewayapiv1.NamespacesFromSelector:
		if l.AllowedRoutes.Namespaces.Selector == nil {
			return false
		}
		selector, err := metav1.LabelSelectorAsSelector(l.AllowedRoutes.Namespaces.Selector)
		if err != nil {
			log.FromContext(ctx).Error(err, "Failed to parse listener namespace selector, denying access",
				"listener", l.Name, "gwNamespace", gwNamespace)
			return false
		}
		return selector.Matches(labels.Set(nsLabels))
	default:
		return false
	}
}

// fetchLLMISvcConfig fetches LLMInferenceServiceConfig by name, first from the given namespace,
// then falling back to the system namespace (POD_NAMESPACE).
func (r *GatewayReconciler) fetchLLMISvcConfig(ctx context.Context, name, namespace string) (*kservev1alpha2.LLMInferenceServiceConfig, error) {
	cfg := &kservev1alpha2.LLMInferenceServiceConfig{}

	if err := r.Client.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, cfg); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
		systemNamespace := os.Getenv("POD_NAMESPACE")
		if systemNamespace == "" {
			return nil, err
		}
		if err := r.Client.Get(ctx, client.ObjectKey{Name: name, Namespace: systemNamespace}, cfg); err != nil {
			return nil, err
		}
	}

	return cfg, nil
}

// enqueueGatewaysFromLLMInferenceService returns an event handler that extracts gateway refs
// from LLMInferenceService (including BaseRef configs) and enqueues reconcile requests for
// the referenced gateways.
func (r *GatewayReconciler) enqueueGatewaysFromLLMInferenceService() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []reconcile.Request {
		llmSvc, ok := object.(*kservev1alpha2.LLMInferenceService)
		if !ok {
			return nil
		}

		var requests []reconcile.Request
		for _, ref := range r.getEffectiveGatewayRefs(ctx, nil, llmSvc) {
			namespace := string(ref.Namespace)
			if namespace == "" {
				namespace = llmSvc.Namespace
			}
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      string(ref.Name),
					Namespace: namespace,
				},
			})
		}

		// Enqueue the default gateway if no effective refs
		if len(requests) == 0 {
			defaultNs, defaultName, err := utils.GetDefaultGatewayRef(ctx, r.Client)
			if err != nil {
				defaultNs = constants.DefaultGatewayNamespace
				defaultName = constants.DefaultGatewayName
			}
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      defaultName,
					Namespace: defaultNs,
				},
			})
		}

		return requests
	})
}

// enqueueGatewaysFromLLMInferenceServiceConfig returns an event handler that finds
// LLMInferenceServices referencing the changed config via BaseRefs, resolves their
// effective gateway refs, and enqueues reconcile requests for those gateways.
func (r *GatewayReconciler) enqueueGatewaysFromLLMInferenceServiceConfig() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []reconcile.Request {
		cfg, ok := object.(*kservev1alpha2.LLMInferenceServiceConfig)
		if !ok {
			return nil
		}

		llmSvcList := &kservev1alpha2.LLMInferenceServiceList{}
		if err := r.Client.List(ctx, llmSvcList); err != nil {
			log.FromContext(ctx).Error(err, "Failed to list LLMInferenceServices for config change, falling back to config's own refs", "config", cfg.Name)
			return gatewayRequestsFromRefs(getConfigGatewayRefs(cfg), cfg.Namespace)
		}

		seen := make(map[types.NamespacedName]struct{})
		var requests []reconcile.Request
		for i := range llmSvcList.Items {
			svc := &llmSvcList.Items[i]
			if !referencesConfig(svc, cfg.Name) {
				continue
			}
			for _, ref := range r.getEffectiveGatewayRefs(ctx, nil, svc) {
				namespace := string(ref.Namespace)
				if namespace == "" {
					namespace = svc.Namespace
				}
				key := types.NamespacedName{Name: string(ref.Name), Namespace: namespace}
				if _, exists := seen[key]; exists {
					continue
				}
				seen[key] = struct{}{}
				requests = append(requests, reconcile.Request{NamespacedName: key})
			}
		}

		return requests
	})
}

// enqueueGatewaysFromNamespace returns an event handler that, on namespace label
// changes, finds gateways referenced by LLMInferenceServices in the changed
// namespace and enqueues those with Selector-based listeners.
func (r *GatewayReconciler) enqueueGatewaysFromNamespace() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []reconcile.Request {
		ns := object.(*corev1.Namespace)

		llmSvcList := &kservev1alpha2.LLMInferenceServiceList{}
		if err := r.Client.List(ctx, llmSvcList, client.InNamespace(ns.Name)); err != nil {
			log.FromContext(ctx).Error(err, "Failed to list LLMInferenceServices for namespace label change", "namespace", ns.Name)
			return nil
		}
		if len(llmSvcList.Items) == 0 {
			return nil
		}

		// Collect unique gateway refs from all LLMInferenceServices in this namespace.
		seen := make(map[types.NamespacedName]struct{})
		var candidates []types.NamespacedName
		for i := range llmSvcList.Items {
			for _, ref := range r.getEffectiveGatewayRefs(ctx, nil, &llmSvcList.Items[i]) {
				namespace := string(ref.Namespace)
				if namespace == "" {
					namespace = ns.Name
				}
				key := types.NamespacedName{Name: string(ref.Name), Namespace: namespace}
				if _, exists := seen[key]; !exists {
					seen[key] = struct{}{}
					candidates = append(candidates, key)
				}
			}
		}

		// Only enqueue gateways that exist and have Selector-based listeners.
		var requests []reconcile.Request
		for _, key := range candidates {
			gw := &gatewayapiv1.Gateway{}
			if err := r.Client.Get(ctx, key, gw); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				log.FromContext(ctx).Error(err, "Failed to get Gateway for namespace label change", "gateway", key.Name, "namespace", key.Namespace)
				requests = append(requests, reconcile.Request{NamespacedName: key})
				continue
			}
			if hasSelectorListeners(gw) {
				requests = append(requests, reconcile.Request{NamespacedName: key})
			}
		}
		return requests
	})
}

// hasSelectorListeners returns true if any listener on the gateway uses
// NamespacesFromSelector in its allowedRoutes.
func hasSelectorListeners(gw *gatewayapiv1.Gateway) bool {
	for _, l := range gw.Spec.Listeners {
		if l.AllowedRoutes != nil &&
			l.AllowedRoutes.Namespaces != nil &&
			l.AllowedRoutes.Namespaces.From != nil &&
			*l.AllowedRoutes.Namespaces.From == gatewayapiv1.NamespacesFromSelector {
			return true
		}
	}
	return false
}

// enqueueGatewaysFromConfigMap returns an event handler that enqueues all
// Gateways when the inferenceservice-config ConfigMap's ingress section changes.
// This ensures AuthPolicies are re-reconciled on all gateways when
// modelBasedRoutingHeaderName or the default gateway reference changes.
func (r *GatewayReconciler) enqueueGatewaysFromConfigMap() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []reconcile.Request {
		podNS := os.Getenv("POD_NAMESPACE")
		if object.GetName() != constants.InferenceServiceConfigMapName || object.GetNamespace() != podNS {
			return nil
		}

		gwList := &gatewayapiv1.GatewayList{}
		if err := r.Client.List(ctx, gwList); err != nil {
			log.FromContext(ctx).Error(err, "Failed to list Gateways for ConfigMap change")
			return nil
		}

		requests := make([]reconcile.Request, 0, len(gwList.Items))
		for _, gw := range gwList.Items {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      gw.Name,
					Namespace: gw.Namespace,
				},
			})
		}
		return requests
	})
}

func getConfigGatewayRefs(cfg *kservev1alpha2.LLMInferenceServiceConfig) []kservev1alpha2.GatewayObjectReference {
	if cfg.Spec.Router != nil && cfg.Spec.Router.Gateway.HasRefs() {
		return cfg.Spec.Router.Gateway.Refs
	}
	return nil
}

func gatewayRequestsFromRefs(refs []kservev1alpha2.GatewayObjectReference, fallbackNamespace string) []reconcile.Request {
	requests := make([]reconcile.Request, 0, len(refs))
	for _, ref := range refs {
		namespace := string(ref.Namespace)
		if namespace == "" {
			namespace = fallbackNamespace
		}
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      string(ref.Name),
				Namespace: namespace,
			},
		})
	}
	return requests
}

// referencesConfig returns true if the LLMInferenceService has a BaseRef matching the given config name.
func referencesConfig(svc *kservev1alpha2.LLMInferenceService, configName string) bool {
	for _, ref := range svc.Spec.BaseRefs {
		if ref.Name == configName {
			return true
		}
	}
	return false
}

// gatewayRefsEqual reports whether two sets of gateway refs are equivalent (order-independent).
func gatewayRefsEqual(a, b []kservev1alpha2.GatewayObjectReference) bool {
	if len(a) != len(b) {
		return false
	}

	cmp := func(x, y kservev1alpha2.GatewayObjectReference) int {
		if c := strings.Compare(string(x.Namespace), string(y.Namespace)); c != 0 {
			return c
		}
		if c := strings.Compare(string(x.Name), string(y.Name)); c != 0 {
			return c
		}
		return strings.Compare(string(ptr.Deref(x.SectionName, "")), string(ptr.Deref(y.SectionName, "")))
	}

	sortedA := slices.Clone(a)
	sortedB := slices.Clone(b)
	slices.SortFunc(sortedA, cmp)
	slices.SortFunc(sortedB, cmp)

	for i := range sortedA {
		if sortedA[i].Name != sortedB[i].Name || sortedA[i].Namespace != sortedB[i].Namespace ||
			ptr.Deref(sortedA[i].SectionName, "") != ptr.Deref(sortedB[i].SectionName, "") {
			return false
		}
	}
	return true
}

// configGatewayRefsChanged reports whether Router.Gateway.Refs differ between two LLMInferenceServiceConfig objects.
func configGatewayRefsChanged(oldCfg, newCfg *kservev1alpha2.LLMInferenceServiceConfig) bool {
	oldHasRefs := oldCfg.Spec.Router != nil && oldCfg.Spec.Router.Gateway.HasRefs()
	newHasRefs := newCfg.Spec.Router != nil && newCfg.Spec.Router.Gateway.HasRefs()

	if !oldHasRefs && !newHasRefs {
		return false
	}
	if oldHasRefs != newHasRefs {
		return true
	}

	return !gatewayRefsEqual(oldCfg.Spec.Router.Gateway.Refs, newCfg.Spec.Router.Gateway.Refs)
}

// gatewayRefsChanged reports whether gateway refs or BaseRefs differ between two LLMInferenceService objects.
// BaseRefs are compared because they can introduce gateway refs via LLMInferenceServiceConfig.
func gatewayRefsChanged(old, new *kservev1alpha2.LLMInferenceService) bool {
	if !gatewayRefsEqual(getGatewayRefs(context.Background(), nil, old, nil), getGatewayRefs(context.Background(), nil, new, nil)) {
		return true
	}

	// Also compare BaseRefs since they can introduce gateway refs via configs
	oldBaseRefs := slices.Clone(old.Spec.BaseRefs)
	newBaseRefs := slices.Clone(new.Spec.BaseRefs)

	if len(oldBaseRefs) != len(newBaseRefs) {
		return true
	}

	cmpBaseRefs := func(a, b corev1.LocalObjectReference) int {
		return strings.Compare(a.Name, b.Name)
	}

	slices.SortFunc(oldBaseRefs, cmpBaseRefs)
	slices.SortFunc(newBaseRefs, cmpBaseRefs)

	for i := range oldBaseRefs {
		if oldBaseRefs[i].Name != newBaseRefs[i].Name {
			return true
		}
	}

	return false
}

func getGatewayRefs(ctx context.Context, gateway *gatewayapiv1.Gateway, llmSvc *kservev1alpha2.LLMInferenceService, nsLabels map[string]string) []kservev1alpha2.GatewayObjectReference {
	if llmSvc.Spec.Router != nil && llmSvc.Spec.Router.Gateway.HasRefs() {
		return filterAllowedRefs(ctx, gateway, slices.Clone(llmSvc.Spec.Router.Gateway.Refs), llmSvc.Namespace, nsLabels)
	}
	return nil
}

func (r *GatewayReconciler) SetupWithManager(mgr ctrl.Manager, setupLog logr.Logger) error {
	isGatewayAvailable, err := utils.IsCrdAvailable(mgr.GetConfig(), gatewayapiv1.GroupVersion.String(), "Gateway")
	if err != nil {
		setupLog.V(1).Error(err, "could not determine if Gateway CRD is available")
		return err
	}
	if !isGatewayAvailable {
		setupLog.Info("Gateway CRD not available, skipping Gateway controller setup")
		return nil
	}

	isEnvoyFilterAvailable, err := utils.IsCrdAvailable(mgr.GetConfig(), istioclientv1alpha3.SchemeGroupVersion.String(), "EnvoyFilter")
	if err != nil {
		setupLog.V(1).Error(err, "could not determine if EnvoyFilter CRD is available")
		return err
	}

	isAuthPolicyAvailable, err := utils.IsCrdAvailable(mgr.GetConfig(), kuadrantv1.GroupVersion.String(), "AuthPolicy")
	if err != nil {
		setupLog.V(1).Error(err, "could not determine if AuthPolicy CRD is available")
		return err
	}

	isPodMonitorAvailable, err := utils.IsCrdAvailable(mgr.GetConfig(), monitoringv1.SchemeGroupVersion.String(), "PodMonitor")
	if err != nil {
		setupLog.V(1).Error(err, "could not determine if PodMonitor CRD is available")
		return err
	}

	setupLog.Info("Setting up Gateway controller for EnvoyFilter/AuthPolicy bootstrap",
		"envoyFilterCRD", isEnvoyFilterAvailable, "authPolicyCRD", isAuthPolicyAvailable,
		"podMonitorCRD", isPodMonitorAvailable)

	gatewayPredicate := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return utils.ShouldCreateEnvoyFilterForGateway(e.Object.(*gatewayapiv1.Gateway))
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			// Infrastructure label changes affect which labels Istio puts on
			// pods, even for gateways that opt out of EnvoyFilter management.
			if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
				!maps.Equal(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels()) {
				return true
			}
			oldAnnManaged := e.ObjectOld.GetAnnotations()[constants.ODHManaged]
			newAnnManaged := e.ObjectNew.GetAnnotations()[constants.ODHManaged]
			if oldAnnManaged != newAnnManaged {
				return true
			}
			if e.ObjectOld.GetAnnotations()[GridServingAnnotation] != e.ObjectNew.GetAnnotations()[GridServingAnnotation] {
				return true
			}
			oldTLS := e.ObjectOld.GetAnnotations()[constants.AuthorinoTLSBootstrapAnnotation]
			newTLS := e.ObjectNew.GetAnnotations()[constants.AuthorinoTLSBootstrapAnnotation]
			if oldTLS != newTLS {
				return true
			}
			return utils.ShouldCreateEnvoyFilterForGateway(e.ObjectNew.(*gatewayapiv1.Gateway))
		},
		DeleteFunc: func(_ event.DeleteEvent) bool {
			return false
		},
	}

	managedPredicate := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return utils.IsManagedByOpenDataHub(obj)
	})

	podNamespace := os.Getenv("POD_NAMESPACE")
	inferenceServiceConfigSource, err := informercache.NewConfigMapNameSource(
		mgr.GetConfig(),
		[]types.NamespacedName{{Name: constants.InferenceServiceConfigMapName, Namespace: podNamespace}},
		r.enqueueGatewaysFromConfigMap(),
		inferenceServiceConfigMapPredicate(),
	)
	if err != nil {
		return err
	}

	builder := ctrl.NewControllerManagedBy(mgr).
		For(&gatewayapiv1.Gateway{}, ctrlbuilder.WithPredicates(gatewayPredicate))

	if isEnvoyFilterAvailable {
		builder = builder.Owns(&istioclientv1alpha3.EnvoyFilter{}, ctrlbuilder.WithPredicates(managedPredicate))
	}
	if isAuthPolicyAvailable {
		builder = builder.Owns(&kuadrantv1.AuthPolicy{}, ctrlbuilder.WithPredicates(managedPredicate))
	}
	if isPodMonitorAvailable {
		podMonitorPredicate := managedPredicate
		podMonitorPredicate.UpdateFunc = func(e event.UpdateEvent) bool {
			return utils.IsManagedByOpenDataHub(e.ObjectOld) || utils.IsManagedByOpenDataHub(e.ObjectNew)
		}
		builder = builder.Owns(&appsv1.Deployment{}, ctrlbuilder.MatchEveryOwner, ctrlbuilder.WithPredicates(predicate.GenerationChangedPredicate{})).
			Owns(&monitoringv1.PodMonitor{}, ctrlbuilder.WithPredicates(podMonitorPredicate)).
			Watches(&monitoringv1.PodMonitor{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				gateways := &gatewayapiv1.GatewayList{}
				if err := r.Client.List(ctx, gateways, client.InNamespace(obj.GetNamespace())); err != nil {
					log.FromContext(ctx).Error(err, "Failed to list Gateways for Kuadrant PodMonitor change")
					return nil
				}
				requests := make([]reconcile.Request, 0, len(gateways.Items))
				for i := range gateways.Items {
					requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&gateways.Items[i])})
				}
				return requests
			}), ctrlbuilder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj.GetName() == kuadrantIstioPodMonitorName
			}), predicate.GenerationChangedPredicate{}))
	}

	return builder.
		Watches(&kservev1alpha2.LLMInferenceService{},
			r.enqueueGatewaysFromLLMInferenceService(),
			ctrlbuilder.WithPredicates(predicate.Funcs{
				CreateFunc: func(_ event.CreateEvent) bool {
					return true
				},
				UpdateFunc: func(e event.UpdateEvent) bool {
					oldSvc := e.ObjectOld.(*kservev1alpha2.LLMInferenceService)
					newSvc := e.ObjectNew.(*kservev1alpha2.LLMInferenceService)
					if kserveutils.GetForceStopRuntime(oldSvc) != kserveutils.GetForceStopRuntime(newSvc) {
						return true
					}
					return gatewayRefsChanged(oldSvc, newSvc)
				},
				DeleteFunc: func(_ event.DeleteEvent) bool {
					return true
				},
			})).
		Watches(&kservev1alpha2.LLMInferenceServiceConfig{},
			r.enqueueGatewaysFromLLMInferenceServiceConfig(),
			ctrlbuilder.WithPredicates(predicate.Funcs{
				CreateFunc: func(_ event.CreateEvent) bool {
					return true
				},
				UpdateFunc: func(e event.UpdateEvent) bool {
					oldCfg := e.ObjectOld.(*kservev1alpha2.LLMInferenceServiceConfig)
					newCfg := e.ObjectNew.(*kservev1alpha2.LLMInferenceServiceConfig)
					return configGatewayRefsChanged(oldCfg, newCfg)
				},
				DeleteFunc: func(_ event.DeleteEvent) bool {
					return true
				},
			})).
		Watches(&corev1.Namespace{},
			r.enqueueGatewaysFromNamespace(),
			ctrlbuilder.WithPredicates(predicate.Funcs{
				CreateFunc: func(_ event.CreateEvent) bool {
					return true
				},
				UpdateFunc: func(e event.UpdateEvent) bool {
					return !maps.Equal(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels())
				},
				DeleteFunc: func(_ event.DeleteEvent) bool {
					return false
				},
			})).
		WatchesRawSource(inferenceServiceConfigSource).
		Named("gateway-auth-bootstrap").
		Complete(r)
}

func inferenceServiceConfigMapPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(_ event.CreateEvent) bool {
			return false
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			// ConfigMaps have no spec/status split, so metadata.generation is
			// never incremented. The source already filters by name and namespace.
			return e.ObjectNew.GetName() == constants.InferenceServiceConfigMapName
		},
		DeleteFunc: func(_ event.DeleteEvent) bool {
			return false
		},
	}
}
