package llm

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestKuadrantScrapeTemplate(t *testing.T) {
	gw := gateway("inference", "ingress")
	gw.UID = "gateway-uid"
	data, err := os.ReadFile("testdata/rhcl-1.4.3-istio-podmonitor-spec.json")
	require.NoError(t, err)
	monitor := &monitoringv1.PodMonitor{ObjectMeta: metav1.ObjectMeta{Name: kuadrantIstioPodMonitorName, Namespace: gw.Namespace}}
	require.NoError(t, json.Unmarshal(data, &monitor.Spec))
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: gw.Name, Namespace: gw.Namespace,
		Labels:          map[string]string{istioManagedLabel: "openshift.io-gateway-controller-v1"},
		OwnerReferences: []metav1.OwnerReference{{Kind: "Gateway", Name: gw.Name, UID: gw.UID}}}}
	deployment.Spec.Template.Labels = map[string]string{gatewayPodLabel: gw.Name, istioManagedLabel: "istio.io-gateway-controller", gatewayScrapeIgnoreLabel: "owned"}
	deployment.Spec.Template.Annotations = map[string]string{"prometheus.io/port": "15020", "prometheus.io/scrape": "true"}
	deployment.Spec.Template.Spec.Containers = []corev1.Container{{Name: "istio-proxy", Ports: []corev1.ContainerPort{{
		Name: gatewayMetricsPort, ContainerPort: gatewayMetricsPortNumber, Protocol: corev1.ProtocolTCP,
	}}}}
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, monitoringv1.AddToScheme(scheme))
	for _, tc := range []struct {
		name string
		edit func(*monitoringv1.PodMonitor, *appsv1.Deployment) []client.Object
		want bool
	}{
		{name: "captured RHCL spec with defaulted empty bearer reference", want: true},
		{name: "named port", edit: func(m *monitoringv1.PodMonitor, _ *appsv1.Deployment) []client.Object {
			m.Spec.PodMetricsEndpoints[0].RelabelConfigs = nil
			m.Spec.PodMetricsEndpoints[0].Port = ptr.To(gatewayMetricsPort)
			return nil
		}, want: true},
		{name: "numeric port", edit: func(m *monitoringv1.PodMonitor, _ *appsv1.Deployment) []client.Object {
			m.Spec.PodMetricsEndpoints[0].RelabelConfigs = nil
			m.Spec.PodMetricsEndpoints[0].PortNumber = ptr.To(int32(gatewayMetricsPortNumber))
			return nil
		}, want: true},
		{name: "wrong namespace", edit: func(m *monitoringv1.PodMonitor, _ *appsv1.Deployment) []client.Object {
			m.Spec.NamespaceSelector.MatchNames = []string{"other"}
			return nil
		}},
		{name: "selector mismatch", edit: func(m *monitoringv1.PodMonitor, _ *appsv1.Deployment) []client.Object {
			m.Spec.Selector.MatchLabels = map[string]string{gatewayPodLabel: "other"}
			return nil
		}},
		{name: "no exclusion requirement", edit: func(m *monitoringv1.PodMonitor, _ *appsv1.Deployment) []client.Object {
			m.Spec.Selector.MatchExpressions = nil
			return nil
		}},
		{name: "wrong endpoint", edit: func(m *monitoringv1.PodMonitor, _ *appsv1.Deployment) []client.Object {
			m.Spec.PodMetricsEndpoints[0].Path = "/metrics"
			return nil
		}},
		{name: "configured bearer reference", edit: func(m *monitoringv1.PodMonitor, _ *appsv1.Deployment) []client.Object {
			require.NoError(t, json.Unmarshal([]byte(`{"bearerTokenSecret":{"name":"auth","key":"token"}}`), &m.Spec.PodMetricsEndpoints[0]))
			return nil
		}},
		{name: "missing owned Deployment", edit: func(_ *monitoringv1.PodMonitor, d *appsv1.Deployment) []client.Object {
			d.OwnerReferences = nil
			return nil
		}},
		{name: "ambiguous even if second Deployment is outside watch", edit: func(_ *monitoringv1.PodMonitor, d *appsv1.Deployment) []client.Object {
			other := d.DeepCopy()
			other.Name, other.Labels = "second", nil
			return []client.Object{other}
		}},
		{name: "missing metrics port", edit: func(_ *monitoringv1.PodMonitor, d *appsv1.Deployment) []client.Object {
			d.Spec.Template.Spec.Containers[0].Ports = nil
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, d := monitor.DeepCopy(), deployment.DeepCopy()
			objects := []client.Object{m, d}
			if tc.edit != nil {
				objects = append(objects, tc.edit(m, d)...)
			}
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			template, err := kuadrantScrapeTemplate(t.Context(), reader, gw)
			require.NoError(t, err)
			require.Equal(t, tc.want, template != nil)
		})
	}
	readErr := errors.New("Deployment list failed")
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(monitor).
		WithInterceptorFuncs(interceptor.Funcs{List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return readErr
		}}).Build()
	_, err = kuadrantScrapeTemplate(t.Context(), reader, gw)
	require.ErrorIs(t, err, readErr)
}
