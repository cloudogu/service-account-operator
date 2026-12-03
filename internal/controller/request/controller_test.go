package request

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	serviceaccountv2 "github.com/cloudogu/k8s-serviceaccount-lib/v2/api/v2"
	"github.com/cloudogu/service-account-operator/internal/config"
	"github.com/cloudogu/service-account-operator/internal/controller/request/cron"
	producerclient "github.com/cloudogu/service-account-operator/internal/producer"
	sa "github.com/cloudogu/service-account-operator/internal/serviceaccount"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	errors2 "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

const (
	testNamespace = "ecosystem"
	testReqName   = "grafana"
	testPrName    = "prometheus"
	testConsumer  = "grafana"
)

var (
	testCtx        = context.Background()
	testSecretName = "grafana-prom-sa"
	testCron02am   = "0 2 * * *"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, serviceaccountv2.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func reconcileRequest(name, namespace string) ctrl.Request {
	return ctrl.Request{Namespace: namespace, Name: name}
}

func findCondition(conditions []metav1.Condition, condType string) *metav1.Condition {
	return apimeta.FindStatusCondition(conditions, condType)
}

func matchSARE(sare *serviceaccountv2.ServiceAccountRequest) any {
	return mock.MatchedBy(func(s *serviceaccountv2.ServiceAccountRequest) bool {
		return s != nil && s.Name == sare.Name
	})
}

type fakeEventRecorder struct {
	*events.FakeRecorder
}

func newFakeRecorder(t *testing.T, expectedEvents []string) events.EventRecorder {
	t.Helper()
	recorder := fakeEventRecorder{events.NewFakeRecorder(len(expectedEvents) + 1)}
	t.Cleanup(func() {
		recorder.drainAndAssertExpected(t, expectedEvents)
	})
	return recorder
}

func (f *fakeEventRecorder) drainAndAssertExpected(t *testing.T, expectedEvents []string) {
	t.Helper()
	for _, expected := range expectedEvents {
		select {
		case actual := <-f.Events:
			assert.Equal(t, expected, actual)
		default:
			assert.Fail(t, "less than the expected number of events were recorded")
			return
		}
	}

	var recordedEvents []string
	defer func() {
		if len(recordedEvents) > 0 {
			assert.Failf(t, "more than the expected number of events were recorded", "Events: %s", recordedEvents)
		}
	}()
	for {
		select {
		case actual := <-f.Events:
			recordedEvents = append(recordedEvents, actual)
		default:
			return
		}
	}
}

func matchSAPR(sapr *serviceaccountv2.ServiceAccountProducer) any {
	return mock.MatchedBy(func(p *serviceaccountv2.ServiceAccountProducer) bool {
		return p != nil && p.Name == sapr.Name
	})
}

var testOperatorConfig = &config.OperatorConfig{}

func TestController_Reconcile(t *testing.T) {
	t.Run("should ignore not found SARE", func(t *testing.T) {
		scheme := newTestScheme(t)
		rtClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()

		result, err := controller.Reconcile(testCtx, reconcileRequest("missing", "ecosystem"))

		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)
	})

	t.Run("should fail on error when getting SARE", func(t *testing.T) {
		scheme := newTestScheme(t)
		rtClient := fake.NewClientBuilder().WithScheme(scheme).
			WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				return assert.AnError
			}}).Build()
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()

		result, err := controller.Reconcile(testCtx, reconcileRequest("get-error", "ecosystem"))

		assert.ErrorIs(t, err, assert.AnError)
		assert.ErrorContains(t, err, "failed to get service account request \"get-error\"")
		assert.Equal(t, ctrl.Result{}, result)
	})

	t.Run("should add finalizer when missing and continue reconciling in the same pass", func(t *testing.T) {
		scheme := newTestScheme(t)
		rtClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(createTestSare()).Build()
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()

		// The required producer is missing, so reconcile proceeds past the finalizer step and errors out.
		// This proves the finalizer addition no longer short-circuits the pass.
		_, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))
		require.Error(t, err)

		var updated serviceaccountv2.ServiceAccountRequest
		require.NoError(t, rtClient.Get(testCtx, types.NamespacedName{Name: "grafana-to-prometheus", Namespace: "ecosystem"}, &updated))
		assert.Equal(t, []string{finalizer}, updated.Finalizers)
	})

	t.Run("should remove finalizer when SARE is being deleted", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		sare.DeletionTimestamp = new(metav1.NewTime(time.Now()))
		rtClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sare).Build()
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()

		result, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)

		// The fake client removes the object once the last finalizer is gone and deletionTimestamp is set.
		var updated serviceaccountv2.ServiceAccountRequest
		err = rtClient.Get(testCtx, types.NamespacedName{Name: "grafana-to-prometheus", Namespace: "ecosystem"}, &updated)
		if err == nil {
			assert.Empty(t, updated.Finalizers)
		}
	})

	t.Run("should return wrapped error when secretManager.Exists fails", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		rtClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sare).Build()
		secretMgrMock := newMockSecretManager(t)
		secretMgrMock.EXPECT().Exists(testCtx, matchSARE(createTestSare())).Return(false, testSecretName, errors.New("storage error"))
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.secretManager = secretMgrMock

		_, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to check if service account secret exists for")
		assert.Contains(t, err.Error(), "grafana-to-prometheus")
	})

	t.Run("should return ErrSecretConflict and set ServiceAccountReady=False when secret exists but is not owned by this SARE", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()
		secretMgrMock := newMockSecretManager(t)
		conflictErr := fmt.Errorf("%w: secret %q in namespace %q", sa.ErrSecretConflict, "grafana-to-prometheus", "ecosystem")
		secretMgrMock.EXPECT().Exists(testCtx, matchSARE(createTestSare())).Return(false, testSecretName, conflictErr)
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.secretManager = secretMgrMock

		_, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.ErrorIs(t, err, sa.ErrSecretConflict)
		var updated serviceaccountv2.ServiceAccountRequest
		require.NoError(t, rtClient.Get(testCtx, types.NamespacedName{Name: "grafana-to-prometheus", Namespace: "ecosystem"}, &updated))
		cond := findCondition(updated.Status.Conditions, serviceaccountv2.ConditionTypeServiceAccountReady)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.Equal(t, serviceaccountv2.ConditionReasonServiceAccountReadyFailed, cond.Reason)
		assert.Contains(t, cond.Message, "not owned by this service account request")
	})

	t.Run("should return empty result and set ServiceAccountReady=False with ProducerNotFound reason for optional SARE when producer is not found", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		sare.Spec.Optional = true
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()

		result, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)

		var updated serviceaccountv2.ServiceAccountRequest
		require.NoError(t, rtClient.Get(testCtx, types.NamespacedName{Name: "grafana-to-prometheus", Namespace: "ecosystem"}, &updated))
		cond := findCondition(updated.Status.Conditions, serviceaccountv2.ConditionTypeServiceAccountReady)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.Equal(t, serviceaccountv2.ConditionReasonServiceAccountReadyProducerNotFound, cond.Reason)
	})

	t.Run("should return error for required SARE when producer is not found", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		rtClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sare).Build()
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()

		_, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.Error(t, err)
	})

	t.Run("should return error and set ServiceAccountReady=False when factory fails to build client", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare, createTestSapr()).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()

		factoryMock := newMockProducerClientFactory(t)
		factoryMock.EXPECT().NewForProducer(testCtx, "ecosystem", matchSAPR(createTestSapr())).
			Return(nil, errors.New("auth secret not found"))
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.producerClientFactory = factoryMock

		_, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.Error(t, err)
		var updated serviceaccountv2.ServiceAccountRequest
		require.NoError(t, rtClient.Get(testCtx, types.NamespacedName{Name: "grafana-to-prometheus", Namespace: "ecosystem"}, &updated))
		cond := findCondition(updated.Status.Conditions, serviceaccountv2.ConditionTypeServiceAccountReady)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.Equal(t, serviceaccountv2.ConditionReasonServiceAccountReadyFailed, cond.Reason)
	})

	t.Run("should return error and set ServiceAccountReady=False when HTTP client fails", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare, createTestSapr()).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()

		httpClientMock := newMockServiceAccountClient(t)
		httpClientMock.EXPECT().CreateOrUpdate(testCtx, "grafana", producerclient.Params(nil), producerclient.BehaviorParams{RotateServiceAccountNow: true}).Return(nil, errors.New("connection refused"))
		factoryMock := newMockProducerClientFactory(t)
		factoryMock.EXPECT().NewForProducer(testCtx, "ecosystem", matchSAPR(createTestSapr())).Return(httpClientMock, nil)
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.producerClientFactory = factoryMock

		_, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.Error(t, err)
		var updated serviceaccountv2.ServiceAccountRequest
		require.NoError(t, rtClient.Get(testCtx, types.NamespacedName{Name: "grafana-to-prometheus", Namespace: "ecosystem"}, &updated))
		cond := findCondition(updated.Status.Conditions, serviceaccountv2.ConditionTypeServiceAccountReady)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
	})

	t.Run("should return error when adding finalizer fails", func(t *testing.T) {
		scheme := newTestScheme(t)
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(createTestSare()).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					return errors.New("etcd unavailable")
				},
			}).
			Build()
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()

		_, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to add finalizer")
	})

	t.Run("should return error when getProducer fails with a non-not-found error", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*serviceaccountv2.ServiceAccountProducer); ok {
						return errors.New("error while getting producer")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).
			Build()
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()

		_, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to get producer")
	})

	t.Run("should return error and set ServiceAccountReady=False when secret storage fails", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare, createTestSapr()).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()
		httpClientMock := newMockServiceAccountClient(t)
		httpClientMock.EXPECT().CreateOrUpdate(testCtx, "grafana", producerclient.Params(nil), producerclient.BehaviorParams{RotateServiceAccountNow: true}).
			Return(map[string]string{"key": "val"}, nil)
		factoryMock := newMockProducerClientFactory(t)
		factoryMock.EXPECT().NewForProducer(testCtx, "ecosystem", matchSAPR(createTestSapr())).Return(httpClientMock, nil)
		secretMgrMock := newMockSecretManager(t)
		secretMgrMock.EXPECT().Exists(testCtx, matchSARE(createTestSare())).Return(false, testSecretName, nil)
		secretMgrMock.EXPECT().CreateOrUpdate(testCtx, matchSARE(createTestSare()), map[string]string{"key": "val"}).
			Return("", errors.New("disk full"))
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.producerClientFactory = factoryMock
		controller.secretManager = secretMgrMock

		_, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to store credentials")
		var updated serviceaccountv2.ServiceAccountRequest
		require.NoError(t, rtClient.Get(testCtx, types.NamespacedName{Name: "grafana-to-prometheus", Namespace: "ecosystem"}, &updated))
		cond := findCondition(updated.Status.Conditions, serviceaccountv2.ConditionTypeServiceAccountReady)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
	})

	t.Run("should return original error when fail() cannot update the status condition", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare, createTestSapr()).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					return errors.New("status patch failed")
				},
			}).
			Build()
		factoryMock := newMockProducerClientFactory(t)
		factoryMock.EXPECT().NewForProducer(testCtx, "ecosystem", matchSAPR(createTestSapr())).
			Return(nil, errors.New("auth secret not found"))
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.producerClientFactory = factoryMock

		_, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "auth secret not found")
	})

	t.Run("should return error when serviceAccountReady status update fails after successful create", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare, createTestSapr()).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					return errors.New("status patch failed")
				},
			}).
			Build()
		httpClientMock := newMockServiceAccountClient(t)
		httpClientMock.EXPECT().CreateOrUpdate(testCtx, "grafana", producerclient.Params(nil), producerclient.BehaviorParams{RotateServiceAccountNow: true}).
			Return(map[string]string{"key": "val"}, nil)
		factoryMock := newMockProducerClientFactory(t)
		factoryMock.EXPECT().NewForProducer(testCtx, "ecosystem", matchSAPR(createTestSapr())).Return(httpClientMock, nil)
		secretMgrMock := newMockSecretManager(t)
		secretMgrMock.EXPECT().Exists(testCtx, matchSARE(createTestSare())).Return(false, testSecretName, nil)
		secretMgrMock.EXPECT().CreateOrUpdate(testCtx, matchSARE(createTestSare()), map[string]string{"key": "val"}).Return("grafana-to-prometheus", nil)
		recorder := newFakeRecorder(t, []string{"Normal ServiceAccountRequest Created service account \"grafana\""})
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.producerClientFactory = factoryMock
		controller.secretManager = secretMgrMock

		_, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to update status after successful create")
	})

	t.Run("should return nil when SARE is being deleted but does not carry the correct finalizer", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.DeletionTimestamp = new(metav1.NewTime(time.Now()))
		sare.Finalizers = []string{"some-other-controller/finalizer"} // fake client requires at least one finalizer when DeletionTimestamp is set
		rtClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sare).Build()
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()

		result, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)
	})

	t.Run("should return error when removing finalizer fails", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		sare.DeletionTimestamp = new(metav1.NewTime(time.Now()))
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					return errors.New("update denied")
				},
			}).
			Build()
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()

		_, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to remove finalizer")
	})

	t.Run("should forward spec.params to the producer Create call", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		sare.Spec.Params = map[string]string{"readOnly": "true", "scrapeInterval": "30s"}
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare, createTestSapr()).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()

		httpClientMock := newMockServiceAccountClient(t)
		httpClientMock.EXPECT().
			CreateOrUpdate(testCtx, "grafana", producerclient.Params{"readOnly": "true", "scrapeInterval": "30s"}, producerclient.BehaviorParams{RotateServiceAccountNow: true}).
			Return(map[string]string{"apiKey": "abc"}, nil)
		factoryMock := newMockProducerClientFactory(t)
		factoryMock.EXPECT().NewForProducer(testCtx, "ecosystem", matchSAPR(createTestSapr())).Return(httpClientMock, nil)
		secretMgrMock := newMockSecretManager(t)
		secretMgrMock.EXPECT().Exists(testCtx, matchSARE(createTestSare())).Return(false, testSecretName, nil)
		secretMgrMock.EXPECT().CreateOrUpdate(testCtx, matchSARE(createTestSare()), map[string]string{"apiKey": "abc"}).Return("grafana-to-prometheus", nil)
		recorder := newFakeRecorder(t, []string{"Normal ServiceAccountRequest Created service account \"grafana\""})
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.producerClientFactory = factoryMock
		controller.secretManager = secretMgrMock

		_, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.NoError(t, err)
	})

	t.Run("should create secret and update status with Ready conditions on success", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare, createTestSapr()).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()

		httpClientMock := newMockServiceAccountClient(t)
		httpClientMock.EXPECT().CreateOrUpdate(testCtx, "grafana", producerclient.Params(nil), producerclient.BehaviorParams{RotateServiceAccountNow: true}).Return(map[string]string{"username": "grafana-user", "password": "pass"}, nil)
		factoryMock := newMockProducerClientFactory(t)
		factoryMock.EXPECT().NewForProducer(testCtx, "ecosystem", matchSAPR(createTestSapr())).Return(httpClientMock, nil)

		secretMgrMock := newMockSecretManager(t)
		secretMgrMock.EXPECT().Exists(testCtx, matchSARE(createTestSare())).Return(false, testSecretName, nil)
		secretMgrMock.EXPECT().CreateOrUpdate(testCtx, matchSARE(createTestSare()), map[string]string{"username": "grafana-user", "password": "pass"}).Return("grafana-to-prometheus", nil)

		recorder := newFakeRecorder(t, []string{"Normal ServiceAccountRequest Created service account \"grafana\""})
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.producerClientFactory = factoryMock
		controller.secretManager = secretMgrMock

		result, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)

		var updated serviceaccountv2.ServiceAccountRequest
		require.NoError(t, rtClient.Get(testCtx, types.NamespacedName{Name: "grafana-to-prometheus", Namespace: "ecosystem"}, &updated))
		require.NotNil(t, updated.Status.SecretRef)
		assert.Equal(t, "grafana-to-prometheus", updated.Status.SecretRef.Name)

		saCond := findCondition(updated.Status.Conditions, serviceaccountv2.ConditionTypeServiceAccountReady)
		require.NotNil(t, saCond)
		assert.Equal(t, metav1.ConditionTrue, saCond.Status)
		assert.Equal(t, serviceaccountv2.ConditionReasonServiceAccountReadyCreated, saCond.Reason)
		assert.NotEmpty(t, updated.Status.LastRotation)
	})
	t.Run("should successfully set rotation watcher if rotation is enabled", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		sare.Spec.Rotation.Enabled = true
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare, createTestSapr()).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()

		httpClientMock := newMockServiceAccountClient(t)
		httpClientMock.EXPECT().CreateOrUpdate(testCtx, "grafana", producerclient.Params(nil), producerclient.BehaviorParams{RotateServiceAccountNow: true}).Return(map[string]string{"username": "grafana-user", "password": "pass"}, nil)
		factoryMock := newMockProducerClientFactory(t)
		factoryMock.EXPECT().NewForProducer(testCtx, "ecosystem", matchSAPR(createTestSapr())).Return(httpClientMock, nil)

		secretMgrMock := newMockSecretManager(t)
		secretMgrMock.EXPECT().Exists(testCtx, matchSARE(createTestSare())).Return(false, testSecretName, nil)
		secretMgrMock.EXPECT().CreateOrUpdate(testCtx, matchSARE(createTestSare()), map[string]string{"username": "grafana-user", "password": "pass"}).Return("grafana-to-prometheus", nil)

		runCalledCh := make(chan struct{})
		taskMock := newMockTaskRunner(t)
		taskMock.EXPECT().Run().Run(func() {
			close(runCalledCh)
		}).Return()
		taskMock.EXPECT().Stop().Return()
		cronFactoryMock := newMockTaskRunnerFactory(t)
		cronFactoryMock.EXPECT().New(testCtx, testCron02am, mock.Anything).Return(taskMock, nil)

		recorder := newFakeRecorder(t, []string{"Normal ServiceAccountRequest Created service account \"grafana\""})
		controller, cleanupAndStop := New(rtClient, scheme, testOperatorConfig, recorder)
		controller.producerClientFactory = factoryMock
		controller.secretManager = secretMgrMock
		controller.cronTaskFactory = cronFactoryMock

		result, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))
		cleanupAndStop()

		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)

		var updated serviceaccountv2.ServiceAccountRequest
		require.NoError(t, rtClient.Get(testCtx, types.NamespacedName{Name: "grafana-to-prometheus", Namespace: "ecosystem"}, &updated))
		require.NotNil(t, updated.Status.SecretRef)
		assert.Equal(t, "grafana-to-prometheus", updated.Status.SecretRef.Name)

		saCond := findCondition(updated.Status.Conditions, serviceaccountv2.ConditionTypeServiceAccountReady)
		require.NotNil(t, saCond)
		assert.Equal(t, metav1.ConditionTrue, saCond.Status)
		assert.Equal(t, serviceaccountv2.ConditionReasonServiceAccountReadyCreated, saCond.Reason)
		assertChannelReturnsWithTimeout(t, runCalledCh)
	})
	t.Run("should error on setting rotation watcher if cron syntax is invalid", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		sare.Spec.Rotation.Enabled = true
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare, createTestSapr()).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()

		factoryMock := newMockProducerClientFactory(t)

		secretMgrMock := newMockSecretManager(t)
		secretMgrMock.EXPECT().Exists(testCtx, matchSARE(createTestSare())).Return(false, testSecretName, nil)

		cronFactoryMock := newMockTaskRunnerFactory(t)
		cronFactoryMock.EXPECT().New(testCtx, "0 2 * * *", mock.Anything).Return(nil, assert.AnError)

		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.producerClientFactory = factoryMock
		controller.secretManager = secretMgrMock
		controller.cronTaskFactory = cronFactoryMock

		_, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		assert.ErrorIs(t, err, assert.AnError)
		assert.ErrorContains(t, err, "failed to replace service account rotation expression")
		assert.ErrorContains(t, err, "failed to set cron watcher for SARE \"grafana-to-prometheus-ecosystem\"")
	})

	t.Run("should store credentials from the migration secret without calling the producer", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestMigratingSare()
		sare.Finalizers = []string{finalizer}
		sapr := createTestNexusSapr()
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare, sapr).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()

		migratedCredentials := map[string]string{"username": "baseline-user", "password": "migrated-pass"}
		migrationSourceMock := newMockMigrationSource(t)
		migrationSourceMock.EXPECT().Credentials(testCtx, matchSARE(sare), matchSAPR(createTestNexusSapr())).Return(migratedCredentials, nil)

		secretMgrMock := newMockSecretManager(t)
		secretMgrMock.EXPECT().Exists(testCtx, matchSARE(sare)).Return(false, sare.Name, nil)
		secretMgrMock.EXPECT().CreateOrUpdate(testCtx, matchSARE(sare), migratedCredentials).Return("baseline-to-nexus", nil)

		recorder := newMockEventRecorder(t)
		recorder.EXPECT().Eventf(matchSAPR(sapr), matchSARE(sare), corev1.EventTypeNormal, "ServiceAccountRequest", "ServiceAccountMigrated", "Migrated service account %q from secret %q", "baseline", "baseline-migration").Return()
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.producerClientFactory = newMockProducerClientFactory(t)
		controller.secretManager = secretMgrMock
		controller.migrationSource = migrationSourceMock

		result, err := controller.Reconcile(testCtx, reconcileRequest("baseline-to-nexus", "ecosystem"))

		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)

		var updated serviceaccountv2.ServiceAccountRequest
		require.NoError(t, rtClient.Get(testCtx, types.NamespacedName{Name: "baseline-to-nexus", Namespace: "ecosystem"}, &updated))
		require.NotNil(t, updated.Status.SecretRef)
		assert.Equal(t, "baseline-to-nexus", updated.Status.SecretRef.Name)
		saCond := findCondition(updated.Status.Conditions, serviceaccountv2.ConditionTypeServiceAccountReady)
		require.NotNil(t, saCond)
		assert.Equal(t, metav1.ConditionTrue, saCond.Status)
		assert.Equal(t, "ServiceAccountMigrated", saCond.Reason)
		assert.Empty(t, updated.Status.LastRotation)
	})

	t.Run("should request credentials from the producer when there is nothing to migrate", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestMigratingSare()
		sare.Finalizers = []string{finalizer}
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare, createTestNexusSapr()).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()

		migrationSourceMock := newMockMigrationSource(t)
		migrationSourceMock.EXPECT().Credentials(testCtx, matchSARE(sare), matchSAPR(createTestNexusSapr())).Return(nil, nil)

		httpClientMock := newMockServiceAccountClient(t)
		httpClientMock.EXPECT().CreateOrUpdate(testCtx, "baseline", producerclient.Params(nil), producerclient.BehaviorParams{RotateServiceAccountNow: true}).Return(map[string]string{"username": "baseline-user", "password": "pass"}, nil)
		factoryMock := newMockProducerClientFactory(t)
		factoryMock.EXPECT().NewForProducer(testCtx, "ecosystem", matchSAPR(createTestNexusSapr())).Return(httpClientMock, nil)

		secretMgrMock := newMockSecretManager(t)
		secretMgrMock.EXPECT().Exists(testCtx, matchSARE(sare)).Return(false, sare.Name, nil)
		secretMgrMock.EXPECT().CreateOrUpdate(testCtx, matchSARE(sare), map[string]string{"username": "baseline-user", "password": "pass"}).Return("baseline-to-nexus", nil)

		recorder := newFakeRecorder(t, []string{"Normal ServiceAccountRequest Created service account \"baseline\""})
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.producerClientFactory = factoryMock
		controller.secretManager = secretMgrMock
		controller.migrationSource = migrationSourceMock

		_, err := controller.Reconcile(testCtx, reconcileRequest("baseline-to-nexus", "ecosystem"))

		require.NoError(t, err)
	})

	t.Run("should not call the migration source when the secret already exists", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestMigratingSare()
		sare.Finalizers = []string{finalizer}
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare, createTestNexusSapr()).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()

		httpClientMock := newMockServiceAccountClient(t)
		httpClientMock.EXPECT().CreateOrUpdate(testCtx, "baseline", producerclient.Params(nil), producerclient.BehaviorParams{}).Return(nil, nil)
		factoryMock := newMockProducerClientFactory(t)
		factoryMock.EXPECT().NewForProducer(testCtx, "ecosystem", matchSAPR(createTestNexusSapr())).Return(httpClientMock, nil)

		secretMgrMock := newMockSecretManager(t)
		secretMgrMock.EXPECT().Exists(testCtx, matchSARE(sare)).Return(true, sare.Name, nil)

		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.producerClientFactory = factoryMock
		controller.secretManager = secretMgrMock
		controller.migrationSource = newMockMigrationSource(t)

		_, err := controller.Reconcile(testCtx, reconcileRequest("baseline-to-nexus", "ecosystem"))

		require.NoError(t, err)
	})

	t.Run("should not call the migration source when the producer is not found", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestMigratingSare()
		sare.Finalizers = []string{finalizer}
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()

		secretMgrMock := newMockSecretManager(t)
		secretMgrMock.EXPECT().Exists(testCtx, matchSARE(sare)).Return(false, sare.Name, nil)
		secretMgrMock.EXPECT().Delete(testCtx, matchSARE(sare)).Return(nil)

		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.secretManager = secretMgrMock
		controller.migrationSource = newMockMigrationSource(t)

		_, err := controller.Reconcile(testCtx, reconcileRequest("baseline-to-nexus", "ecosystem"))

		require.Error(t, err)
		assert.ErrorContains(t, err, "required producer \"nexus\" not found")
	})

	t.Run("should return error and set ServiceAccountReady=False when reading the migration secret fails", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestMigratingSare()
		sare.Finalizers = []string{finalizer}
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare, createTestNexusSapr()).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()

		migrationSourceMock := newMockMigrationSource(t)
		migrationSourceMock.EXPECT().Credentials(testCtx, matchSARE(sare), matchSAPR(createTestNexusSapr())).Return(nil, assert.AnError)

		secretMgrMock := newMockSecretManager(t)
		secretMgrMock.EXPECT().Exists(testCtx, matchSARE(sare)).Return(false, sare.Name, nil)

		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.producerClientFactory = newMockProducerClientFactory(t)
		controller.secretManager = secretMgrMock
		controller.migrationSource = migrationSourceMock

		_, err := controller.Reconcile(testCtx, reconcileRequest("baseline-to-nexus", "ecosystem"))

		require.ErrorIs(t, err, assert.AnError)

		var updated serviceaccountv2.ServiceAccountRequest
		require.NoError(t, rtClient.Get(testCtx, types.NamespacedName{Name: "baseline-to-nexus", Namespace: "ecosystem"}, &updated))
		saCond := findCondition(updated.Status.Conditions, serviceaccountv2.ConditionTypeServiceAccountReady)
		require.NotNil(t, saCond)
		assert.Equal(t, metav1.ConditionFalse, saCond.Status)
		assert.Equal(t, serviceaccountv2.ConditionReasonServiceAccountReadyFailed, saCond.Reason)
	})

	t.Run("should fail with reason MigrationFailed and neither store a secret nor call the producer when the migration secret is incomplete", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestMigratingSare()
		sare.Finalizers = []string{finalizer}
		sapr := createTestNexusSapr()
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare, sapr).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()

		incompleteErr := fmt.Errorf("%w: secret %q lacks keys nexus_repository", sa.ErrIncompleteMigrationSecret, "baseline-migration")
		migrationSourceMock := newMockMigrationSource(t)
		migrationSourceMock.EXPECT().Credentials(testCtx, matchSARE(sare), matchSAPR(sapr)).Return(nil, incompleteErr)

		secretMgrMock := newMockSecretManager(t)
		secretMgrMock.EXPECT().Exists(testCtx, matchSARE(sare)).Return(false, sare.Name, nil)

		recorder := newMockEventRecorder(t)
		recorder.EXPECT().Eventf(matchSAPR(sapr), matchSARE(sare), corev1.EventTypeWarning, "ServiceAccountRequest", "MigrationFailed", "Failed to migrate service account %q: %s", "baseline", "migration secret is incomplete: secret \"baseline-migration\" lacks keys nexus_repository").Return()
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.producerClientFactory = newMockProducerClientFactory(t)
		controller.secretManager = secretMgrMock
		controller.migrationSource = migrationSourceMock

		_, err := controller.Reconcile(testCtx, reconcileRequest("baseline-to-nexus", "ecosystem"))

		require.ErrorIs(t, err, sa.ErrIncompleteMigrationSecret)

		var updated serviceaccountv2.ServiceAccountRequest
		require.NoError(t, rtClient.Get(testCtx, types.NamespacedName{Name: "baseline-to-nexus", Namespace: "ecosystem"}, &updated))
		saCond := findCondition(updated.Status.Conditions, serviceaccountv2.ConditionTypeServiceAccountReady)
		require.NotNil(t, saCond)
		assert.Equal(t, metav1.ConditionFalse, saCond.Status)
		assert.Equal(t, "MigrationFailed", saCond.Reason)
		assert.Contains(t, saCond.Message, "\"baseline-migration\" lacks keys nexus_repository")
	})

	t.Run("should not update secret if the credentials did not change", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Finalizers = []string{finalizer}
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(sare, createTestSapr()).
			WithStatusSubresource(&serviceaccountv2.ServiceAccountRequest{}).
			Build()

		httpClientMock := newMockServiceAccountClient(t)
		httpClientMock.EXPECT().CreateOrUpdate(testCtx, "grafana", producerclient.Params(nil), producerclient.BehaviorParams{RotateServiceAccountNow: true}).Return(nil, nil)
		factoryMock := newMockProducerClientFactory(t)
		factoryMock.EXPECT().NewForProducer(testCtx, "ecosystem", matchSAPR(createTestSapr())).Return(httpClientMock, nil)

		secretMgrMock := newMockSecretManager(t)
		secretMgrMock.EXPECT().Exists(testCtx, matchSARE(createTestSare())).Return(false, sare.Name, nil)

		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()
		controller.producerClientFactory = factoryMock
		controller.secretManager = secretMgrMock
		controller.cronTaskFactory = newMockTaskRunnerFactory(t)

		result, err := controller.Reconcile(testCtx, reconcileRequest("grafana-to-prometheus", "ecosystem"))

		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)

		var updated serviceaccountv2.ServiceAccountRequest
		require.NoError(t, rtClient.Get(testCtx, types.NamespacedName{Name: "grafana-to-prometheus", Namespace: "ecosystem"}, &updated))
		require.NotNil(t, updated.Status.SecretRef)
		assert.Equal(t, "grafana-to-prometheus", updated.Status.SecretRef.Name)

		saCond := findCondition(updated.Status.Conditions, serviceaccountv2.ConditionTypeServiceAccountReady)
		require.NotNil(t, saCond)
		assert.Equal(t, metav1.ConditionTrue, saCond.Status)
		assert.Equal(t, serviceaccountv2.ConditionReasonServiceAccountReadyCreated, saCond.Reason)
	})
}

func TestController_deleteSaRotationWatcher(t *testing.T) {
	t.Run("should delete nothing if the watcher does not contain consumer", func(t *testing.T) {
		// given
		sare := createTestSare()
		consumerName := namespacedName(sare)

		sut := Controller{rotateCronWatcher: make(map[string]cron.TaskRunner)}

		// when
		sare.Spec.Rotation.Enabled = true
		require.Nil(t, sut.rotateCronWatcher[consumerName])

		sut.deleteSaRotationWatcher(sare)

		// then
		require.Nil(t, sut.rotateCronWatcher[consumerName])
	})

	t.Run("should remove consumer from watcher map", func(t *testing.T) {
		// given
		taskRunnerMock := newMockTaskRunner(t)
		taskRunnerMock.EXPECT().Stop()
		sare := createTestSare()
		sare.Spec.Rotation.Enabled = true
		consumerName := namespacedName(sare)

		sut := Controller{rotateCronWatcher: make(map[string]cron.TaskRunner)}
		sut.rotateCronWatcher[consumerName] = taskRunnerMock

		// when
		require.Equal(t, taskRunnerMock, sut.rotateCronWatcher[consumerName])
		sut.deleteSaRotationWatcher(sare)

		// then
		require.Nil(t, sut.rotateCronWatcher[consumerName])
	})
}
func TestController_setSaRotationWatcher(t *testing.T) {
	t.Run("should add consumer to watcher on new creation", func(t *testing.T) {
		// given
		runCalledCh := make(chan struct{})
		taskRunnerMock := newMockTaskRunner(t)
		taskRunnerMock.EXPECT().Run().Run(func() {
			close(runCalledCh)
		})
		taskRunnerFactoryMock := newMockTaskRunnerFactory(t)
		taskRunnerFactoryMock.EXPECT().New(testCtx, testCron02am, mock.Anything).Return(taskRunnerMock, nil)

		sare := createTestSare()
		consumerName := namespacedName(sare)

		sut := Controller{cronTaskFactory: taskRunnerFactoryMock, rotateCronWatcher: make(map[string]cron.TaskRunner)}

		// when
		sare.Spec.Rotation.Enabled = true
		require.Nil(t, sut.rotateCronWatcher[consumerName])

		err := sut.setSaRotationWatcher(testCtx, sare)

		// then
		require.NoError(t, err)
		require.NotNil(t, sut.rotateCronWatcher[consumerName])
		assertChannelReturnsWithTimeout(t, runCalledCh)
	})

	t.Run("should replace consumer in watcher on update", func(t *testing.T) {
		// given
		runCalledCh := make(chan struct{})
		newTaskRunnerMock := newMockTaskRunner(t)
		newTaskRunnerMock.EXPECT().Run().Run(func() {
			close(runCalledCh)
		})
		oldTaskRunnerMock := newMockTaskRunner(t)
		oldTaskRunnerMock.EXPECT().Stop()
		taskRunnerFactoryMock := newMockTaskRunnerFactory(t)
		taskRunnerFactoryMock.EXPECT().New(testCtx, testCron02am, mock.Anything).Return(newTaskRunnerMock, nil)

		sare := createTestSare()
		consumerName := namespacedName(sare)

		sut := Controller{cronTaskFactory: taskRunnerFactoryMock, rotateCronWatcher: make(map[string]cron.TaskRunner)}

		// when
		sare.Spec.Rotation.Enabled = true
		sut.rotateCronWatcher[consumerName] = oldTaskRunnerMock
		require.NotNil(t, sut.rotateCronWatcher[consumerName])

		err := sut.setSaRotationWatcher(testCtx, sare)

		// then
		require.NoError(t, err)
		require.NotNil(t, sut.rotateCronWatcher[consumerName])
		assertChannelReturnsWithTimeout(t, runCalledCh)
	})
	t.Run("should fail on invalid cron syntax", func(t *testing.T) {
		// given
		taskRunnerFactoryMock := newMockTaskRunnerFactory(t)
		taskRunnerFactoryMock.EXPECT().New(testCtx, mock.Anything, mock.Anything).Return(nil, assert.AnError)

		sare := createTestSare()
		consumerName := namespacedName(sare)

		sut := Controller{cronTaskFactory: taskRunnerFactoryMock, rotateCronWatcher: make(map[string]cron.TaskRunner)}

		// when
		sare.Spec.Rotation.Enabled = true
		sare.Spec.Rotation.Rotation = "\u1234-----fail-me"
		require.Nil(t, sut.rotateCronWatcher[consumerName])

		err := sut.setSaRotationWatcher(testCtx, sare)

		// then
		require.Error(t, err)
		require.Nil(t, sut.rotateCronWatcher[consumerName])
		assert.ErrorContains(t, err, `failed to set cron watcher for SARE "grafana-to-prometheus-ecosystem"`)
	})
}

func assertChannelReturnsWithTimeout(t *testing.T, channelToTest <-chan struct{}) {
	t.Helper()

	timeout := time.After(1 * time.Second)
	select {
	case <-channelToTest:
	case <-timeout:
		assert.Fail(t, "task runner did not run")
	}
}

func TestController_EnqueueRequestsForProducer(t *testing.T) {
	t.Run("should enqueue SAREs that reference the given producer", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare1 := createTestSare()
		sare1.Spec.Optional = true
		sare2 := createTestSare()
		sare2.Name = "loki-to-prometheus"
		sare2.Spec.Optional = true
		sare3 := createTestSare()
		sare3.Name = "grafana-to-alertmanager"
		sare3.Spec.Producer = "alertmanager"
		rtClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sare1, sare2, sare3).Build()
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()

		requests := controller.enqueueRequestsForProducer(testCtx, createTestSapr())

		require.Len(t, requests, 2)
		names := []string{requests[0].Name, requests[1].Name}
		assert.Contains(t, names, "grafana-to-prometheus")
		assert.Contains(t, names, "loki-to-prometheus")
	})

	t.Run("should return empty list when no SAREs reference the producer", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Name = "grafana-to-alertmanager"
		sare.Spec.Producer = "alertmanager"
		rtClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sare).Build()
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()

		requests := controller.enqueueRequestsForProducer(testCtx, createTestSapr())

		assert.Empty(t, requests)
	})

	t.Run("should return empty list when client.List fails", func(t *testing.T) {
		scheme := newTestScheme(t)
		rtClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					return errors.New("etcd unavailable")
				},
			}).
			Build()
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()

		requests := controller.enqueueRequestsForProducer(testCtx, createTestSapr())

		assert.Empty(t, requests)
	})

	t.Run("should not enqueue SAREs from a different namespace", func(t *testing.T) {
		scheme := newTestScheme(t)
		sare := createTestSare()
		sare.Namespace = "other-namespace"
		sare.Spec.Optional = true
		rtClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sare).Build()
		recorder := newFakeRecorder(t, nil)
		controller, cleanup := New(rtClient, scheme, testOperatorConfig, recorder)
		defer cleanup()

		requests := controller.enqueueRequestsForProducer(testCtx, createTestSapr())

		assert.Empty(t, requests)
	})
}

func TestController_reconcileDelete(t *testing.T) {
	type fields struct {
		client                func(t *testing.T) (client.Client, *serviceaccountv2.ServiceAccountProducer)
		producerClientFactory func(t *testing.T, sapr *serviceaccountv2.ServiceAccountProducer) producerClientFactory
		operatorConfig        *config.OperatorConfig
		eventRecorder         func(t *testing.T) events.EventRecorder
		secretManager         func(t *testing.T) secretManager
	}
	type args struct {
		sare *serviceaccountv2.ServiceAccountRequest
	}

	testSare := &serviceaccountv2.ServiceAccountRequest{Namespace: testNamespace, Name: testReqName, DeletionTimestamp: new(metav1.NewTime(time.Now())), Finalizers: []string{"k8s.cloudogu.com/service-account-request-finalizer"}, Spec: serviceaccountv2.ServiceAccountRequestSpec{Producer: testPrName, Consumer: testConsumer}}

	tests := []struct {
		name    string
		fields  fields
		args    args
		wantErr assert.ErrorAssertionFunc
	}{
		{
			name: "should skip if no finalizer is present",
			args: args{
				sare: &serviceaccountv2.ServiceAccountRequest{},
			},
			wantErr: assert.NoError,
		},
		{
			name: "should remove finalizer if timeout is reached",
			args: args{
				sare: testSare,
			},
			fields: fields{
				client: func(t *testing.T) (client.Client, *serviceaccountv2.ServiceAccountProducer) {
					sClient := newMockK8sClient(t)
					expectClientEmptyFinalizerSare(t, sClient, nil)
					return sClient, nil
				},
				operatorConfig: &config.OperatorConfig{DeletionTimeout: time.Nanosecond},
			},
			wantErr: assert.NoError,
		},
		{
			name: "should delete secret and remove finalizer if k8s.cloudogu.com/deletion-policy=keep-service-account annotation is present",
			args: args{
				sare: func() *serviceaccountv2.ServiceAccountRequest {
					sare := testSare.DeepCopy()
					sare.Annotations = map[string]string{
						serviceaccountv2.DeletionPolicyAnnotationKey: serviceaccountv2.DeletionPolicyKeepServiceAccountValue,
					}
					return sare
				}(),
			},
			fields: fields{
				client: func(t *testing.T) (client.Client, *serviceaccountv2.ServiceAccountProducer) {
					sClient := newMockK8sClient(t)
					expectClientEmptyFinalizerSare(t, sClient, nil)
					return sClient, nil
				},
				secretManager: func(t *testing.T) secretManager {
					m := newMockSecretManager(t)
					m.EXPECT().Delete(t.Context(), mock.Anything).Return(nil)
					return m
				},
			},
			wantErr: assert.NoError,
		},
		{
			name: "should return nil on successful deletion",
			args: args{
				sare: testSare,
			},
			fields: fields{
				client: func(t *testing.T) (client.Client, *serviceaccountv2.ServiceAccountProducer) {
					sClient := newMockK8sClient(t)

					testSapr := &serviceaccountv2.ServiceAccountProducer{Namespace: testNamespace, Name: testPrName}
					expectClientGetProducer(sClient, testSapr, nil)
					expectClientEmptyFinalizerSare(t, sClient, nil)
					expectClientPatchStatus(t, sClient, nil)

					return sClient, testSapr
				},
				producerClientFactory: func(t *testing.T, sapr *serviceaccountv2.ServiceAccountProducer) producerClientFactory {
					return mockProducerFactory(t, sapr, true, nil, nil, nil)
				},
				eventRecorder: func(t *testing.T) events.EventRecorder {
					return newFakeRecorder(t, []string{"Normal ServiceAccountRequest Deleted service account \"grafana\""})
				},
			},
			wantErr: assert.NoError,
		},
		{
			name: "should return nil if producer is not found",
			args: args{
				sare: testSare,
			},
			fields: fields{
				client: func(t *testing.T) (client.Client, *serviceaccountv2.ServiceAccountProducer) {
					sClient := newMockK8sClient(t)

					expectClientGetProducer(sClient, nil, errors2.NewNotFound(schema.GroupResource{}, "producer"))
					expectClientEmptyFinalizerSare(t, sClient, nil)

					return sClient, nil
				},
			},
			wantErr: assert.NoError,
		},
		{
			name: "should return nil if the request does not exists anymore while deleting the finalizer",
			args: args{
				sare: testSare,
			},
			fields: fields{
				client: func(t *testing.T) (client.Client, *serviceaccountv2.ServiceAccountProducer) {
					sClient := newMockK8sClient(t)

					expectClientGetProducer(sClient, nil, errors2.NewNotFound(schema.GroupResource{}, "producer"))
					expectClientEmptyFinalizerSare(t, sClient, errors2.NewNotFound(schema.GroupResource{Group: "", Resource: ""}, "sare"))

					return sClient, nil
				},
			},
			wantErr: assert.NoError,
		},
		{
			name: "should return error on error deleting the finalizer",
			args: args{
				sare: testSare,
			},
			fields: fields{
				client: func(t *testing.T) (client.Client, *serviceaccountv2.ServiceAccountProducer) {
					sClient := newMockK8sClient(t)

					expectClientGetProducer(sClient, nil, errors2.NewNotFound(schema.GroupResource{}, "producer"))
					expectClientEmptyFinalizerSare(t, sClient, assert.AnError)

					return sClient, nil
				},
			},
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorContains(t, err, "failed to remove finalizer from service account request \"grafana\":")
			},
		},
		{
			name: "should return error on error getting producer",
			args: args{
				sare: testSare,
			},
			fields: fields{
				client: func(t *testing.T) (client.Client, *serviceaccountv2.ServiceAccountProducer) {
					sClient := newMockK8sClient(t)
					expectClientGetProducer(sClient, nil, assert.AnError)
					expectClientErrorStatusSare(t, sClient)
					return sClient, nil
				},
			},
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorContains(t, err, "failed to get producer \"prometheus\":")
			},
		},
		{
			name: "should return error on error getting service account client",
			args: args{
				sare: testSare,
			},
			fields: fields{
				client: func(t *testing.T) (client.Client, *serviceaccountv2.ServiceAccountProducer) {
					sClient := newMockK8sClient(t)
					testSapr := &serviceaccountv2.ServiceAccountProducer{Namespace: testNamespace, Name: testPrName}
					expectClientGetProducer(sClient, testSapr, nil)
					expectClientErrorStatusSare(t, sClient)
					return sClient, testSapr
				},
				producerClientFactory: func(t *testing.T, sapr *serviceaccountv2.ServiceAccountProducer) producerClientFactory {
					return mockProducerFactory(t, sapr, false, nil, nil, assert.AnError)
				},
			},
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorContains(t, err, "failed to build service account client for producer \"prometheus\":")
			},
		},
		{
			name: "should return error on error checking if service account exists",
			args: args{
				sare: testSare,
			},
			fields: fields{
				client: func(t *testing.T) (client.Client, *serviceaccountv2.ServiceAccountProducer) {
					sClient := newMockK8sClient(t)
					testSapr := &serviceaccountv2.ServiceAccountProducer{Namespace: testNamespace, Name: testPrName}
					expectClientGetProducer(sClient, testSapr, nil)
					expectClientErrorStatusSare(t, sClient)
					return sClient, testSapr
				},
				producerClientFactory: func(t *testing.T, sapr *serviceaccountv2.ServiceAccountProducer) producerClientFactory {
					return mockProducerFactory(t, sapr, false, assert.AnError, nil, nil)
				},
			},
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorContains(t, err, "failed to check if service account \"grafana\" exists at producer \"prometheus\":")
			},
		},
		{
			name: "should return nil if the service account does not exist in the producer",
			args: args{
				sare: testSare,
			},
			fields: fields{
				client: func(t *testing.T) (client.Client, *serviceaccountv2.ServiceAccountProducer) {
					sClient := newMockK8sClient(t)
					testSapr := &serviceaccountv2.ServiceAccountProducer{Namespace: testNamespace, Name: testPrName}

					expectClientGetProducer(sClient, testSapr, nil)
					expectClientEmptyFinalizerSare(t, sClient, nil)

					return sClient, testSapr
				},
				producerClientFactory: func(t *testing.T, sapr *serviceaccountv2.ServiceAccountProducer) producerClientFactory {
					return mockProducerFactory(t, sapr, false, nil, nil, nil)
				},
			},
			wantErr: assert.NoError,
		},
		{
			name: "should return error on error deleting the service account at the producer",
			args: args{
				sare: testSare,
			},
			fields: fields{
				client: func(t *testing.T) (client.Client, *serviceaccountv2.ServiceAccountProducer) {
					sClient := newMockK8sClient(t)
					testSapr := &serviceaccountv2.ServiceAccountProducer{Namespace: testNamespace, Name: testPrName}
					expectClientGetProducer(sClient, testSapr, nil)
					expectClientErrorStatusSare(t, sClient)

					return sClient, testSapr
				},
				producerClientFactory: func(t *testing.T, sapr *serviceaccountv2.ServiceAccountProducer) producerClientFactory {
					return mockProducerFactory(t, sapr, true, nil, assert.AnError, nil)
				},
			},
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorContains(t, err, "failed to delete service account \"grafana\" at producer \"prometheus\":")
			},
		},
		{
			name: "should return nil if the update status of the producer fails",
			args: args{
				sare: testSare,
			},
			fields: fields{
				client: func(t *testing.T) (client.Client, *serviceaccountv2.ServiceAccountProducer) {
					sClient := newMockK8sClient(t)
					testSapr := &serviceaccountv2.ServiceAccountProducer{Namespace: testNamespace, Name: testPrName}
					expectClientGetProducer(sClient, testSapr, nil)
					expectClientPatchStatus(t, sClient, assert.AnError)
					expectClientEmptyFinalizerSare(t, sClient, nil)

					return sClient, testSapr
				},
				producerClientFactory: func(t *testing.T, sapr *serviceaccountv2.ServiceAccountProducer) producerClientFactory {
					return mockProducerFactory(t, sapr, true, nil, nil, nil)
				},
				eventRecorder: func(t *testing.T) events.EventRecorder {
					return newFakeRecorder(t, []string{"Normal ServiceAccountRequest Deleted service account \"grafana\""})
				},
			},
			wantErr: assert.NoError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Controller{}
			sapr := &serviceaccountv2.ServiceAccountProducer{}
			if tt.fields.client != nil {
				c.client, sapr = tt.fields.client(t)
			}
			if tt.fields.producerClientFactory != nil {
				c.producerClientFactory = tt.fields.producerClientFactory(t, sapr)
			}
			if tt.fields.eventRecorder != nil {
				c.eventRecorder = tt.fields.eventRecorder(t)
			}
			if tt.fields.secretManager != nil {
				c.secretManager = tt.fields.secretManager(t)
			}

			c.operatorConfig = &config.OperatorConfig{DeletionTimeout: time.Minute}
			if tt.fields.operatorConfig != nil {
				c.operatorConfig = tt.fields.operatorConfig
			}

			sare := &serviceaccountv2.ServiceAccountRequest{}
			if tt.args.sare != nil {
				sare = tt.args.sare.DeepCopy()
			}

			tt.wantErr(t, c.reconcileDelete(t.Context(), sare), fmt.Sprintf("reconcileDelete(t.Context(), %v)", tt.args.sare))
		})
	}
}

func expectClientGetProducer(c *mockK8sClient, sapr *serviceaccountv2.ServiceAccountProducer, err error) {
	c.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: testNamespace, Name: testPrName}, mock.IsType(&serviceaccountv2.ServiceAccountProducer{})).
		Run(func(ctx context.Context, key types.NamespacedName, obj client.Object, opts ...client.GetOption) {
			if err == nil && sapr != nil {
				*obj.(*serviceaccountv2.ServiceAccountProducer) = *sapr
			}
		}).Return(err)
}

func expectClientEmptyFinalizerSare(t *testing.T, c *mockK8sClient, err error) {
	c.EXPECT().Update(mock.Anything, mock.IsType(&serviceaccountv2.ServiceAccountRequest{})).
		Run(func(ctx context.Context, obj client.Object, opts ...client.UpdateOption) {
			if err == nil {
				updatedSaReq := obj.(*serviceaccountv2.ServiceAccountRequest)
				assert.Empty(t, updatedSaReq.Finalizers)
			}
		}).Return(err)
}

func expectClientErrorStatusSare(t *testing.T, c *mockK8sClient) {
	statusClient := newMockStatusClient(t)
	statusClient.EXPECT().Patch(mock.Anything, mock.IsType(&serviceaccountv2.ServiceAccountRequest{}), mock.Anything).
		Run(func(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) {
			data, patchErr := patch.Data(obj)
			require.NoError(t, patchErr)
			s := string(data)
			assert.Contains(t, s, `{"status":{"conditions"`)
		}).Return(nil)
	c.EXPECT().Status().Return(statusClient)
}

func expectClientPatchStatus(t *testing.T, c *mockK8sClient, err error) {
	statusClient := newMockStatusClient(t)
	statusClient.EXPECT().Patch(mock.Anything, mock.IsType(&serviceaccountv2.ServiceAccountProducer{}), mock.Anything).
		Run(func(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) {
			if err == nil {
				data, patchErr := patch.Data(obj)
				require.NoError(t, patchErr)
				assert.Contains(t, string(data), `{"status":{"lastExecution"`)
			}
		}).Return(err)
	c.EXPECT().Status().Return(statusClient)
}

func mockProducerFactory(t *testing.T, sapr *serviceaccountv2.ServiceAccountProducer, exists bool, existsErr, deleteErr, factoryErr error) producerClientFactory {
	factory := newMockProducerClientFactory(t)
	if factoryErr != nil {
		factory.EXPECT().NewForProducer(mock.Anything, testNamespace, sapr).Return(nil, factoryErr)
		return factory
	}

	saClient := newMockServiceAccountClient(t)
	saClient.EXPECT().Exists(mock.Anything, testConsumer).Return(exists, existsErr)
	if existsErr == nil && exists {
		saClient.EXPECT().Delete(mock.Anything, testConsumer).Return(deleteErr)
	}

	factory.EXPECT().NewForProducer(mock.Anything, testNamespace, sapr).Return(saClient, nil)
	return factory
}

func Test_wasDeletedPredicate(t *testing.T) {
	sut := wasDeletedPredicate()
	assert.True(t, sut.Delete(event.TypedDeleteEvent[client.Object]{}))
	assert.False(t, sut.Create(event.TypedCreateEvent[client.Object]{}))
	assert.False(t, sut.Update(event.TypedUpdateEvent[client.Object]{}))
	assert.False(t, sut.Generic(event.TypedGenericEvent[client.Object]{}))
}

func Test_producerGotReadyPredicate(t *testing.T) {
	sut := producerGotReadyPredicate()
	tests := []struct {
		name                 string
		objectOld, objectNew client.Object
		want                 bool
	}{
		{
			name:      "should be false if old object has wrong type",
			objectOld: &corev1.Pod{},
			want:      false,
		},
		{
			name:      "should be false if new object has wrong type",
			objectOld: &serviceaccountv2.ServiceAccountProducer{},
			objectNew: &corev1.Pod{},
			want:      false,
		},
		{
			name: "should be false if ready condition changes from true to false",
			objectOld: &serviceaccountv2.ServiceAccountProducer{Status: serviceaccountv2.ServiceAccountProducerStatus{
				Conditions: []metav1.Condition{{
					Type:   serviceaccountv2.ConditionTypeReady,
					Status: metav1.ConditionTrue,
				}},
			}},
			objectNew: &serviceaccountv2.ServiceAccountProducer{Status: serviceaccountv2.ServiceAccountProducerStatus{
				Conditions: []metav1.Condition{{
					Type:   serviceaccountv2.ConditionTypeReady,
					Status: metav1.ConditionFalse,
				}},
			}},
			want: false,
		},
		{
			name: "should be true if ready condition changes from false to true",
			objectOld: &serviceaccountv2.ServiceAccountProducer{Status: serviceaccountv2.ServiceAccountProducerStatus{
				Conditions: []metav1.Condition{{
					Type:   serviceaccountv2.ConditionTypeReady,
					Status: metav1.ConditionFalse,
				}},
			}},
			objectNew: &serviceaccountv2.ServiceAccountProducer{Status: serviceaccountv2.ServiceAccountProducerStatus{
				Conditions: []metav1.Condition{{
					Type:   serviceaccountv2.ConditionTypeReady,
					Status: metav1.ConditionTrue,
				}},
			}},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, sut.Update(event.TypedUpdateEvent[client.Object]{
				ObjectOld: tt.objectOld,
				ObjectNew: tt.objectNew,
			}))
		})
	}
}

func Test_namespacedName_returnsCompoundName(t *testing.T) {
	actual := namespacedName(createTestSare())

	assert.Equal(t, "grafana-to-prometheus-ecosystem", actual)
}

func TestController_removeFinalizer(t *testing.T) {
	t.Run("should return when finalizer is already removed", func(t *testing.T) {
		// given
		sare := &serviceaccountv2.ServiceAccountRequest{Finalizers: nil}
		fakeClient := fake.NewClientBuilder().WithInterceptorFuncs(
			interceptor.Funcs{Update: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				assert.Fail(t, "should not be called")
				return nil
			}},
		).Build()
		controller := &Controller{client: fakeClient}

		// when
		err := controller.removeFinalizer(testCtx, sare)

		// then
		require.NoError(t, err)
	})
}

func createTestSare() *serviceaccountv2.ServiceAccountRequest {
	return &serviceaccountv2.ServiceAccountRequest{
		Name: "grafana-to-prometheus", Namespace: "ecosystem",
		Spec: serviceaccountv2.ServiceAccountRequestSpec{
			Consumer:     "grafana",
			ConsumerType: serviceaccountv2.DoguConsumerType,
			Producer:     "prometheus",
			Rotation:     &serviceaccountv2.ServiceAccountRotation{Enabled: false, Rotation: testCron02am},
		},
	}
}

func createTestSapr() *serviceaccountv2.ServiceAccountProducer {
	return &serviceaccountv2.ServiceAccountProducer{
		Name: "prometheus", Namespace: "ecosystem",
		Spec: serviceaccountv2.ServiceAccountProducerSpec{
			Producer: "prometheus",
			HTTP: &serviceaccountv2.HTTPProducer{
				Endpoint: "http://prometheus:9090/serviceaccounts",
				AuthSecret: serviceaccountv2.ServiceAccountProducerAuthSecret{
					LocalSecretRef: serviceaccountv2.LocalSecretRef{Name: "prometheus-sa-secret"},
					Key:            "apiKey",
				},
			},
		},
	}
}

func createTestMigratingSare() *serviceaccountv2.ServiceAccountRequest {
	sare := createTestSare()
	sare.Name = "baseline-to-nexus"
	sare.Labels = map[string]string{"k8s.cloudogu.com/dogu.name": "baseline"}
	sare.Spec.Consumer = "baseline"
	sare.Spec.Producer = "nexus"
	return sare
}

func createTestNexusSapr() *serviceaccountv2.ServiceAccountProducer {
	sapr := createTestSapr()
	sapr.Name = "nexus"
	sapr.Spec.Producer = "nexus"
	return sapr
}

func TestController_rotateSaSecretFunc(t *testing.T) {
	tests := []struct {
		name          string
		constructorFn func(t *testing.T) *Controller
		sare          *serviceaccountv2.ServiceAccountRequest
		wantStatus    int
		wantErr       assert.ErrorAssertionFunc
	}{
		{
			name: "should fail when checking if secret exists",
			constructorFn: func(t *testing.T) *Controller {
				secretMock := newMockSecretManager(t)
				secretMock.EXPECT().Exists(t.Context(), &serviceaccountv2.ServiceAccountRequest{
					Name: "grafana-to-prometheus", Namespace: "ecosystem",
				}).Return(false, "grafana-to-prometheus-sa-secret", assert.AnError)
				return &Controller{secretManager: secretMock}
			},
			sare: &serviceaccountv2.ServiceAccountRequest{
				Name: "grafana-to-prometheus", Namespace: "ecosystem",
			},
			wantStatus: 1,
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorIs(t, err, assert.AnError, i) &&
					assert.ErrorContains(t, err, "failed to check if secret \"grafana-to-prometheus-sa-secret\" exists for service account request \"grafana-to-prometheus\" during rotation")
			},
		},
		{
			name: "should return early if secret does not exist",
			constructorFn: func(t *testing.T) *Controller {
				secretMock := newMockSecretManager(t)
				secretMock.EXPECT().Exists(t.Context(), &serviceaccountv2.ServiceAccountRequest{
					Name: "grafana-to-prometheus", Namespace: "ecosystem",
				}).Return(false, "grafana-to-prometheus-sa-secret", nil)
				return &Controller{secretManager: secretMock}
			},
			sare: &serviceaccountv2.ServiceAccountRequest{
				Name: "grafana-to-prometheus", Namespace: "ecosystem",
			},
			wantStatus: 0,
			wantErr:    assert.NoError,
		},
		{
			name: "should fail to delete secret",
			constructorFn: func(t *testing.T) *Controller {
				secretMock := newMockSecretManager(t)
				secretMock.EXPECT().Exists(t.Context(), &serviceaccountv2.ServiceAccountRequest{
					Name: "grafana-to-prometheus", Namespace: "ecosystem",
				}).Return(true, "grafana-to-prometheus-sa-secret", nil)
				secretMock.EXPECT().Delete(t.Context(), mock.Anything).
					Return(assert.AnError)

				clientMock := newMockK8sClient(t)
				clientStatusMock := newMockStatusClient(t)
				clientMock.EXPECT().Status().Return(clientStatusMock)
				clientStatusMock.EXPECT().Patch(t.Context(), mock.Anything, mock.Anything).
					Return(assert.AnError)
				return &Controller{
					secretManager: secretMock,
					client:        clientMock,
				}
			},
			sare: &serviceaccountv2.ServiceAccountRequest{
				Name: "grafana-to-prometheus", Namespace: "ecosystem",
			},
			wantStatus: 1,
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorIs(t, err, assert.AnError, i) &&
					assert.ErrorContains(t, err, "failed to delete secret \"grafana-to-prometheus-sa-secret\" for service account request \"grafana-to-prometheus\" during rotation")
			},
		},
		{
			name: "should successfully delete secret",
			constructorFn: func(t *testing.T) *Controller {
				secretMock := newMockSecretManager(t)
				secretMock.EXPECT().Exists(t.Context(), &serviceaccountv2.ServiceAccountRequest{
					Name: "grafana-to-prometheus", Namespace: "ecosystem",
				}).Return(true, "grafana-to-prometheus-sa-secret", nil)
				secretMock.EXPECT().Delete(t.Context(), mock.Anything).
					Return(nil)

				clientMock := newMockK8sClient(t)
				clientStatusMock := newMockStatusClient(t)
				clientMock.EXPECT().Status().Return(clientStatusMock)
				clientStatusMock.EXPECT().Patch(t.Context(), mock.Anything, mock.Anything).
					Return(nil)
				return &Controller{
					secretManager: secretMock,
					client:        clientMock,
				}
			},
			sare: &serviceaccountv2.ServiceAccountRequest{
				Name: "grafana-to-prometheus", Namespace: "ecosystem",
			},
			wantStatus: 0,
			wantErr:    assert.NoError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := tt.constructorFn(t)
			status, err := c.rotateSaSecretFunc(tt.sare)(t.Context())
			assert.Equal(t, tt.wantStatus, status)
			tt.wantErr(t, err)
		})
	}
}
