/*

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

package reconcilers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"

	"github.com/go-logr/logr"
	kservev1beta1 "github.com/kserve/kserve/pkg/apis/serving/v1beta1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/opendatahub-io/odh-model-controller/internal/controller/constants"
	"github.com/opendatahub-io/odh-model-controller/internal/controller/utils"
)

var (
	aiHubNamespaceField         = []string{"spec", "components", "aiHub", "instancesNamespace"}
	modelRegistryNamespaceField = []string{"spec", "components", "modelregistry", "registriesNamespace"}
)

// newDSC builds a DataScienceCluster of the given version carrying the namespace at the given path.
func newDSC(version string, namespaceField []string, namespace string) *unstructured.Unstructured {
	dsc := &unstructured.Unstructured{}
	dsc.SetGroupVersionKind(utils.GroupKind.DataScienceCluster.WithVersion(version))
	dsc.SetName("default-dsc")

	if namespaceField != nil {
		Expect(unstructured.SetNestedField(dsc.Object, namespace, namespaceField...)).To(Succeed())
	}

	return dsc
}

// newClientServing builds a client whose RESTMapper only knows the given versions, in preference
// order, mimicking a cluster that has retired the versions it does not list.
func newClientServing(versions []string, objects ...client.Object) client.Client {
	groupKind := utils.GroupKind.DataScienceCluster

	groupVersions := make([]schema.GroupVersion, 0, len(versions))
	for _, version := range versions {
		groupVersions = append(groupVersions, schema.GroupVersion{Group: groupKind.Group, Version: version})
	}

	mapper := meta.NewDefaultRESTMapper(groupVersions)
	for _, version := range versions {
		mapper.Add(groupKind.WithVersion(version), meta.RESTScopeRoot)
	}

	return fake.NewClientBuilder().WithRESTMapper(mapper).WithObjects(objects...).Build()
}

var _ = Describe("Model Registry reconciler", func() {
	Describe("resolving the Model Registry namespace from a DataScienceCluster", func() {
		DescribeTable("should read the field belonging to the served version",
			func(namespaceField []string) {
				dsc := newDSC("v3", namespaceField, "model-registries")

				namespace, err := modelRegistryNamespace(dsc)

				Expect(err).NotTo(HaveOccurred())
				Expect(namespace).To(Equal("model-registries"))
			},
			Entry("AI Hub field, as used by DataScienceCluster v3", aiHubNamespaceField),
			Entry("legacy Model Registry field, as used by v1 and v2", modelRegistryNamespaceField),
		)

		DescribeTable("should fail when no namespace is set",
			func(namespaceField []string, namespace string) {
				_, err := modelRegistryNamespace(newDSC("v3", namespaceField, namespace))

				Expect(err).To(MatchError(errGetMRNamespaceFromDSC))
			},
			Entry("neither field present", nil, ""),
			Entry("AI Hub field empty", aiHubNamespaceField, ""),
			Entry("legacy field empty", modelRegistryNamespaceField, ""),
		)
	})

	Describe("constructing the reconciler", func() {
		DescribeTable("should succeed against the versions a cluster serves",
			func(versions []string, namespaceField []string) {
				cli := newClientServing(versions, newDSC(versions[0], namespaceField, "model-registries"))

				reconciler, err := NewModelRegistryInferenceServiceReconciler(cli, logr.Discard(), false, "")

				Expect(err).NotTo(HaveOccurred())
				Expect(reconciler).NotTo(BeNil())
			},
			// RHOAI 3.6 no longer serves v1, which used to be hardcoded here.
			Entry("v3 only", []string{"v3"}, aiHubNamespaceField),
			Entry("v3 preferred, v2 still served", []string{"v3", "v2"}, aiHubNamespaceField),
			Entry("v2 only", []string{"v2"}, modelRegistryNamespaceField),
			Entry("legacy v1", []string{"v1"}, modelRegistryNamespaceField),
		)

		It("should fail when the DataScienceCluster API is not served at all", func() {
			cli := fake.NewClientBuilder().WithRESTMapper(meta.NewDefaultRESTMapper(nil)).Build()

			_, err := NewModelRegistryInferenceServiceReconciler(cli, logr.Discard(), false, "")

			Expect(err).To(MatchError(errGetDSC))
		})

		It("should fail when more than one DataScienceCluster exists", func() {
			first := newDSC("v3", aiHubNamespaceField, "model-registries")
			second := newDSC("v3", aiHubNamespaceField, "other-registries")
			second.SetName("second-dsc")

			cli := newClientServing([]string{"v3"}, first, second)

			_, err := NewModelRegistryInferenceServiceReconciler(cli, logr.Discard(), false, "")

			Expect(err).To(MatchError(errGetDSC))
		})
	})
})

// recordingTransport records the target host and Authorization header of every
// outbound request and fails it, so no real network traffic happens.
type recordingTransport struct {
	mu       sync.Mutex
	hosts    []string
	authHdrs []string
}

func (t *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.hosts = append(t.hosts, req.URL.Host)
	t.authHdrs = append(t.authHdrs, req.Header.Get("Authorization"))
	return nil, errors.New("outbound request blocked by test")
}

func (t *recordingTransport) recordedHosts() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.hosts...)
}

var _ = Describe("ModelRegistryInferenceServiceReconciler", func() {
	const (
		registriesNamespace = "rhoai-model-registries"
		userNamespace       = "user-ns"
		isvcName            = "my-model"
		legitHost           = "legit-mr.example"
		attackerSvcHost     = "attacker-svc.example"
		attackerURLHost     = "attacker-url.example:8888"
		bearerToken         = "controller-sa-token"
	)

	var (
		scheme    *runtime.Scheme
		mapper    *meta.DefaultRESTMapper
		transport *recordingTransport
	)

	newMRDSC := func() *unstructured.Unstructured {
		return newDSC("v3", aiHubNamespaceField, registriesNamespace)
	}

	newMRService := func(namespace, externalHost string) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "registry",
				Namespace:   namespace,
				Labels:      map[string]string{"component": "model-registry"},
				Annotations: map[string]string{constants.ModelRegistryServiceAnnotation: externalHost},
			},
			Spec: corev1.ServiceSpec{
				Ports: []corev1.ServicePort{{Name: "http-api", Port: 8080}},
			},
		}
	}

	newISVC := func(extraLabels, annotations map[string]string) *kservev1beta1.InferenceService {
		labels := map[string]string{
			constants.ModelRegistryRegisteredModelIdLabel: "1",
			constants.ModelRegistryModelVersionIdLabel:    "1",
		}
		for k, v := range extraLabels {
			labels[k] = v
		}
		return &kservev1beta1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{
				Name:        isvcName,
				Namespace:   userNamespace,
				Labels:      labels,
				Annotations: annotations,
			},
		}
	}

	// newDeletingISVC returns an already registered InferenceService that is being
	// deleted and still carries the model registry finalizer, with user-controlled
	// registry location overrides set.
	newDeletingISVC := func() *kservev1beta1.InferenceService {
		isvc := newISVC(
			map[string]string{
				constants.ModelRegistryInferenceServiceIdLabel: "5",
				constants.ModelRegistryNamespaceLabel:          userNamespace,
			},
			map[string]string{constants.ModelRegistryUrlAnnotation: "http://" + attackerURLHost + "/steal"},
		)
		now := metav1.Now()
		isvc.DeletionTimestamp = &now
		isvc.Finalizers = []string{constants.ModelRegistryFinalizer}
		return isvc
	}

	reconcileWithClient := func(objs ...client.Object) (client.Client, error) {
		cl := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithObjects(objs...).Build()

		mrReconciler, err := NewModelRegistryInferenceServiceReconciler(cl, logr.Discard(), false, bearerToken)
		Expect(err).NotTo(HaveOccurred())
		mrReconciler.OverrideHTTPClient(&http.Client{Transport: transport})

		_, err = mrReconciler.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Name: isvcName, Namespace: userNamespace},
		})
		return cl, err
	}

	reconcile := func(objs ...client.Object) error {
		_, err := reconcileWithClient(objs...)
		return err
	}

	expectISVCDeleted := func(cl client.Client) {
		err := cl.Get(context.Background(), types.NamespacedName{Name: isvcName, Namespace: userNamespace},
			&kservev1beta1.InferenceService{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "finalizer should be removed and the InferenceService deleted, got: %v", err)
	}

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(kservev1beta1.AddToScheme(scheme)).To(Succeed())
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		dscGVK := utils.GroupKind.DataScienceCluster.WithVersion("v3")
		scheme.AddKnownTypeWithName(dscGVK, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(dscGVK.GroupVersion().WithKind(dscGVK.Kind+"List"), &unstructured.UnstructuredList{})

		mapper = meta.NewDefaultRESTMapper([]schema.GroupVersion{dscGVK.GroupVersion()})
		mapper.Add(dscGVK, meta.RESTScopeRoot)
		mapper.Add(corev1.SchemeGroupVersion.WithKind("Service"), meta.RESTScopeNamespace)
		mapper.Add(kservev1beta1.SchemeGroupVersion.WithKind("InferenceService"), meta.RESTScopeNamespace)

		transport = &recordingTransport{}
	})

	It("uses the Model Registry service from the DataScienceCluster registries namespace", func() {
		err := reconcile(
			newMRDSC(),
			newMRService(registriesNamespace, legitHost),
			newISVC(nil, nil),
		)
		Expect(err).To(HaveOccurred()) // the recording transport fails every request

		Expect(transport.recordedHosts()).NotTo(BeEmpty())
		Expect(transport.recordedHosts()).To(HaveEach(legitHost))
		Expect(transport.authHdrs).To(HaveEach("Bearer " + bearerToken))
	})

	It("ignores the model registry URL annotation on the InferenceService", func() {
		err := reconcile(
			newMRDSC(),
			newMRService(registriesNamespace, legitHost),
			newISVC(nil, map[string]string{
				constants.ModelRegistryUrlAnnotation: "http://" + attackerURLHost + "/steal",
			}),
		)
		Expect(err).To(HaveOccurred())

		Expect(transport.recordedHosts()).NotTo(BeEmpty())
		Expect(transport.recordedHosts()).NotTo(ContainElement(attackerURLHost))
		Expect(transport.recordedHosts()).To(HaveEach(legitHost))
	})

	It("ignores the model registry namespace label on the InferenceService", func() {
		err := reconcile(
			newMRDSC(),
			newMRService(registriesNamespace, legitHost),
			newMRService(userNamespace, attackerSvcHost),
			newISVC(map[string]string{constants.ModelRegistryNamespaceLabel: userNamespace}, nil),
		)
		Expect(err).To(HaveOccurred())

		Expect(transport.recordedHosts()).NotTo(BeEmpty())
		Expect(transport.recordedHosts()).NotTo(ContainElement(attackerSvcHost))
		Expect(transport.recordedHosts()).To(HaveEach(legitHost))
	})

	It("does not contact any endpoint when only user-controlled registry locations exist", func() {
		err := reconcile(
			newMRDSC(),
			newMRService(userNamespace, attackerSvcHost),
			newISVC(
				map[string]string{constants.ModelRegistryNamespaceLabel: userNamespace},
				map[string]string{constants.ModelRegistryUrlAnnotation: "http://" + attackerURLHost},
			),
		)
		Expect(err).To(MatchError(ContainSubstring("no model registry services found in the namespace " + registriesNamespace)))
		Expect(transport.recordedHosts()).To(BeEmpty())
	})

	It("ignores registry location overrides added to an already registered InferenceService", func() {
		err := reconcile(
			newMRDSC(),
			newMRService(registriesNamespace, legitHost),
			newMRService(userNamespace, attackerSvcHost),
			newISVC(
				map[string]string{
					constants.ModelRegistryInferenceServiceIdLabel: "5",
					constants.ModelRegistryNamespaceLabel:          userNamespace,
				},
				map[string]string{constants.ModelRegistryUrlAnnotation: "http://" + attackerURLHost + "/steal"},
			),
		)
		Expect(err).To(HaveOccurred())

		Expect(transport.recordedHosts()).NotTo(BeEmpty())
		Expect(transport.recordedHosts()).NotTo(ContainElement(attackerURLHost))
		Expect(transport.recordedHosts()).NotTo(ContainElement(attackerSvcHost))
		Expect(transport.recordedHosts()).To(HaveEach(legitHost))
	})

	It("ignores registry location overrides when an InferenceService is deleted", func() {
		cl, err := reconcileWithClient(
			newMRDSC(),
			newMRService(registriesNamespace, legitHost),
			newMRService(userNamespace, attackerSvcHost),
			newDeletingISVC(),
		)
		Expect(err).NotTo(HaveOccurred()) // registry errors are best-effort during deletion

		Expect(transport.recordedHosts()).NotTo(BeEmpty())
		Expect(transport.recordedHosts()).NotTo(ContainElement(attackerURLHost))
		Expect(transport.recordedHosts()).NotTo(ContainElement(attackerSvcHost))
		Expect(transport.recordedHosts()).To(HaveEach(legitHost))
		expectISVCDeleted(cl)
	})

	It("removes the finalizer without contacting user-controlled endpoints when no registry is resolvable", func() {
		cl, err := reconcileWithClient(
			newMRDSC(),
			newMRService(userNamespace, attackerSvcHost),
			newDeletingISVC(),
		)
		Expect(err).NotTo(HaveOccurred())

		Expect(transport.recordedHosts()).To(BeEmpty())
		expectISVCDeleted(cl)
	})
})

var _ = Describe("Model Registry HTTP client", func() {
	It("does not modify http.DefaultClient when TLS verification is skipped", func() {
		before := http.DefaultClient.Transport

		c := newModelRegistryHTTPClient(true)

		if before == nil {
			Expect(http.DefaultClient.Transport).To(BeNil(), "http.DefaultClient.Transport must not be modified")
		} else {
			Expect(http.DefaultClient.Transport).To(BeIdenticalTo(before), "http.DefaultClient.Transport must not be modified")
		}
		Expect(c).NotTo(BeIdenticalTo(http.DefaultClient))
		tr, ok := c.Transport.(*http.Transport)
		Expect(ok).To(BeTrue())
		Expect(tr.TLSClientConfig).NotTo(BeNil())
		Expect(tr.TLSClientConfig.InsecureSkipVerify).To(BeTrue())
	})

	It("keeps TLS verification enabled by default", func() {
		tr, ok := newModelRegistryHTTPClient(false).Transport.(*http.Transport)
		Expect(ok).To(BeTrue())
		if tr.TLSClientConfig != nil {
			Expect(tr.TLSClientConfig.InsecureSkipVerify).To(BeFalse())
		}
	})

	It("does not follow redirects", func() {
		var redirectTargetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			redirectTargetHits.Add(1)
		}))
		defer target.Close()

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
		}))
		defer origin.Close()

		resp, err := newModelRegistryHTTPClient(false).Get(origin.URL)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()

		Expect(resp.StatusCode).To(Equal(http.StatusFound))
		Expect(redirectTargetHits.Load()).To(BeZero())
	})
})
