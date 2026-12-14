/*
Copyright 2026 The RBG Authors.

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

package writer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestEnsureCertFillsAPreCreatedSecretWithoutCreate covers the install path where the chart
// creates the webhook cert Secret empty and the controller's Role grants only get and update
// on that one name. The writer has to read the empty Secret, generate a certificate and write
// it back with update; a create call would be Forbidden in a real cluster.
func TestEnsureCertFillsAPreCreatedSecretWithoutCreate(t *testing.T) {
	const (
		namespace = "rbgs-system"
		name      = "rbgs-webhook-cert"
		dnsName   = "rbgs-webhook-service.rbgs-system.svc"
	)

	created := 0
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Type:       corev1.SecretTypeOpaque,
	}
	cl := fake.NewClientBuilder().
		WithObjects(secret).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				created++
				return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, obj.GetName(),
					nil)
			},
		}).
		Build()

	certWriter, err := NewSecretCertWriter(SecretCertWriterOptions{
		Client: cl,
		Secret: &types.NamespacedName{Name: name, Namespace: namespace},
	})
	require.NoError(t, err)

	artifacts, changed, err := certWriter.EnsureCert(dnsName)
	require.NoError(t, err, "a get and update grant must be enough to fill a pre-created Secret")
	require.True(t, changed, "the writer must report that it wrote a certificate")
	require.NotNil(t, artifacts)
	require.Equal(t, 0, created, "the writer must not call create when the Secret already exists")

	var written corev1.Secret
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: name, Namespace: namespace}, &written))
	require.NotEmpty(t, written.Data[ServerCertName], "tls.crt must be written")
	require.NotEmpty(t, written.Data[ServerKeyName], "tls.key must be written")
	require.NotEmpty(t, written.Data[CACertName], "ca.crt must be written")
}
