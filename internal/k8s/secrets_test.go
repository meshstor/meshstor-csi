// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
)

const (
	testAuthenticationNamespace  = "meshstor-system"
	testAuthenticationSecretName = "meshstor-csi-nvmeof-auth"             //nolint:gosec // Secret name, not a credential
	testAuthenticationSecretUID  = "6f1c2a9e-3b7d-4c11-9a0e-5d2f8b7c4e10" //nolint:gosec // Secret UID, not a credential
	testAuthenticationRotatedAt  = "2026-01-01T00:00:00Z"

	// testMalformedKeyBody is distinctive text that must never surface in an
	// error message.
	testMalformedKeyBody = "bogus"
	testMalformedKey     = nvmeof.AuthenticationKeyPrefix + testMalformedKeyBody + ":"
)

// newAuthenticationSecretClients returns the client under test and the fake it
// wraps, through which a test inspects the Secret directly.
//
//nolint:ireturn // the fake client is only reachable through its interface
func newAuthenticationSecretClients(t *testing.T, funcs interceptor.Funcs, objects ...client.Object) (*k8s.Client, client.Client) {
	t.Helper()

	inner := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(objects...).WithInterceptorFuncs(funcs).Build()

	return k8s.NewClient(inner), inner
}

// newAuthenticationSecret builds an existing Secret as an admin or an earlier
// controller tick left it; the UID is set as the API server would, since the
// fake client never assigns one.
func newAuthenticationSecret(hostKey string, controllerKey string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        testAuthenticationSecretName,
			Namespace:   testAuthenticationNamespace,
			UID:         testAuthenticationSecretUID,
			Annotations: map[string]string{nvmeof.RotatedAtAnnotation: testAuthenticationRotatedAt},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			nvmeof.SecretFieldHostKey:       []byte(hostKey),
			nvmeof.SecretFieldControllerKey: []byte(controllerKey),
		},
	}
}

func generateAuthenticationKey(t *testing.T) string {
	t.Helper()

	key, err := nvmeof.GenerateAuthenticationKey()
	require.NoError(t, err)

	return key
}

func getAuthenticationSecret(t *testing.T, inner client.Client, secretName types.NamespacedName) *corev1.Secret {
	t.Helper()

	secret := &corev1.Secret{}
	require.NoError(t, inner.Get(t.Context(), secretName, secret))

	return secret
}

func TestEnsureNVMeoFAuthenticationSecret_CreatesWhenAbsent(t *testing.T) {
	t.Parallel()

	secretName := types.NamespacedName{Namespace: testAuthenticationNamespace, Name: testAuthenticationSecretName}
	meshstor, inner := newAuthenticationSecretClients(t, interceptor.Funcs{})

	created, err := meshstor.EnsureNVMeoFAuthenticationSecret(t.Context(), secretName)
	require.NoError(t, err)
	assert.True(t, created)

	secret := getAuthenticationSecret(t, inner, secretName)
	assert.Equal(t, corev1.SecretTypeOpaque, secret.Type)

	hostKey := string(secret.Data["hostKey"])
	controllerKey := string(secret.Data["ctrlKey"])
	require.NoError(t, nvmeof.ValidateAuthenticationKey(hostKey))
	require.NoError(t, nvmeof.ValidateAuthenticationKey(controllerKey))
	assert.NotEqual(t, hostKey, controllerKey)

	rotatedAt, err := time.Parse(time.RFC3339, secret.Annotations["meshstor.io/rotated-at"])
	require.NoError(t, err)
	assert.Equal(t, time.UTC, rotatedAt.Location())
	assert.WithinDuration(t, time.Now(), rotatedAt, time.Minute)

	assert.Equal(t, map[string]string{
		"app.kubernetes.io/name":       "meshstor-csi",
		"app.kubernetes.io/component":  "nvmeof-auth",
		"app.kubernetes.io/managed-by": "meshstor-csi-controller",
	}, secret.Labels)
}

func TestEnsureNVMeoFAuthenticationSecret_NeverModifiesExisting(t *testing.T) {
	t.Parallel()

	secretName := types.NamespacedName{Namespace: testAuthenticationNamespace, Name: testAuthenticationSecretName}
	meshstor, inner := newAuthenticationSecretClients(t, interceptor.Funcs{},
		newAuthenticationSecret(generateAuthenticationKey(t), generateAuthenticationKey(t)))
	before := getAuthenticationSecret(t, inner, secretName)

	created, err := meshstor.EnsureNVMeoFAuthenticationSecret(t.Context(), secretName)
	require.NoError(t, err)
	assert.False(t, created)

	after := getAuthenticationSecret(t, inner, secretName)
	assert.Equal(t, before, after)
	assert.Equal(t, testAuthenticationRotatedAt, after.Annotations[nvmeof.RotatedAtAnnotation])
}

// TestEnsureNVMeoFAuthenticationSecret_CreateRaceIsSuccess covers an admin or a
// stale controller replica creating the Secret between the GET and the Create:
// the other writer's keys win and the ensure step reports nothing created.
func TestEnsureNVMeoFAuthenticationSecret_CreateRaceIsSuccess(t *testing.T) {
	t.Parallel()

	secretName := types.NamespacedName{Namespace: testAuthenticationNamespace, Name: testAuthenticationSecretName}
	existing := newAuthenticationSecret(generateAuthenticationKey(t), generateAuthenticationKey(t))
	missingOnGet := interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			return apierrors.NewNotFound(corev1.Resource("secrets"), key.Name)
		},
	}
	meshstor, inner := newAuthenticationSecretClients(t, missingOnGet, existing.DeepCopy())

	created, err := meshstor.EnsureNVMeoFAuthenticationSecret(t.Context(), secretName)
	require.NoError(t, err)
	assert.False(t, created)

	secrets := &corev1.SecretList{}
	require.NoError(t, inner.List(t.Context(), secrets, client.InNamespace(testAuthenticationNamespace)))
	require.Len(t, secrets.Items, 1)
	assert.Equal(t, existing.Data, secrets.Items[0].Data)
}

// TestEnsureNVMeoFAuthenticationSecret_MalformedIsReportedWithoutKey pins that a
// malformed Secret is reported by its field name only, left untouched, and
// reported the same way on every later tick.
func TestEnsureNVMeoFAuthenticationSecret_MalformedIsReportedWithoutKey(t *testing.T) {
	t.Parallel()

	secretName := types.NamespacedName{Namespace: testAuthenticationNamespace, Name: testAuthenticationSecretName}
	hostKey := generateAuthenticationKey(t)
	meshstor, inner := newAuthenticationSecretClients(t, interceptor.Funcs{}, newAuthenticationSecret(hostKey, testMalformedKey))
	before := getAuthenticationSecret(t, inner, secretName)

	created, err := meshstor.EnsureNVMeoFAuthenticationSecret(t.Context(), secretName)
	require.ErrorIs(t, err, k8s.ErrMalformedAuthenticationSecret)
	assert.False(t, created)
	assert.Contains(t, err.Error(), "ctrlKey")
	assert.NotContains(t, err.Error(), testMalformedKeyBody)
	assert.NotContains(t, err.Error(), hostKey)
	assert.Equal(t, before, getAuthenticationSecret(t, inner, secretName))

	created, err = meshstor.EnsureNVMeoFAuthenticationSecret(t.Context(), secretName)
	require.ErrorIs(t, err, k8s.ErrMalformedAuthenticationSecret)
	assert.False(t, created)
	assert.Equal(t, before, getAuthenticationSecret(t, inner, secretName))
}

func TestGetNVMeoFAuthenticationKeys_ReturnsParsedKeys(t *testing.T) {
	t.Parallel()

	secretName := types.NamespacedName{Namespace: testAuthenticationNamespace, Name: testAuthenticationSecretName}
	hostKey := generateAuthenticationKey(t)
	controllerKey := generateAuthenticationKey(t)
	meshstor, _ := newAuthenticationSecretClients(t, interceptor.Funcs{}, newAuthenticationSecret(hostKey, controllerKey))

	keys, err := meshstor.GetNVMeoFAuthenticationKeys(t.Context(), secretName)
	require.NoError(t, err)
	assert.Equal(t, nvmeof.AuthenticationKeys{HostKey: hostKey, ControllerKey: controllerKey}, keys)
}

func TestGetNVMeoFAuthenticationKeys_NotFoundIsReturned(t *testing.T) {
	t.Parallel()

	secretName := types.NamespacedName{Namespace: testAuthenticationNamespace, Name: testAuthenticationSecretName}
	meshstor, _ := newAuthenticationSecretClients(t, interceptor.Funcs{})

	keys, err := meshstor.GetNVMeoFAuthenticationKeys(t.Context(), secretName)
	require.Error(t, err)
	assert.True(t, apierrors.IsNotFound(err))
	require.NotErrorIs(t, err, k8s.ErrMalformedAuthenticationSecret)
	assert.Equal(t, nvmeof.AuthenticationKeys{}, keys)
}

func TestGetNVMeoFAuthenticationKeys_MalformedNamesFieldOnly(t *testing.T) {
	t.Parallel()

	secretName := types.NamespacedName{Namespace: testAuthenticationNamespace, Name: testAuthenticationSecretName}
	controllerKey := generateAuthenticationKey(t)
	meshstor, _ := newAuthenticationSecretClients(t, interceptor.Funcs{}, newAuthenticationSecret(testMalformedKey, controllerKey))

	keys, err := meshstor.GetNVMeoFAuthenticationKeys(t.Context(), secretName)
	require.ErrorIs(t, err, k8s.ErrMalformedAuthenticationSecret)
	assert.Contains(t, err.Error(), "hostKey")
	assert.NotContains(t, err.Error(), testMalformedKeyBody)
	assert.NotContains(t, err.Error(), controllerKey)
	assert.Equal(t, nvmeof.AuthenticationKeys{}, keys)
}
