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
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	gatewayKind                 = "Gateway"
	kuadrantIstioPodMonitorName = "istio-pod-monitor"
	gatewayScrapeIgnoreLabel    = "istio-prometheus-ignore"
	gatewayPodLabel             = "gateway.networking.k8s.io/gateway-name"
	istioManagedLabel           = "gateway.istio.io/managed"
	gatewayMetricsPort          = "metrics"
	gatewayMetricsPortNumber    = 15020
	gatewayMetricsPath          = "/stats/prometheus"
)

// kuadrantScrapeTemplate returns the rendered Istio template only if both monitors
// can scrape it and the Kuadrant selector honors the exclusion label.
func kuadrantScrapeTemplate(ctx context.Context, reader client.Reader, gateway *gatewayapiv1.Gateway) (*corev1.PodTemplateSpec, error) {
	monitor := &monitoringv1.PodMonitor{}
	key := client.ObjectKey{Namespace: gateway.Namespace, Name: kuadrantIstioPodMonitorName}
	if err := reader.Get(ctx, key, monitor); err != nil {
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
	template, err := gatewayMetricsTemplate(ctx, reader, gateway)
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

func gatewayDeployments(ctx context.Context, reader client.Reader, gateway *gatewayapiv1.Gateway) ([]appsv1.Deployment, error) {
	deployments := &appsv1.DeploymentList{}
	// The filtered watch cannot prove that a Deployment is absent or that Istio
	// has cleared an exclusion. Read all Deployments in the Gateway's namespace.
	if err := reader.List(ctx, deployments, client.InNamespace(gateway.Namespace)); err != nil {
		return nil, fmt.Errorf("failed to list Gateway Deployments: %w", err)
	}
	return slices.DeleteFunc(deployments.Items, func(deployment appsv1.Deployment) bool {
		return !slices.ContainsFunc(deployment.OwnerReferences, func(owner metav1.OwnerReference) bool {
			return owner.UID == gateway.UID && owner.Kind == gatewayKind && owner.Name == gateway.Name
		})
	}), nil
}

func gatewayMetricsTemplate(ctx context.Context, reader client.Reader, gateway *gatewayapiv1.Gateway) (*corev1.PodTemplateSpec, error) {
	deployments, err := gatewayDeployments(ctx, reader, gateway)
	if err != nil {
		return nil, err
	}
	if len(deployments) != 1 || !deployments[0].DeletionTimestamp.IsZero() {
		return nil, nil
	}
	template := &deployments[0].Spec.Template
	if template.Labels[gatewayPodLabel] != gateway.Name || template.Labels[istioManagedLabel] != "istio.io-gateway-controller" {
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
