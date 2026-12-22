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

package llm_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	kservev1alpha2 "github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
	authorinov1beta3 "github.com/kuadrant/authorino/api/v1beta3"
	kuadrantv1 "github.com/kuadrant/kuadrant-operator/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	istioclientv1alpha3 "istio.io/client-go/pkg/apis/networking/v1alpha3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	kserveconstants "github.com/kserve/kserve/pkg/constants"

	"github.com/opendatahub-io/odh-model-controller/internal/controller/constants"
	"github.com/opendatahub-io/odh-model-controller/internal/controller/serving/llm"
	"github.com/opendatahub-io/odh-model-controller/internal/controller/serving/llm/fixture"
	pkgtest "github.com/opendatahub-io/odh-model-controller/internal/controller/testing"
	testutils "github.com/opendatahub-io/odh-model-controller/test/utils"
)

var _ = Describe("Gateway Controller", func() {
	var testNs string
	BeforeEach(func(specContext SpecContext) {
		testNamespace := testutils.Namespaces.Create(specContext, envTest.Client)
		testNs = testNamespace.Name
	})

	AfterEach(func(ctx SpecContext) {
		// Clean up LLMInferenceServices to prevent cross-test interference
		// from watches that list all services cluster-wide.
		llmList := &kservev1alpha2.LLMInferenceServiceList{}
		if err := envTest.Client.List(ctx, llmList, client.InNamespace(testNs)); err == nil {
			for i := range llmList.Items {
				_ = envTest.Client.Delete(ctx, &llmList.Items[i])
			}
		}
	})

	createGateway := func(ctx context.Context, name string, opts ...fixture.GatewayOption) *gatewayapiv1.Gateway {
		gw := fixture.ManagedGateway(name, testNs, GatewayClassName, opts...)
		ExpectWithOffset(1, envTest.Client.Create(ctx, gw)).Should(Succeed())
		return gw
	}

	createLLMService := func(ctx context.Context, name string, opts ...fixture.LLMInferenceServiceOption) *kservev1alpha2.LLMInferenceService {
		defaultOpts := make([]fixture.LLMInferenceServiceOption, 0, 1+len(opts))
		defaultOpts = append(defaultOpts, fixture.InNamespace[*kservev1alpha2.LLMInferenceService](testNs))
		llmSvc := fixture.LLMInferenceService(name, append(defaultOpts, opts...)...)
		ExpectWithOffset(1, envTest.Client.Create(ctx, llmSvc)).Should(Succeed())
		return llmSvc
	}

	createLLMServiceForGateway := func(ctx context.Context, gatewayName string) {
		createLLMService(ctx, "test-llmisvc",
			fixture.WithGatewayRefs(fixture.LLMGatewayRef(gatewayName, testNs)),
		)
	}

	setupReferencedGateway := func(ctx context.Context) string {
		gatewayName := pkgtest.GenerateUniqueTestName("managed-gateway")
		createGateway(ctx, gatewayName)
		createLLMServiceForGateway(ctx, gatewayName)

		fixture.VerifyGatewayEnvoyFilterExists(ctx, envTest.Client, testNs, gatewayName)
		fixture.VerifyGatewayAuthPolicyExists(ctx, envTest.Client, testNs, gatewayName)

		return gatewayName
	}

	Context("Gateway referenced by LLMInferenceService", func() {
		It("preserves Grid flow headers with the Gateway's configured objective as fallback", func(ctx SpecContext) {
			allowGridGatewayNamespaces(testNs)
			gatewayName := pkgtest.GenerateUniqueTestName("grid-flow-gateway")
			gateway := createGateway(ctx, gatewayName, fixture.WithGatewayAnnotations(map[string]string{
				constants.AuthPolicyObjectiveExpressionAnnotation: "'custom-objective'",
				"grid.opendatahub.io/serving":                     `{"networkName":"grid-test","namespace":"grid-test-identity","serviceAccount":"grid-client","tokenSecret":"grid-token"}`,
			}))
			createLLMServiceForGateway(ctx, gatewayName)
			policy := &kuadrantv1.AuthPolicy{}
			Eventually(func() error {
				return envTest.Get(ctx, types.NamespacedName{Namespace: testNs, Name: constants.GetAuthPolicyName(gatewayName)}, policy)
			}).Should(Succeed())
			overrides := policy.Spec.AuthScheme.Authentication["kubernetes-user"].Overrides
			Expect(string(overrides["fairness"].Expression)).To(ContainSubstring("system:serviceaccount:grid-test-identity:grid-client"))
			Expect(string(overrides["fairness"].Expression)).To(ContainSubstring("request.headers[\"x-gateway-inference-fairness-id\"]"))
			Expect(string(overrides["objective"].Expression)).To(ContainSubstring("request.headers[\"x-gateway-inference-objective\"]"))
			Expect(string(overrides["objective"].Expression)).To(ContainSubstring("('custom-objective')"))
			allowGridGatewayNamespaces("another-ingress")
			Expect(envTest.Get(ctx, client.ObjectKeyFromObject(gateway), gateway)).To(Succeed())
			gateway.Annotations[constants.AuthPolicyObjectiveExpressionAnnotation] = "'updated-objective'"
			Expect(envTest.Update(ctx, gateway)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(envTest.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
				for _, name := range []string{"fairness", "objective"} {
					g.Expect(string(policy.Spec.AuthScheme.Authentication["kubernetes-user"].Overrides[name].Expression)).NotTo(ContainSubstring("system:serviceaccount:"))
				}
			}).Should(Succeed())
		})

		It("binds the Grid certificate rules to the listener's port and removes them with the field", func(ctx SpecContext) {
			allowGridGatewayNamespaces(testNs)
			gatewayName := pkgtest.GenerateUniqueTestName("grid-cert-gateway")
			serving := `{"networkName":"grid-test","namespace":"grid-test-identity","serviceAccount":"grid-client","tokenSecret":"grid-token"`
			tls := &gatewayapiv1.GatewayTLSConfig{CertificateRefs: []gatewayapiv1.SecretObjectReference{{Name: "serving-tls"}}}
			gateway := createGateway(ctx, gatewayName,
				fixture.WithListeners(
					gatewayapiv1.Listener{Name: "https", Protocol: gatewayapiv1.HTTPSProtocolType, Port: 443, TLS: tls},
					gatewayapiv1.Listener{Name: "grid", Protocol: gatewayapiv1.HTTPSProtocolType, Port: 8443, TLS: tls}),
				fixture.WithGatewayAnnotations(map[string]string{
					"grid.opendatahub.io/serving": serving + `,"clientCertificate":{"listener":"grid","siteName":"site-a"}}`,
				}))
			createLLMServiceForGateway(ctx, gatewayName)
			policy := &kuadrantv1.AuthPolicy{}
			key := types.NamespacedName{Namespace: testNs, Name: constants.GetAuthPolicyName(gatewayName)}
			predicates := func(conditions []authorinov1beta3.PatternExpressionOrRef) []string {
				out := make([]string, 0, len(conditions))
				for _, condition := range conditions {
					out = append(out, condition.Predicate)
				}
				return out
			}
			Eventually(func(g Gomega) {
				g.Expect(envTest.Get(ctx, key, policy)).To(Succeed())
				g.Expect(policy.Spec.AuthScheme.Authentication).To(HaveKey("grid-site"))
			}).Should(Succeed())
			scheme := policy.Spec.AuthScheme
			Expect(predicates(scheme.Authentication["grid-site"].Conditions)).To(ContainElement("destination.port == 8443"))
			for _, name := range []string{"grid-local-site", "grid-publisher-path-only", "grid-model-access"} {
				Expect(predicates(scheme.Authorization[name].Conditions)).To(ContainElement("destination.port == 8443"), name)
			}
			Expect(predicates(scheme.Authentication["kubernetes-user"].Conditions)).To(
				ContainElement("!('x-forwarded-client-cert' in request.headers && destination.port == 8443)"))

			Expect(envTest.Get(ctx, client.ObjectKeyFromObject(gateway), gateway)).To(Succeed())
			gateway.Annotations["grid.opendatahub.io/serving"] = serving + "}"
			Expect(envTest.Update(ctx, gateway)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(envTest.Get(ctx, key, policy)).To(Succeed())
				raw, err := json.Marshal(policy.Spec)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(string(raw)).NotTo(ContainSubstring("x-forwarded-client-cert"))
				g.Expect(string(raw)).NotTo(ContainSubstring("destination.port"))
				g.Expect(policy.Spec.AuthScheme.Authentication).NotTo(HaveKey("grid-site"))
				for name := range policy.Spec.AuthScheme.Authorization {
					g.Expect(name).NotTo(HavePrefix("grid-"))
				}
			}).Should(Succeed())
		})

		It("adds no Grid certificate rules when another listener shares the Grid listener's port", func(ctx SpecContext) {
			allowGridGatewayNamespaces(testNs)
			gatewayName := pkgtest.GenerateUniqueTestName("grid-shared-port-gateway")
			tls := &gatewayapiv1.GatewayTLSConfig{CertificateRefs: []gatewayapiv1.SecretObjectReference{{Name: "serving-tls"}}}
			grid, other := gatewayapiv1.Hostname("grid.example.com"), gatewayapiv1.Hostname("other.example.com")
			createGateway(ctx, gatewayName,
				fixture.WithListeners(
					gatewayapiv1.Listener{Name: "grid", Protocol: gatewayapiv1.HTTPSProtocolType, Port: 8443, Hostname: &grid, TLS: tls},
					gatewayapiv1.Listener{Name: "other", Protocol: gatewayapiv1.HTTPSProtocolType, Port: 8443, Hostname: &other, TLS: tls}),
				fixture.WithGatewayAnnotations(map[string]string{
					"grid.opendatahub.io/serving": `{"networkName":"grid-test","namespace":"grid-test-identity","serviceAccount":"grid-client","clientCertificate":{"listener":"grid","siteName":"site-a"}}`,
				}))
			createLLMServiceForGateway(ctx, gatewayName)
			policy := &kuadrantv1.AuthPolicy{}
			key := types.NamespacedName{Namespace: testNs, Name: constants.GetAuthPolicyName(gatewayName)}
			Eventually(func() error { return envTest.Get(ctx, key, policy) }).Should(Succeed())
			// The policy is written once, so its first content is its only content.
			raw, err := json.Marshal(policy.Spec)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(raw)).NotTo(ContainSubstring("x-forwarded-client-cert"))
			Expect(policy.Spec.AuthScheme.Authentication).To(HaveKey("kubernetes-user"))
		})

		It("should create EnvoyFilter and AuthPolicy with correct owner references", func(ctx SpecContext) {
			gatewayName := setupReferencedGateway(ctx)

			fixture.VerifyGatewayEnvoyFilterOwnerRef(ctx, envTest.Client, testNs, gatewayName)
			fixture.VerifyGatewayAuthPolicyOwnerRef(ctx, envTest.Client, testNs, gatewayName)
		})
	})

	Context("Gateway not referenced by any LLMInferenceService", func() {
		It("should NOT create EnvoyFilter or AuthPolicy for unreferenced managed gateway", func(ctx SpecContext) {
			gatewayName := pkgtest.GenerateUniqueTestName("unreferenced-gateway")
			createGateway(ctx, gatewayName)

			fixture.VerifyGatewayEnvoyFilterNotExist(ctx, envTest.Client, testNs, gatewayName)
			fixture.VerifyGatewayAuthPolicyNotExist(ctx, envTest.Client, testNs, gatewayName)
		})
	})

	Context("Unmanaged and platform gateways", func() {
		DescribeTable("should NOT create EnvoyFilter or AuthPolicy",
			func(ctx SpecContext, opts ...fixture.GatewayOption) {
				gatewayName := pkgtest.GenerateUniqueTestName("gateway")
				createGateway(ctx, gatewayName, opts...)

				fixture.VerifyGatewayEnvoyFilterNotExist(ctx, envTest.Client, testNs, gatewayName)
				fixture.VerifyGatewayAuthPolicyNotExist(ctx, envTest.Client, testNs, gatewayName)
			},
			Entry("unmanaged gateway without bootstrap annotation",
				fixture.WithUnmanagedLabel(),
			),
			Entry("platform gateway without bootstrap annotation",
				fixture.WithControllerOwnerRef("GatewayConfig", "default-gateway", "services.platform.opendatahub.io/v1alpha1"),
			),
		)

		DescribeTable("should create EnvoyFilter but NOT AuthPolicy when Gateway has bootstrap annotation",
			func(ctx SpecContext, opts ...fixture.GatewayOption) {
				gatewayName := pkgtest.GenerateUniqueTestName("gateway")
				allOpts := append(opts, fixture.WithAuthorinoTLSBootstrapAnnotation("true"))
				createGateway(ctx, gatewayName, allOpts...)

				fixture.VerifyGatewayEnvoyFilterExists(ctx, envTest.Client, testNs, gatewayName)
				fixture.VerifyGatewayAuthPolicyNotExist(ctx, envTest.Client, testNs, gatewayName)
			},
			Entry("unmanaged gateway",
				fixture.WithUnmanagedLabel(),
			),
			Entry("platform gateway (with explicit tls-bootstrap annotation opt-in)",
				fixture.WithControllerOwnerRef("GatewayConfig", "default-gateway", "services.platform.opendatahub.io/v1alpha1"),
			),
		)
	})

	Context("Bootstrap annotation removal", func() {
		It("should delete EnvoyFilter when bootstrap annotation is removed from unmanaged gateway", func(ctx SpecContext) {
			gatewayName := pkgtest.GenerateUniqueTestName("bootstrap-gateway")
			createGateway(ctx, gatewayName,
				fixture.WithUnmanagedLabel(),
				fixture.WithAuthorinoTLSBootstrapAnnotation("true"),
			)

			fixture.VerifyGatewayEnvoyFilterExists(ctx, envTest.Client, testNs, gatewayName)

			Eventually(func() error {
				gw := &gatewayapiv1.Gateway{}
				if err := envTest.Client.Get(ctx, types.NamespacedName{Name: gatewayName, Namespace: testNs}, gw); err != nil {
					return err
				}
				delete(gw.Annotations, constants.AuthorinoTLSBootstrapAnnotation)
				return envTest.Client.Update(ctx, gw)
			}).WithContext(ctx).Should(Succeed())

			fixture.VerifyGatewayEnvoyFilterNotExist(ctx, envTest.Client, testNs, gatewayName)
		})
	})

	Context("Default gateway from ConfigMap", func() {
		It("should create resources for the default gateway without any LLMInferenceService existing", func(ctx SpecContext) {
			fixture.VerifyGatewayEnvoyFilterExists(ctx, envTest.Client, constants.DefaultGatewayNamespace, constants.DefaultGatewayName)
			fixture.VerifyGatewayAuthPolicyExists(ctx, envTest.Client, constants.DefaultGatewayNamespace, constants.DefaultGatewayName)
		})
	})

	Context("Resource restoration", func() {
		It("should recreate AuthPolicy when deleted", func(ctx SpecContext) {
			gatewayName := setupReferencedGateway(ctx)

			authPolicy := fixture.WaitForResource(ctx, envTest.Client, testNs, constants.GetAuthPolicyName(gatewayName), &kuadrantv1.AuthPolicy{})
			Expect(envTest.Client.Delete(ctx, authPolicy)).Should(Succeed())

			fixture.VerifyGatewayAuthPolicyExists(ctx, envTest.Client, testNs, gatewayName)
		})

		It("should recreate EnvoyFilter when deleted", func(ctx SpecContext) {
			gatewayName := setupReferencedGateway(ctx)

			envoyFilter := fixture.WaitForResource(ctx, envTest.Client, testNs, constants.GetGatewayEnvoyFilterName(gatewayName), &istioclientv1alpha3.EnvoyFilter{})
			Expect(envTest.Client.Delete(ctx, envoyFilter)).Should(Succeed())

			fixture.VerifyGatewayEnvoyFilterExists(ctx, envTest.Client, testNs, gatewayName)
		})

		It("should restore AuthPolicy when modified", func(ctx SpecContext) {
			gatewayName := setupReferencedGateway(ctx)

			authPolicy := fixture.WaitForResource(ctx, envTest.Client, testNs, constants.GetAuthPolicyName(gatewayName), &kuadrantv1.AuthPolicy{})
			originalTargetRefName := authPolicy.Spec.TargetRef.Name

			authPolicy.Spec.TargetRef.Name = "modified-gateway" //nolint:goconst // test value
			Expect(envTest.Client.Update(ctx, authPolicy)).Should(Succeed())

			fixture.VerifyGatewayAuthPolicyRestored(ctx, envTest.Client, testNs, gatewayName, originalTargetRefName)
		})

		It("should restore EnvoyFilter when modified", func(ctx SpecContext) {
			gatewayName := setupReferencedGateway(ctx)

			envoyFilter := fixture.WaitForResource(ctx, envTest.Client, testNs, constants.GetGatewayEnvoyFilterName(gatewayName), &istioclientv1alpha3.EnvoyFilter{})
			originalTargetRefName := envoyFilter.Spec.TargetRefs[0].Name

			envoyFilter.Spec.TargetRefs[0].Name = "modified-gateway" //nolint:goconst // test value
			Expect(envTest.Client.Update(ctx, envoyFilter)).Should(Succeed())

			fixture.VerifyGatewayEnvoyFilterRestored(ctx, envTest.Client, testNs, gatewayName, originalTargetRefName)
		})
	})

	Context("Gateway label changes", func() {
		It("should delete resources when Gateway is changed from managed to unmanaged", func(ctx SpecContext) {
			gatewayName := setupReferencedGateway(ctx)

			Eventually(func() error {
				gw := &gatewayapiv1.Gateway{}
				if err := envTest.Client.Get(ctx, types.NamespacedName{Name: gatewayName, Namespace: testNs}, gw); err != nil {
					return err
				}
				if gw.Labels == nil {
					gw.Labels = make(map[string]string)
				}
				gw.Labels[constants.ODHManaged] = "false" //nolint:goconst // standard label value
				return envTest.Client.Update(ctx, gw)
			}).WithContext(ctx).Should(Succeed())

			fixture.VerifyGatewayEnvoyFilterNotExist(ctx, envTest.Client, testNs, gatewayName)
			fixture.VerifyGatewayAuthPolicyNotExist(ctx, envTest.Client, testNs, gatewayName)
		})
	})

	Context("Gateway allowedRoutes filtering", func() {
		It("should NOT create resources when gateway has Same-only listeners and LLMInferenceService is in a different namespace", func(ctx SpecContext) {
			// Create a second namespace for the LLMInferenceService
			otherNamespace := testutils.Namespaces.Create(ctx, envTest.Client)
			otherNs := otherNamespace.Name

			gatewayName := pkgtest.GenerateUniqueTestName("same-only-gateway")
			// Default WithListener creates listeners without AllowedRoutes → defaults to Same
			gw := createGateway(ctx, gatewayName)
			DeferCleanup(func(ctx SpecContext) {
				_ = envTest.Client.Delete(ctx, gw)
			})

			// Create LLMInferenceService in a different namespace, referencing the gateway
			llmSvc := fixture.LLMInferenceService("test-llmisvc",
				fixture.InNamespace[*kservev1alpha2.LLMInferenceService](otherNs),
				fixture.WithGatewayRefs(fixture.LLMGatewayRef(gatewayName, testNs)),
			)
			Expect(envTest.Client.Create(ctx, llmSvc)).Should(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				_ = envTest.Client.Delete(ctx, llmSvc)
			})

			fixture.VerifyGatewayEnvoyFilterNotExist(ctx, envTest.Client, testNs, gatewayName)
			fixture.VerifyGatewayAuthPolicyNotExist(ctx, envTest.Client, testNs, gatewayName)
		})

		It("should create resources when gateway has All listener and LLMInferenceService is in a different namespace", func(ctx SpecContext) {
			otherNamespace := testutils.Namespaces.Create(ctx, envTest.Client)
			otherNs := otherNamespace.Name

			gatewayName := pkgtest.GenerateUniqueTestName("all-listener-gateway")
			from := gatewayapiv1.NamespacesFromAll
			gw := fixture.Gateway(gatewayName,
				fixture.InNamespace[*gatewayapiv1.Gateway](testNs),
				fixture.WithClassName(GatewayClassName),
				fixture.WithListeners(gatewayapiv1.Listener{
					Name:     "http",
					Port:     80,
					Protocol: gatewayapiv1.HTTPProtocolType,
					AllowedRoutes: &gatewayapiv1.AllowedRoutes{
						Namespaces: &gatewayapiv1.RouteNamespaces{
							From: &from,
						},
					},
				}),
			)
			Expect(envTest.Client.Create(ctx, gw)).Should(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				_ = envTest.Client.Delete(ctx, gw)
			})

			// Create LLMInferenceService in a different namespace
			llmSvc := fixture.LLMInferenceService("test-llmisvc",
				fixture.InNamespace[*kservev1alpha2.LLMInferenceService](otherNs),
				fixture.WithGatewayRefs(fixture.LLMGatewayRef(gatewayName, testNs)),
			)
			Expect(envTest.Client.Create(ctx, llmSvc)).Should(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				_ = envTest.Client.Delete(ctx, llmSvc)
			})

			fixture.VerifyGatewayEnvoyFilterExists(ctx, envTest.Client, testNs, gatewayName)
			fixture.VerifyGatewayAuthPolicyExists(ctx, envTest.Client, testNs, gatewayName)
		})

		It("should create resources when gateway has Same listener and LLMInferenceService is in the same namespace", func(ctx SpecContext) {
			gatewayName := pkgtest.GenerateUniqueTestName("same-ns-gateway")
			// Default listener has no AllowedRoutes → defaults to Same
			createGateway(ctx, gatewayName)
			createLLMServiceForGateway(ctx, gatewayName)

			fixture.VerifyGatewayEnvoyFilterExists(ctx, envTest.Client, testNs, gatewayName)
			fixture.VerifyGatewayAuthPolicyExists(ctx, envTest.Client, testNs, gatewayName)
		})
	})

	Context("Stopped LLMInferenceService", func() {
		It("should delete EnvoyFilter and AuthPolicy when the only referencing LLMInferenceService is stopped", func(ctx SpecContext) {
			gatewayName := setupReferencedGateway(ctx)

			// Stop the LLMInferenceService
			Eventually(func() error {
				llmSvc := &kservev1alpha2.LLMInferenceService{}
				if err := envTest.Client.Get(ctx, types.NamespacedName{Name: "test-llmisvc", Namespace: testNs}, llmSvc); err != nil {
					return err
				}
				if llmSvc.Annotations == nil {
					llmSvc.Annotations = make(map[string]string)
				}
				llmSvc.Annotations[kserveconstants.StopAnnotationKey] = "true"
				return envTest.Client.Update(ctx, llmSvc)
			}).WithContext(ctx).Should(Succeed())

			fixture.VerifyGatewayEnvoyFilterNotExist(ctx, envTest.Client, testNs, gatewayName)
			fixture.VerifyGatewayAuthPolicyNotExist(ctx, envTest.Client, testNs, gatewayName)
		})

		It("should recreate EnvoyFilter and AuthPolicy when a stopped LLMInferenceService is restarted", func(ctx SpecContext) {
			gatewayName := setupReferencedGateway(ctx)

			// Stop the LLMInferenceService and confirm the gateway-level resources are torn down.
			Eventually(func() error {
				llmSvc := &kservev1alpha2.LLMInferenceService{}
				if err := envTest.Client.Get(ctx, types.NamespacedName{Name: "test-llmisvc", Namespace: testNs}, llmSvc); err != nil {
					return err
				}
				if llmSvc.Annotations == nil {
					llmSvc.Annotations = make(map[string]string)
				}
				llmSvc.Annotations[kserveconstants.StopAnnotationKey] = "true"
				return envTest.Client.Update(ctx, llmSvc)
			}).WithContext(ctx).Should(Succeed())

			fixture.VerifyGatewayEnvoyFilterNotExist(ctx, envTest.Client, testNs, gatewayName)
			fixture.VerifyGatewayAuthPolicyNotExist(ctx, envTest.Client, testNs, gatewayName)

			// Restart by clearing the stop annotation. The watch predicate should
			// re-trigger reconciliation and the gateway-level resources should return.
			Eventually(func() error {
				llmSvc := &kservev1alpha2.LLMInferenceService{}
				if err := envTest.Client.Get(ctx, types.NamespacedName{Name: "test-llmisvc", Namespace: testNs}, llmSvc); err != nil {
					return err
				}
				delete(llmSvc.Annotations, kserveconstants.StopAnnotationKey)
				return envTest.Client.Update(ctx, llmSvc)
			}).WithContext(ctx).Should(Succeed())

			fixture.VerifyGatewayEnvoyFilterExists(ctx, envTest.Client, testNs, gatewayName)
			fixture.VerifyGatewayAuthPolicyExists(ctx, envTest.Client, testNs, gatewayName)
		})
	})

	Context("LLMInferenceService gateway ref changes", func() {
		It("should create resources when gateway ref is added to LLMInferenceService", func(ctx SpecContext) {
			gatewayName := pkgtest.GenerateUniqueTestName("managed-gateway")
			createGateway(ctx, gatewayName)

			// Create LLMInferenceService without any gateway ref
			llmSvc := createLLMService(ctx, "test-llmisvc")

			fixture.VerifyGatewayEnvoyFilterNotExist(ctx, envTest.Client, testNs, gatewayName)
			fixture.VerifyGatewayAuthPolicyNotExist(ctx, envTest.Client, testNs, gatewayName)

			// Add gateway ref
			Eventually(func() error {
				if err := envTest.Client.Get(ctx, types.NamespacedName{Name: llmSvc.Name, Namespace: testNs}, llmSvc); err != nil {
					return err
				}
				llmSvc.Spec.Router = &kservev1alpha2.RouterSpec{
					Gateway: &kservev1alpha2.GatewaySpec{
						Refs: []kservev1alpha2.GatewayObjectReference{
							fixture.LLMGatewayRef(gatewayName, testNs),
						},
					},
				}
				return envTest.Client.Update(ctx, llmSvc)
			}).WithContext(ctx).Should(Succeed())

			fixture.VerifyGatewayEnvoyFilterExists(ctx, envTest.Client, testNs, gatewayName)
			fixture.VerifyGatewayAuthPolicyExists(ctx, envTest.Client, testNs, gatewayName)
		})

		It("should keep resources stable when gateway refs are reordered", func(ctx SpecContext) {
			gatewayName := pkgtest.GenerateUniqueTestName("managed-gateway")
			secondGatewayName := pkgtest.GenerateUniqueTestName("managed-gateway-2")
			createGateway(ctx, gatewayName)
			createGateway(ctx, secondGatewayName)

			refA := fixture.LLMGatewayRef(gatewayName, testNs)
			refB := fixture.LLMGatewayRef(secondGatewayName, testNs)

			// Create with refs [A, B]
			llmSvc := createLLMService(ctx, "test-llmisvc",
				fixture.WithGatewayRefs(refA, refB),
			)

			fixture.VerifyGatewayEnvoyFilterExists(ctx, envTest.Client, testNs, gatewayName)
			fixture.VerifyGatewayEnvoyFilterExists(ctx, envTest.Client, testNs, secondGatewayName)

			// Reorder to [B, A] — should not trigger unnecessary reconciliation
			Eventually(func() error {
				if err := envTest.Client.Get(ctx, types.NamespacedName{Name: llmSvc.Name, Namespace: testNs}, llmSvc); err != nil {
					return err
				}
				llmSvc.Spec.Router.Gateway.Refs = []kservev1alpha2.GatewayObjectReference{refB, refA}
				return envTest.Client.Update(ctx, llmSvc)
			}).WithContext(ctx).Should(Succeed())

			// Resources should remain stable
			fixture.VerifyGatewayEnvoyFilterExists(ctx, envTest.Client, testNs, gatewayName)
			fixture.VerifyGatewayEnvoyFilterExists(ctx, envTest.Client, testNs, secondGatewayName)
		})
	})

	Context("Gateway PodMonitor", func() {
		const exclusion = "istio-prometheus-ignore"
		const exclusionOwner = "odh-model-controller"
		rhclMonitor := func(namespace string) *monitoringv1.PodMonitor {
			data, err := os.ReadFile("testdata/rhcl-1.4.3-istio-podmonitor-spec.json")
			Expect(err).NotTo(HaveOccurred())
			m := &monitoringv1.PodMonitor{ObjectMeta: metav1.ObjectMeta{Name: "istio-pod-monitor", Namespace: namespace}}
			Expect(json.Unmarshal(data, &m.Spec)).To(Succeed())
			return m
		}
		istioDeployment := func(gw *gatewayapiv1.Gateway) *appsv1.Deployment {
			labels := map[string]string{"gateway.networking.k8s.io/gateway-name": gw.Name}
			return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: gw.Name, Namespace: gw.Namespace,
				Labels:          map[string]string{constants.IstioManagedLabel: constants.OpenShiftGatewayDeploymentManager},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: gatewayapiv1.GroupVersion.String(), Kind: "Gateway", Name: gw.Name, UID: gw.UID}}},
				Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"gateway.networking.k8s.io/gateway-name": gw.Name, constants.IstioManagedLabel: "istio.io-gateway-controller"},
						Annotations: map[string]string{"prometheus.io/port": "15020", "prometheus.io/scrape": "true"}},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "istio-proxy", Image: "istio/proxyv2:1.27.8", Ports: []corev1.ContainerPort{{Name: "metrics", ContainerPort: 15020, Protocol: corev1.ProtocolTCP}}}}},
				}},
			}
		}

		It("hands off and releases the named Gateway scrape on monitor and Deployment events", func(ctx SpecContext) {
			key := client.ObjectKey{Namespace: constants.DefaultGatewayNamespace, Name: constants.DefaultGatewayName}
			monitorKey := client.ObjectKey{Namespace: key.Namespace, Name: constants.GetGatewayPodMonitorName(key.Name)}
			var gw gatewayapiv1.Gateway
			Expect(envTest.Get(ctx, key, &gw)).To(Succeed())
			deployment := istioDeployment(&gw)
			kuadrant := rhclMonitor(key.Namespace)
			DeferCleanup(func(ctx SpecContext) {
				Expect(client.IgnoreNotFound(envTest.Delete(ctx, kuadrant))).To(Succeed())
				Expect(client.IgnoreNotFound(envTest.Delete(ctx, deployment))).To(Succeed())
				Expect(envTest.Get(ctx, key, &gw)).To(Succeed())
				delete(gw.Labels, constants.RhoaiObservabilityLabel)
				Expect(envTest.Update(ctx, &gw)).To(Succeed())
			})
			checkFilter := func(filtered bool) {
				Eventually(func(g Gomega) {
					var m monitoringv1.PodMonitor
					g.Expect(envTest.Get(ctx, monitorKey, &m)).To(Succeed())
					g.Expect(m.Spec.PodMetricsEndpoints[0].MetricRelabelConfigs != nil).To(Equal(filtered))
				}).WithContext(ctx).Should(Succeed())
			}
			checkMarker := func(present bool) {
				Eventually(func(g Gomega) {
					g.Expect(envTest.Get(ctx, key, &gw)).To(Succeed())
					infra := gw.Spec.Infrastructure
					g.Expect(infra != nil && infra.Labels[exclusion] == exclusionOwner).To(Equal(present))
				}).WithContext(ctx).Should(Succeed())
			}
			Expect(envTest.Create(ctx, deployment)).To(Succeed())
			checkFilter(true)
			checkMarker(false)
			Expect(envTest.Create(ctx, kuadrant)).To(Succeed())
			checkMarker(true)
			checkFilter(true)
			deployment.Spec.Template.Labels[exclusion] = exclusionOwner
			Expect(envTest.Update(ctx, deployment)).To(Succeed())
			checkFilter(false)
			kuadrant.Spec.PodMetricsEndpoints[0].Path = "/incompatible"
			Expect(envTest.Update(ctx, kuadrant)).To(Succeed())
			checkMarker(false)
			checkFilter(true)
			kuadrant.Spec.PodMetricsEndpoints[0].Path = "/stats/prometheus"
			Expect(envTest.Update(ctx, kuadrant)).To(Succeed())
			checkMarker(true)
			checkFilter(false)
			if gw.Labels == nil {
				gw.Labels = map[string]string{}
			}
			gw.Labels[constants.RhoaiObservabilityLabel] = "false"
			Expect(envTest.Update(ctx, &gw)).To(Succeed())
			checkMarker(false)
			deployment.Spec.Template.Spec.Containers[0].Ports = nil
			Expect(envTest.Update(ctx, deployment)).To(Succeed())
			// Complete a cleanup attempt against the excluded, now ineligible template.
			reconciler := llm.NewGatewayReconciler(envTest.Client, envTest.Client, envTest.Client.Scheme(), events.NewFakeRecorder(1))
			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			delete(deployment.Spec.Template.Labels, exclusion)
			Expect(envTest.Update(ctx, deployment)).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(envTest.Get(ctx, monitorKey, &monitoringv1.PodMonitor{}))
			}).WithContext(ctx).WithTimeout(5 * time.Second).Should(BeTrue())
		})

		DescribeTable("keeps gateway metrics filtered when it cannot own the handoff", func(ctx SpecContext, labelCount int, marker string, patchFails bool) {
			gw := fixture.ManagedGateway(constants.DefaultGatewayName, constants.DefaultGatewayNamespace, "openshift-default")
			gw.UID = "handoff-guard-gateway"
			if marker != "" {
				fixture.WithInfrastructureLabels(exclusion, marker)(gw)
			}
			for i := range labelCount {
				fixture.WithInfrastructureLabels(fmt.Sprintf("user-%d", i), "preserved")(gw)
			}
			d := istioDeployment(gw)
			if marker != "" {
				d.Spec.Template.Labels[exclusion] = marker
			}
			patches := 0
			patchErr := errors.New("injected exclusion patch failure")
			scheme := envTest.Client.Scheme()
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw, rhclMonitor(gw.Namespace), d).
				WithInterceptorFuncs(interceptor.Funcs{Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
					patches++
					return patchErr
				}}).Build()
			r := llm.NewGatewayReconciler(c, c, scheme, events.NewFakeRecorder(1))
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(gw)})
			if patchFails {
				Expect(err).To(MatchError(patchErr))
				Expect(patches).To(Equal(1))
			} else {
				Expect(err).NotTo(HaveOccurred())
				Expect(patches).To(BeZero())
			}
			var m monitoringv1.PodMonitor
			Expect(c.Get(ctx, client.ObjectKey{Namespace: gw.Namespace, Name: constants.GetGatewayPodMonitorName(gw.Name)}, &m)).To(Succeed())
			Expect(m.Spec.PodMetricsEndpoints[0].MetricRelabelConfigs).To(ConsistOf(HaveField("Action", "keep")))
		}, Entry("eight occupied labels", 8, "", false), Entry("user exclusion", 0, "user", false), Entry("patch failure", 7, "", true))

		It("reconciles the PodMonitor despite an AuthPolicy read error", func(ctx SpecContext) {
			gateway := fixture.ManagedGateway(constants.DefaultGatewayName, constants.DefaultGatewayNamespace, GatewayClassName)
			gateway.UID = "auth-error-gateway"
			authErr := errors.New("injected AuthPolicy read failure")
			scheme := envTest.Client.Scheme()
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gateway).
				WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*kuadrantv1.AuthPolicy); ok {
						return authErr
					}
					return c.Get(ctx, key, obj, opts...)
				}}).Build()
			r := llm.NewGatewayReconciler(c, c, scheme, events.NewFakeRecorder(1))
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(gateway)})
			Expect(err).To(MatchError(authErr))
			var monitor monitoringv1.PodMonitor
			key := client.ObjectKey{Namespace: gateway.Namespace, Name: constants.GetGatewayPodMonitorName(gateway.Name)}
			Expect(c.Get(ctx, key, &monitor)).To(Succeed())
			Expect(monitor.Spec.PodMetricsEndpoints[0].MetricRelabelConfigs).To(ConsistOf(HaveField("Action", "keep")))
		})

		DescribeTable("hands off a custom Istio Gateway and safely releases it",
			func(ctx SpecContext, explicitInfrastructure bool, optOut func(*gatewayapiv1.Gateway)) {
				gw := createGateway(ctx, "custom-gateway", fixture.WithClassName("istio"), func(gw *gatewayapiv1.Gateway) {
					gw.Annotations = map[string]string{constants.AuthorinoTLSBootstrapAnnotation: "true"}
					if explicitInfrastructure {
						gw.Labels = map[string]string{"app": "gateway"}
						fixture.WithInfrastructureLabels("user-label", "preserved")(gw)
					}
				})
				key := client.ObjectKeyFromObject(gw)
				monitorKey := client.ObjectKey{Namespace: key.Namespace, Name: constants.GetGatewayPodMonitorName(key.Name)}
				deployment := istioDeployment(gw)
				deployment.Labels[constants.IstioManagedLabel] = constants.IstioGatewayDeploymentManager
				Expect(envTest.Create(ctx, deployment)).To(Succeed())
				createLLMServiceForGateway(ctx, gw.Name)
				checkFilter := func(g Gomega, wantFiltered bool) {
					var monitor monitoringv1.PodMonitor
					g.Expect(envTest.Get(ctx, monitorKey, &monitor)).To(Succeed())
					filters := monitor.Spec.PodMetricsEndpoints[0].MetricRelabelConfigs
					if wantFiltered {
						g.Expect(filters).To(ConsistOf(HaveField("Action", "keep")))
					} else {
						g.Expect(filters).To(BeEmpty())
					}
				}
				Eventually(func(g Gomega) { checkFilter(g, true) }).WithContext(ctx).Should(Succeed())
				Expect(envTest.Create(ctx, rhclMonitor(key.Namespace))).To(Succeed())
				Eventually(func(g Gomega) {
					g.Expect(envTest.Get(ctx, key, gw)).To(Succeed())
					g.Expect(gw.Spec.Infrastructure).NotTo(BeNil())
					g.Expect(gw.Spec.Infrastructure.Labels).To(HaveKeyWithValue(gatewayapiv1.LabelKey(exclusion), gatewayapiv1.LabelValue(exclusionOwner)))
				}).WithContext(ctx).Should(Succeed())
				deployment.Spec.Template.Labels[exclusion] = exclusionOwner
				Expect(envTest.Update(ctx, deployment)).To(Succeed())
				Eventually(func(g Gomega) { checkFilter(g, false) }).WithContext(ctx).Should(Succeed())

				Expect(envTest.Get(ctx, key, gw)).To(Succeed())
				optOut(gw)
				Expect(envTest.Update(ctx, gw)).To(Succeed())
				filteredAndReleased := func(g Gomega) {
					g.Expect(envTest.Get(ctx, key, gw)).To(Succeed())
					if infra := gw.Spec.Infrastructure; infra != nil {
						g.Expect(infra.Labels).NotTo(HaveKey(gatewayapiv1.LabelKey(exclusion)))
					}
					checkFilter(g, true)
				}
				Eventually(filteredAndReleased).WithContext(ctx).Should(Succeed())
				delete(deployment.Spec.Template.Labels, exclusion)
				Expect(envTest.Update(ctx, deployment)).To(Succeed())
				Consistently(filteredAndReleased).WithContext(ctx).Should(Succeed())
				if explicitInfrastructure {
					Expect(gw.Spec.Infrastructure.Labels).To(HaveKeyWithValue(gatewayapiv1.LabelKey("user-label"), gatewayapiv1.LabelValue("preserved")))
				}
			},
			Entry("when top-level labels could be inherited", false, func(gw *gatewayapiv1.Gateway) {
				gw.Labels = map[string]string{"app": "gateway"}
			}),
			Entry("when marked unmanaged", true, func(gw *gatewayapiv1.Gateway) {
				gw.Annotations[constants.ODHManaged] = "false"
			}),
			Entry("when owned by a GatewayConfig even with TLS bootstrap enabled", true, func(gw *gatewayapiv1.Gateway) {
				controller := true
				gw.OwnerReferences = []metav1.OwnerReference{{APIVersion: "services.platform.opendatahub.io/v1alpha1", Kind: "GatewayConfig", Name: "platform", UID: "platform", Controller: &controller}}
			}),
		)

		It("should create PodMonitor with correct owner references", func(ctx SpecContext) {
			gatewayName := setupReferencedGateway(ctx)

			fixture.VerifyGatewayPodMonitorOwnerRef(ctx, envTest.Client, testNs, gatewayName)
		})

		It("should NOT create PodMonitor for unreferenced gateway", func(ctx SpecContext) {
			gatewayName := pkgtest.GenerateUniqueTestName("unreferenced-gateway")
			createGateway(ctx, gatewayName)

			fixture.VerifyGatewayPodMonitorNotExist(ctx, envTest.Client, testNs, gatewayName)
		})

		It("should delete PodMonitor when the only referencing LLMInferenceService is stopped", func(ctx SpecContext) {
			gatewayName := setupReferencedGateway(ctx)

			fixture.VerifyGatewayPodMonitorExists(ctx, envTest.Client, testNs, gatewayName)

			Eventually(func() error {
				llmSvc := &kservev1alpha2.LLMInferenceService{}
				if err := envTest.Client.Get(ctx, types.NamespacedName{Name: "test-llmisvc", Namespace: testNs}, llmSvc); err != nil {
					return err
				}
				if llmSvc.Annotations == nil {
					llmSvc.Annotations = make(map[string]string)
				}
				llmSvc.Annotations[kserveconstants.StopAnnotationKey] = "true"
				return envTest.Client.Update(ctx, llmSvc)
			}).WithContext(ctx).Should(Succeed())

			fixture.VerifyGatewayPodMonitorNotExist(ctx, envTest.Client, testNs, gatewayName)
		})

		It("should recreate PodMonitor when deleted", func(ctx SpecContext) {
			gatewayName := setupReferencedGateway(ctx)

			podMonitor := fixture.WaitForResource(ctx, envTest.Client, testNs, constants.GetGatewayPodMonitorName(gatewayName), &monitoringv1.PodMonitor{})
			Expect(envTest.Client.Delete(ctx, podMonitor)).Should(Succeed())

			fixture.VerifyGatewayPodMonitorExists(ctx, envTest.Client, testNs, gatewayName)
		})

		It("should NOT create PodMonitor when scrape label is false", func(ctx SpecContext) {
			gatewayName := pkgtest.GenerateUniqueTestName("no-scrape-gateway")
			createGateway(ctx, gatewayName, fixture.WithGatewayLabels(map[string]string{
				constants.RhoaiObservabilityLabel: "false",
			}))
			createLLMServiceForGateway(ctx, gatewayName)

			fixture.VerifyGatewayEnvoyFilterExists(ctx, envTest.Client, testNs, gatewayName)
			fixture.VerifyGatewayPodMonitorNotExist(ctx, envTest.Client, testNs, gatewayName)
		})
	})
})
