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
	"errors"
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

	"sigs.k8s.io/rbgs/pkg/webhook/cert/generator"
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
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			// What the install puts on the Secret. The fill is a full-object update, so these
			// have to survive it: they are the release's record that it manages this object.
			Labels:      map[string]string{"app.kubernetes.io/managed-by": "Helm"},
			Annotations: map[string]string{"meta.helm.sh/release-name": "rbgs"},
		},
		Type: corev1.SecretTypeOpaque,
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
	require.NotEmpty(t, written.Data[ServerCertName], "the serving certificate must be written")
	require.NotEmpty(t, written.Data[ServerKeyName], "the serving key must be written")
	require.NotEmpty(t, written.Data[CACertName], "the CA certificate must be written")
	// Both key sets have to be there: the PEM entries are what the cert writer reads back, and
	// the tls.crt/tls.key aliases are what the installed Secret's consumers read.
	require.Equal(t, written.Data[ServerCertName], written.Data[ServerCertName2],
		"tls.crt must carry the same certificate as the PEM entry")
	require.Equal(t, written.Data[ServerKeyName], written.Data[ServerKeyName2],
		"tls.key must carry the same key as the PEM entry")
	require.Equal(t, "Helm", written.Labels["app.kubernetes.io/managed-by"],
		"the fill dropped the install's labels")
	require.Equal(t, "rbgs", written.Annotations["meta.helm.sh/release-name"],
		"the fill dropped the install's annotations")
}

// TestOverwriteAdoptsAnotherReplicasCertificateOnConflict covers the install that creates the
// webhook cert Secret empty: every replica that starts finds no certificate and regenerates
// one, so two replicas updating the same Secret race. The loser used to return the conflict and
// take the process down with it; it has to adopt the certificate the other replica wrote
// instead, because two replicas serving their own certificate leaves the webhook serving one
// the caBundle does not trust.
func TestOverwriteAdoptsAnotherReplicasCertificateOnConflict(t *testing.T) {
	const (
		namespace = "rbgs-system"
		name      = "rbgs-webhook-cert"
		dnsName   = "rbgs-webhook-service.rbgs-system.svc"
	)

	// What the other replica wrote between this replica's read and its update.
	other, err := (&generator.SelfSignedCertGenerator{}).Generate(dnsName)
	require.NoError(t, err)
	existing := certsToSecret(other, types.NamespacedName{Name: name, Namespace: namespace})

	cl := fake.NewClientBuilder().
		WithObjects(existing).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				return apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, obj.GetName(),
					errors.New("the object has been modified"))
			},
		}).
		Build()

	writer := &secretCertWriter{
		SecretCertWriterOptions: &SecretCertWriterOptions{
			Client:        cl,
			CertGenerator: &generator.SelfSignedCertGenerator{},
			Secret:        &types.NamespacedName{Name: name, Namespace: namespace},
		},
		dnsName: dnsName,
	}

	certs, err := writer.overwrite(existing.ResourceVersion)
	require.NoError(t, err, "losing the update race must not fail the process")
	require.Equal(t, other.Cert, certs.Cert,
		"the loser must serve the certificate the other replica wrote")
	require.Equal(t, other.CACert, certs.CACert)
}

// TestOverwriteFailsWhenItCannotKeepOrAdopt covers the paths where the loser of the update race
// cannot finish safely. A failed metadata read has to fail the write rather than strip the
// release's ownership record, a failed adoption re-read has to return the original conflict, and
// a certificate issued for another webhook must never be adopted.
func TestOverwriteFailsWhenItCannotKeepOrAdopt(t *testing.T) {
	const (
		namespace = "rbgs-system"
		name      = "rbgs-webhook-cert"
		dnsName   = "rbgs-webhook-service.rbgs-system.svc"
	)

	// A certificate that is valid in itself but issued for a different webhook.
	foreign, err := (&generator.SelfSignedCertGenerator{}).Generate("another-service.rbgs-system.svc")
	require.NoError(t, err)
	foreignSecret := certsToSecret(foreign, types.NamespacedName{Name: name, Namespace: namespace})

	newWriter := func(cl client.Client) *secretCertWriter {
		return &secretCertWriter{
			SecretCertWriterOptions: &SecretCertWriterOptions{
				Client:        cl,
				CertGenerator: &generator.SelfSignedCertGenerator{},
				Secret:        &types.NamespacedName{Name: name, Namespace: namespace},
			},
			dnsName: dnsName,
		}
	}
	conflictUpdate := func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		return apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, obj.GetName(),
			errors.New("the object has been modified"))
	}

	t.Run("the metadata read fails", func(t *testing.T) {
		updates := 0
		cl := fake.NewClientBuilder().WithObjects(foreignSecret).WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				updates++
				return conflictUpdate(ctx, c, obj, opts...)
			},
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				return errors.New("apiserver unavailable")
			},
		}).Build()

		_, err := newWriter(cl).overwrite(foreignSecret.ResourceVersion)
		require.Error(t, err, "a failed metadata read must fail the write")
		require.Equal(t, 0, updates,
			"the write must not go out without the metadata it could not read")
	})

	t.Run("the adoption re-read fails", func(t *testing.T) {
		gets := 0
		cl := fake.NewClientBuilder().WithObjects(foreignSecret).WithInterceptorFuncs(interceptor.Funcs{
			Update: conflictUpdate,
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				gets++
				if gets > 1 {
					return errors.New("apiserver unavailable")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()

		_, err := newWriter(cl).overwrite(foreignSecret.ResourceVersion)
		require.Error(t, err)
		require.True(t, apierrors.IsConflict(err),
			"the original conflict must be returned when the adoption re-read fails")
	})

	t.Run("the competing certificate is for another webhook", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithObjects(foreignSecret).WithInterceptorFuncs(interceptor.Funcs{
			Update: conflictUpdate,
		}).Build()

		certs, err := newWriter(cl).overwrite(foreignSecret.ResourceVersion)
		require.Error(t, err)
		require.True(t, apierrors.IsConflict(err))
		require.NotEqual(t, foreign.Cert, certs.Cert,
			"a certificate issued for another webhook must not be adopted")
	})
}
