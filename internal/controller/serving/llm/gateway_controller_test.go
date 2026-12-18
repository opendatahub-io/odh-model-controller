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

	kservev1alpha2 "github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
	authorinov1beta3 "github.com/kuadrant/authorino/api/v1beta3"
	kuadrantv1 "github.com/kuadrant/kuadrant-operator/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	istioclientv1alpha3 "istio.io/client-go/pkg/apis/networking/v1alpha3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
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
		const (
			ignoreLabel    = "istio-prometheus-ignore"
			explicitLabels = "labels"
			gatewayLabel   = "gateway.networking.k8s.io/gateway-name"
			istioManaged   = "gateway.istio.io/managed"
			controllerName = "odh-model-controller"
		)

		kuadrantMonitor := func(namespace string) *monitoringv1.PodMonitor {
			return &monitoringv1.PodMonitor{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "istio-pod-monitor"},
				Spec: monitoringv1.PodMonitorSpec{
					Selector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
						Key: ignoreLabel, Operator: metav1.LabelSelectorOpDoesNotExist,
					}}},
					// Shape emitted by the Kuadrant release-v1.4 producer.
					PodMetricsEndpoints: []monitoringv1.PodMetricsEndpoint{{
						Path: "/stats/prometheus", Interval: "30s",
						// OpenShift's PodMonitor CRD defaults the legacy secret reference.
						HTTPConfigWithProxy: monitoringv1.HTTPConfigWithProxy{HTTPConfig: monitoringv1.HTTPConfig{
							HTTPConfigWithoutTLS: monitoringv1.HTTPConfigWithoutTLS{BearerTokenSecret: &corev1.SecretKeySelector{}},
						}},
						RelabelConfigs: []monitoringv1.RelabelConfig{
							{Action: "keep", SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_pod_container_name"}, Regex: "istio-proxy"},
							{Action: "keep", SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_pod_annotationpresent_prometheus_io_scrape"}},
							{Action: "replace", SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_pod_annotation_prometheus_io_port", "__meta_kubernetes_pod_ip"}, TargetLabel: "__address__", Regex: `(\\d+);(([A-Fa-f0-9]{1,4}::?){1,7}[A-Fa-f0-9]{1,4})`, Replacement: ptr.To(`[$2]:$1`)},
							{Action: "replace", SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_pod_annotation_prometheus_io_port", "__meta_kubernetes_pod_ip"}, TargetLabel: "__address__", Regex: `(\\d+);((([0-9]+?)(\\.|$)){4})`, Replacement: ptr.To(`$2:$1`)},
							{Action: "labeldrop", Regex: "__meta_kubernetes_pod_label_(.+)"},
							{Action: "replace", SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_namespace"}, TargetLabel: "namespace"},
							{Action: "replace", SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_pod_name"}, TargetLabel: "pod_name"},
						},
					}},
				},
			}
		}
		createKuadrantMonitor := func(ctx SpecContext) *monitoringv1.PodMonitor {
			monitor := kuadrantMonitor(testNs)
			Expect(envTest.Create(ctx, monitor)).To(Succeed())
			return monitor
		}

		gatewayDeployment := func(gateway *gatewayapiv1.Gateway) *appsv1.Deployment {
			selector := map[string]string{gatewayLabel: gateway.Name}
			return &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: gateway.Name + "-istio", Namespace: gateway.Namespace, Labels: selector, OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "gateway.networking.k8s.io/v1beta1", Kind: "Gateway", Name: gateway.Name, UID: gateway.UID,
				}}},
				Spec: appsv1.DeploymentSpec{
					Selector: &metav1.LabelSelector{MatchLabels: selector},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels:      map[string]string{gatewayLabel: gateway.Name, istioManaged: "istio.io-gateway-controller"},
							Annotations: map[string]string{"prometheus.io/port": "15020", "prometheus.io/scrape": "true"},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{
							Name: "istio-proxy", Image: "istio/proxyv2:1.27.8",
							Ports: []corev1.ContainerPort{{Name: "metrics", ContainerPort: 15020, Protocol: corev1.ProtocolTCP}},
						}}},
					},
				},
			}
		}
		// Envtest has no Istio controller; only propagate the label after ODH requests it.
		renderExclusion := func(ctx SpecContext, deployment *appsv1.Deployment, expected string) {
			Eventually(func(g Gomega) {
				var gateway gatewayapiv1.Gateway
				g.Expect(envTest.Get(ctx, client.ObjectKey{Namespace: deployment.Namespace, Name: deployment.OwnerReferences[0].Name}, &gateway)).To(Succeed())
				g.Expect(gateway.Spec.Infrastructure).NotTo(BeNil())
				g.Expect(gateway.Spec.Infrastructure.Labels).To(HaveKeyWithValue(gatewayapiv1.LabelKey(ignoreLabel), gatewayapiv1.LabelValue(expected)))
			}).Should(Succeed())
			deployment.Spec.Template.Labels[ignoreLabel] = expected
			Expect(envTest.Update(ctx, deployment)).To(Succeed())
		}

		DescribeTable("retains a safe PodMonitor if the exclusion patch fails", func(ctx SpecContext, cleanup bool) {
			gateway := fixture.ManagedGateway(constants.DefaultGatewayName, constants.DefaultGatewayNamespace, GatewayClassName,
				fixture.WithGatewayLabels(map[string]string{constants.ODHManaged: "false"}))
			key := client.ObjectKey{Namespace: gateway.Namespace, Name: constants.GetGatewayPodMonitorName(gateway.Name)}
			patchErr := errors.New("injected Gateway patch failure")
			scheme := envTest.Client.Scheme()
			gateway.UID = "fake-gateway"
			objects := []client.Object{gateway, kuadrantMonitor(gateway.Namespace), gatewayDeployment(gateway)}
			if cleanup {
				gateway.Labels[constants.RhoaiObservabilityLabel] = "false"
				fixture.WithInfrastructureLabels(ignoreLabel, controllerName)(gateway)
				objects = append(objects, &monitoringv1.PodMonitor{ObjectMeta: metav1.ObjectMeta{
					Name: key.Name, Namespace: key.Namespace, Labels: map[string]string{"app.kubernetes.io/managed-by": controllerName},
				}})
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
					var monitor monitoringv1.PodMonitor
					Expect(c.Get(ctx, key, &monitor)).To(Succeed())
					if !cleanup {
						Expect(monitor.Spec.PodMetricsEndpoints[0].MetricRelabelConfigs).To(ConsistOf(HaveField("Action", "keep")))
					}
					return patchErr
				}}).Build()
			r := llm.NewGatewayReconciler(c, scheme, events.NewFakeRecorder(1))
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(gateway)})
			Expect(errors.Is(err, patchErr)).To(BeTrue(), "reconcile error: %v", err)
			var monitor monitoringv1.PodMonitor
			Expect(c.Get(ctx, key, &monitor)).To(Succeed())
			if !cleanup {
				Expect(monitor.Spec.PodMetricsEndpoints[0].MetricRelabelConfigs).To(ConsistOf(HaveField("Action", "keep")))
			}
		}, Entry("acquiring the exclusion", false), Entry("releasing the exclusion", true))

		It("restores the ODH scrape even if AuthPolicy reconciliation fails", func(ctx SpecContext) {
			gateway := fixture.ManagedGateway(constants.DefaultGatewayName, constants.DefaultGatewayNamespace, GatewayClassName,
				fixture.WithInfrastructureLabels(ignoreLabel, controllerName))
			gateway.UID = "fake-gateway"
			deployment := gatewayDeployment(gateway)
			deployment.Spec.Template.Labels[ignoreLabel] = controllerName
			authErr := errors.New("injected AuthPolicy read failure")
			scheme := envTest.Client.Scheme()
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gateway, kuadrantMonitor(gateway.Namespace), deployment).
				WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*kuadrantv1.AuthPolicy); ok {
						return authErr
					}
					return c.Get(ctx, key, obj, opts...)
				}}).Build()
			r := llm.NewGatewayReconciler(c, scheme, events.NewFakeRecorder(1))
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(gateway)})
			Expect(errors.Is(err, authErr)).To(BeTrue(), "reconcile error: %v", err)
			var monitor monitoringv1.PodMonitor
			key := client.ObjectKey{Namespace: gateway.Namespace, Name: constants.GetGatewayPodMonitorName(gateway.Name)}
			Expect(c.Get(ctx, key, &monitor)).To(Succeed())
			Expect(monitor.Spec.PodMetricsEndpoints[0].MetricRelabelConfigs).To(BeEmpty())
		})

		It("should create a filtered PodMonitor when Kuadrant is absent", func(ctx SpecContext) {
			gatewayName := setupReferencedGateway(ctx)

			fixture.VerifyGatewayPodMonitorExists(ctx, envTest.Client, testNs, gatewayName)
			monitor := fixture.WaitForResource(ctx, envTest.Client, testNs, constants.GetGatewayPodMonitorName(gatewayName), &monitoringv1.PodMonitor{})
			endpoint := monitor.Spec.PodMetricsEndpoints[0]
			Expect(endpoint.MetricRelabelConfigs).To(ConsistOf(HaveField("Action", "keep")))
			var gateway gatewayapiv1.Gateway
			Expect(envTest.Get(ctx, client.ObjectKey{Namespace: testNs, Name: gatewayName}, &gateway)).To(Succeed())
			if infra := gateway.Spec.Infrastructure; infra != nil {
				Expect(infra.Labels).NotTo(HaveKey(gatewayapiv1.LabelKey(ignoreLabel)))
			}
			Expect(endpoint.RelabelConfigs).To(ContainElements(
				HaveField("TargetLabel", "llm_isvc_gateway"), HaveField("TargetLabel", "gateway_name")))
		})

		DescribeTable("coordinates Kuadrant exclusion without overwriting user labels", func(ctx SpecContext, infrastructure string, userOptOut bool, labelCount int) {
			createKuadrantMonitor(ctx)
			gatewayName := pkgtest.GenerateUniqueTestName("scrape-owner")
			labels := map[string]string{"user-label": "preserved"}
			if userOptOut {
				// Kuadrant checks presence, not the label's value.
				labels[ignoreLabel] = ""
			}
			opts := make([]fixture.GatewayOption, 0, 2)
			opts = append(opts, fixture.WithGatewayLabels(labels), func(gw *gatewayapiv1.Gateway) {
				switch infrastructure {
				case "absent":
					gw.Spec.Infrastructure = nil
				case "parametersRef":
					gw.Spec.Infrastructure.ParametersRef = &gatewayapiv1.LocalParametersReference{Kind: "ConfigMap", Name: "gateway-clusterip"}
				case explicitLabels:
					gw.Spec.Infrastructure.Annotations = map[gatewayapiv1.AnnotationKey]gatewayapiv1.AnnotationValue{"user-annotation": "preserved"}
					for key, value := range labels {
						fixture.WithInfrastructureLabels(key, value)(gw)
					}
					for i := len(labels); i < labelCount; i++ {
						fixture.WithInfrastructureLabels(fmt.Sprintf("user-label-%d", i), "preserved")(gw)
					}
				}
			})
			gateway := createGateway(ctx, gatewayName, opts...)
			deployment := gatewayDeployment(gateway)
			Expect(envTest.Create(ctx, deployment)).To(Succeed())
			originalInfrastructure := gateway.Spec.Infrastructure.DeepCopy()
			key := client.ObjectKeyFromObject(gateway)
			createLLMServiceForGateway(ctx, gatewayName)
			fixture.VerifyGatewayPodMonitorExists(ctx, envTest.Client, testNs, gatewayName)
			expected := controllerName
			if userOptOut && infrastructure == explicitLabels {
				expected = ""
			}
			canTakeOver := labelCount < 8 || expected == ""
			verifyLabels := func(g Gomega, enabled bool) {
				g.Expect(envTest.Get(ctx, key, gateway)).To(Succeed())
				g.Expect(gateway.Labels).To(HaveKeyWithValue("user-label", "preserved"))
				if userOptOut {
					g.Expect(gateway.Labels).To(HaveKeyWithValue(ignoreLabel, ""))
				} else {
					g.Expect(gateway.Labels).NotTo(HaveKey(ignoreLabel))
				}
				// OpenShift disables metadata inheritance; only explicit infrastructure labels reach pods.
				g.Expect(gateway.Spec.Infrastructure).NotTo(BeNil())
				if originalInfrastructure != nil {
					g.Expect(gateway.Spec.Infrastructure.ParametersRef).To(Equal(originalInfrastructure.ParametersRef))
					g.Expect(gateway.Spec.Infrastructure.Annotations).To(Equal(originalInfrastructure.Annotations))
				}
				actual := make(map[string]string)
				for k, v := range gateway.Spec.Infrastructure.Labels {
					actual[string(k)] = string(v)
				}
				if infrastructure == explicitLabels {
					for k, v := range originalInfrastructure.Labels {
						g.Expect(actual).To(HaveKeyWithValue(string(k), string(v)))
					}
				}
				if (enabled && canTakeOver) || expected == "" {
					g.Expect(actual).To(HaveKeyWithValue(ignoreLabel, expected))
				} else {
					g.Expect(actual).NotTo(HaveKey(ignoreLabel))
				}
			}
			if canTakeOver {
				renderExclusion(ctx, deployment, expected)
			}
			Eventually(func(g Gomega) {
				verifyLabels(g, true)
				var monitor monitoringv1.PodMonitor
				g.Expect(envTest.Get(ctx, client.ObjectKey{Namespace: testNs, Name: constants.GetGatewayPodMonitorName(gatewayName)}, &monitor)).To(Succeed())
				g.Expect(monitor.Spec.PodMetricsEndpoints).To(HaveLen(1))
				g.Expect(monitor.Spec.PodMetricsEndpoints[0].MetricRelabelConfigs == nil).To(Equal(canTakeOver))
			}).Should(Succeed())
			// Release only our exclusion when monitoring is disabled.
			Eventually(func() error {
				if err := envTest.Get(ctx, key, gateway); err != nil {
					return err
				}
				if gateway.Labels == nil {
					gateway.Labels = make(map[string]string)
				}
				gateway.Labels[constants.RhoaiObservabilityLabel] = "false"
				return envTest.Update(ctx, gateway)
			}).Should(Succeed())
			fixture.VerifyGatewayPodMonitorNotExist(ctx, envTest.Client, testNs, gatewayName)
			Eventually(func(g Gomega) { verifyLabels(g, false) }).Should(Succeed())
			Eventually(func() error {
				if err := envTest.Get(ctx, key, gateway); err != nil {
					return err
				}
				delete(gateway.Labels, constants.RhoaiObservabilityLabel)
				return envTest.Update(ctx, gateway)
			}).Should(Succeed())
			fixture.VerifyGatewayPodMonitorExists(ctx, envTest.Client, testNs, gatewayName)
			Eventually(func(g Gomega) { verifyLabels(g, true) }).Should(Succeed())
		},
			Entry("absent infrastructure", "absent", false, 0),
			Entry("empty infrastructure", "empty", false, 0),
			Entry("parametersRef-only infrastructure", "parametersRef", false, 0),
			Entry("seven explicit infrastructure labels", explicitLabels, false, 7),
			Entry("eight explicit infrastructure labels", explicitLabels, false, 8),
			Entry("preserves user Gateway opt-out", "absent", true, 0),
			Entry("eight labels including a user infrastructure opt-out", explicitLabels, true, 8),
		)

		It("does not exclude Kuadrant when the PodMonitor is user-managed", func(ctx SpecContext) {
			createKuadrantMonitor(ctx)
			gatewayName := pkgtest.GenerateUniqueTestName("external-monitor")
			gateway := createGateway(ctx, gatewayName)
			Expect(envTest.Create(ctx, gatewayDeployment(gateway))).To(Succeed())
			monitor := &monitoringv1.PodMonitor{ObjectMeta: metav1.ObjectMeta{
				Name: constants.GetGatewayPodMonitorName(gatewayName), Namespace: testNs,
			}}
			Expect(envTest.Create(ctx, monitor)).To(Succeed())
			createLLMServiceForGateway(ctx, gatewayName)
			fixture.VerifyGatewayAuthPolicyExists(ctx, envTest.Client, testNs, gatewayName)
			Consistently(func(g Gomega) {
				g.Expect(envTest.Get(ctx, client.ObjectKeyFromObject(gateway), gateway)).To(Succeed())
				g.Expect(gateway.Labels).NotTo(HaveKey(ignoreLabel))
				g.Expect(gateway.Spec.Infrastructure == nil || len(gateway.Spec.Infrastructure.Labels) == 0).To(BeTrue())
			}).Should(Succeed())
		})

		It("hands off and restores scraping when the Kuadrant monitor changes", func(ctx SpecContext) {
			gatewayName := setupReferencedGateway(ctx)
			gatewayKey := client.ObjectKey{Namespace: testNs, Name: gatewayName}
			monitorKey := client.ObjectKey{Namespace: testNs, Name: constants.GetGatewayPodMonitorName(gatewayName)}
			var gateway gatewayapiv1.Gateway
			Expect(envTest.Get(ctx, gatewayKey, &gateway)).To(Succeed())
			deployment := gatewayDeployment(&gateway)
			Expect(envTest.Create(ctx, deployment)).To(Succeed())
			verify := func(full, wantExcluded bool) {
				Eventually(func(g Gomega) {
					var gateway gatewayapiv1.Gateway
					var monitor monitoringv1.PodMonitor
					g.Expect(envTest.Get(ctx, gatewayKey, &gateway)).To(Succeed())
					g.Expect(envTest.Get(ctx, monitorKey, &monitor)).To(Succeed())
					excluded := gateway.Spec.Infrastructure != nil && gateway.Spec.Infrastructure.Labels[ignoreLabel] == controllerName
					g.Expect(excluded).To(Equal(wantExcluded))
					g.Expect(monitor.Spec.PodMetricsEndpoints).To(HaveLen(1))
					endpoint := monitor.Spec.PodMetricsEndpoints[0]
					if full {
						g.Expect(endpoint.MetricRelabelConfigs).To(BeEmpty())
					} else {
						g.Expect(endpoint.MetricRelabelConfigs).To(ConsistOf(HaveField("Action", "keep")))
					}
					g.Expect(endpoint.RelabelConfigs).To(ContainElements(
						HaveField("TargetLabel", "llm_isvc_gateway"), HaveField("TargetLabel", "gateway_name")))
				}).Should(Succeed())
			}
			verify(false, false)
			kuadrant := createKuadrantMonitor(ctx)
			verify(false, true) // Gateway requested an exclusion, but Istio hasn't rendered it.
			renderExclusion(ctx, deployment, controllerName)
			verify(true, true)

			endpoint := kuadrant.Spec.PodMetricsEndpoints[0].DeepCopy()
			kuadrant.Spec.PodMetricsEndpoints[0] = monitoringv1.PodMetricsEndpoint{Path: endpoint.Path, Port: ptr.To("missing-port")}
			Expect(envTest.Update(ctx, kuadrant)).To(Succeed())
			verify(false, false)
			kuadrant.Spec.PodMetricsEndpoints[0] = *endpoint.DeepCopy()
			kuadrant.Spec.Selector.MatchLabels = map[string]string{istioManaged: "istio.io-gateway-controller"}
			Expect(envTest.Update(ctx, kuadrant)).To(Succeed())
			verify(true, true)
			kuadrant.Spec.PodMetricsEndpoints[0].RelabelConfigs = append(kuadrant.Spec.PodMetricsEndpoints[0].RelabelConfigs,
				monitoringv1.RelabelConfig{Action: "drop", SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_pod_container_name"}, Regex: "istio-proxy"})
			Expect(envTest.Update(ctx, kuadrant)).To(Succeed())
			verify(false, false)
			kuadrant.Spec.PodMetricsEndpoints[0] = *endpoint
			Expect(envTest.Update(ctx, kuadrant)).To(Succeed())
			verify(true, true)
			kuadrant.Spec.Selector.MatchLabels = map[string]string{"gateway.networking.k8s.io/managed": "istio.io-gateway-controller"}
			Expect(envTest.Update(ctx, kuadrant)).To(Succeed())
			verify(false, false)
			kuadrant.Spec.Selector.MatchLabels = nil
			Expect(envTest.Update(ctx, kuadrant)).To(Succeed())
			verify(true, true)
			Expect(envTest.Delete(ctx, kuadrant)).To(Succeed())
			verify(false, false)
		})

		It("returns the scrape to Kuadrant when Istio renames the metrics port", func(ctx SpecContext) {
			createKuadrantMonitor(ctx)
			gateway := createGateway(ctx, "overlaid-gateway")
			deployment := gatewayDeployment(gateway)
			Expect(envTest.Create(ctx, deployment)).To(Succeed())
			createLLMServiceForGateway(ctx, gateway.Name)
			renderExclusion(ctx, deployment, controllerName)
			monitorKey := client.ObjectKey{Namespace: testNs, Name: constants.GetGatewayPodMonitorName(gateway.Name)}
			Eventually(func(g Gomega) {
				var monitor monitoringv1.PodMonitor
				g.Expect(envTest.Get(ctx, monitorKey, &monitor)).To(Succeed())
				g.Expect(monitor.Spec.PodMetricsEndpoints[0].MetricRelabelConfigs).To(BeEmpty())
			}).Should(Succeed())
			deployment.Spec.Template.Spec.Containers[0].Ports[0].Name = "renamed-metrics"
			Expect(envTest.Update(ctx, deployment)).To(Succeed())
			Eventually(func(g Gomega) {
				var monitor monitoringv1.PodMonitor
				g.Expect(envTest.Get(ctx, monitorKey, &monitor)).To(Succeed())
				g.Expect(monitor.Spec.PodMetricsEndpoints[0].MetricRelabelConfigs).NotTo(BeEmpty())
				g.Expect(envTest.Get(ctx, client.ObjectKeyFromObject(gateway), gateway)).To(Succeed())
				g.Expect(gateway.Spec.Infrastructure.Labels).NotTo(HaveKey(gatewayapiv1.LabelKey(ignoreLabel)))
			}).Should(Succeed())
		})

		It("releases the exclusion when the ODH PodMonitor becomes user-managed", func(ctx SpecContext) {
			createKuadrantMonitor(ctx)
			gateway := createGateway(ctx, "relinquished-gateway")
			deployment := gatewayDeployment(gateway)
			Expect(envTest.Create(ctx, deployment)).To(Succeed())
			createLLMServiceForGateway(ctx, gateway.Name)
			renderExclusion(ctx, deployment, controllerName)
			monitorKey := client.ObjectKey{Namespace: testNs, Name: constants.GetGatewayPodMonitorName(gateway.Name)}
			Eventually(func(g Gomega) {
				var monitor monitoringv1.PodMonitor
				g.Expect(envTest.Get(ctx, monitorKey, &monitor)).To(Succeed())
				g.Expect(monitor.Spec.PodMetricsEndpoints[0].MetricRelabelConfigs).To(BeEmpty())
			}).Should(Succeed())
			userSelector := map[string]string{"user-label": "other-pods"}
			Eventually(func() error {
				var monitor monitoringv1.PodMonitor
				if err := envTest.Get(ctx, monitorKey, &monitor); err != nil {
					return err
				}
				monitor.Labels[constants.ODHManaged] = "false"
				monitor.Spec.Selector.MatchLabels = userSelector
				return envTest.Update(ctx, &monitor)
			}).Should(Succeed())
			Eventually(func(g Gomega) {
				var monitor monitoringv1.PodMonitor
				g.Expect(envTest.Get(ctx, monitorKey, &monitor)).To(Succeed())
				g.Expect(monitor.Spec.Selector.MatchLabels).To(Equal(userSelector))
				g.Expect(envTest.Get(ctx, client.ObjectKeyFromObject(gateway), gateway)).To(Succeed())
				g.Expect(gateway.Spec.Infrastructure.Labels).NotTo(HaveKey(gatewayapiv1.LabelKey(ignoreLabel)))
			}).Should(Succeed())
		})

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
			createKuadrantMonitor(ctx)
			gatewayName := setupReferencedGateway(ctx)

			fixture.VerifyGatewayPodMonitorExists(ctx, envTest.Client, testNs, gatewayName)
			gateway := &gatewayapiv1.Gateway{}
			key := types.NamespacedName{Name: gatewayName, Namespace: testNs}
			Expect(envTest.Get(ctx, key, gateway)).To(Succeed())
			deployment := gatewayDeployment(gateway)
			Expect(envTest.Create(ctx, deployment)).To(Succeed())
			renderExclusion(ctx, deployment, controllerName)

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
			Eventually(func(g Gomega) {
				g.Expect(envTest.Get(ctx, key, gateway)).To(Succeed())
				g.Expect(gateway.Labels).NotTo(HaveKey(ignoreLabel))
				g.Expect(gateway.Spec.Infrastructure.Labels).NotTo(HaveKey(gatewayapiv1.LabelKey(ignoreLabel)))
			}).Should(Succeed())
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
