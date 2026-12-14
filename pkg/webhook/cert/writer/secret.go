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
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/rbgs/pkg/webhook/cert/generator"
)

// secretCertWriter provisions the certificate by reading and writing to the k8s secrets.
type secretCertWriter struct {
	*SecretCertWriterOptions

	// dnsName is the DNS name that the certificate is for.
	dnsName string
}

// SecretCertWriterOptions is options for constructing a secretCertWriter.
type SecretCertWriterOptions struct {
	// client talks to a kubernetes cluster for creating the secret.
	Client client.Client
	// certGenerator generates the certificates.
	CertGenerator generator.CertGenerator
	// secret points the secret that contains certificates that written by the CertWriter.
	Secret *types.NamespacedName
}

var _ CertWriter = &secretCertWriter{}

func (ops *SecretCertWriterOptions) setDefaults() {
	if ops.CertGenerator == nil {
		ops.CertGenerator = &generator.SelfSignedCertGenerator{}
	}
}

func (ops *SecretCertWriterOptions) validate() error {
	if ops.Client == nil {
		return errors.New("client must be set in SecretCertWriterOptions")
	}
	if ops.Secret == nil {
		return errors.New("secret must be set in SecretCertWriterOptions")
	}
	return nil
}

// NewSecretCertWriter constructs a CertWriter that persists the certificate in a k8s secret.
func NewSecretCertWriter(ops SecretCertWriterOptions) (CertWriter, error) {
	ops.setDefaults()
	err := ops.validate()
	if err != nil {
		return nil, err
	}
	return &secretCertWriter{
		SecretCertWriterOptions: &ops,
	}, nil
}

// EnsureCert provisions certificates for a webhookClientConfig by writing the certificates to a k8s secret.
func (s *secretCertWriter) EnsureCert(dnsName string) (*generator.Artifacts, bool, error) {
	// Create or refresh the certs based on clientConfig
	s.dnsName = dnsName
	return handleCommon(s.dnsName, s)
}

var _ certReadWriter = &secretCertWriter{}

func (s *secretCertWriter) buildSecret() (*corev1.Secret, *generator.Artifacts, error) {
	certs, err := s.CertGenerator.Generate(s.dnsName)
	if err != nil {
		return nil, nil, err
	}
	secret := certsToSecret(certs, *s.Secret)
	return secret, certs, err
}

func (s *secretCertWriter) write() (*generator.Artifacts, error) {
	secret, certs, err := s.buildSecret()
	if err != nil {
		return nil, err
	}
	err = CreateSecret(s.Client, secret)
	if apierrors.IsAlreadyExists(err) {
		return nil, err
	}
	return certs, err
}

func (s *secretCertWriter) overwrite(resourceVersion string) (
	*generator.Artifacts, error) {
	secret, certs, err := s.buildSecret()
	if err != nil {
		return nil, err
	}
	// A full-object update replaces metadata, so carry over the labels and annotations the
	// install put on the Secret. They are the release's record that it manages this object, and
	// dropping them on the first fill would leave the next upgrade looking at an unmanaged
	// Secret it cannot adopt.
	current, readErr := GetSecret(s.Client, s.Secret.Name, s.Secret.Namespace)
	if readErr != nil {
		// Writing without the metadata would strip the release's ownership record and leave the
		// next helm upgrade failing on an object it no longer recognises, long after this process
		// reported a clean start. Fail instead and let the next start retry.
		log.Error(readErr, "Cert writer could not read the secret to keep its metadata", "secret", secret.Name)
		return certs, readErr
	}
	secret.Labels = current.Labels
	secret.Annotations = current.Annotations
	secret.ResourceVersion = resourceVersion
	err = UpdateSecret(s.Client, secret)
	if apierrors.IsConflict(err) {
		// Another replica wrote the Secret between this replica's read and this update, which
		// the install makes likely: it creates the Secret empty, so every replica that starts
		// finds no certificate and regenerates one. Take what the other replica wrote instead
		// of overwriting it. Two replicas that each keep their own certificate leave the
		// webhook serving a certificate the caBundle does not trust.
		// Both ways adoption can fail are logged before the conflict is returned: the process
		// exits on it, so the log is the only account of why the other replica's certificate
		// could not be used.
		current, readErr := GetSecret(s.Client, s.Secret.Name, s.Secret.Namespace)
		if readErr != nil {
			log.Error(readErr, "Cert writer lost the update race and could not re-read the secret",
				"secret", secret.Name)
		} else if currentCerts := secretToCerts(current); validCert(currentCerts, s.dnsName) {
			log.Info("Cert writer lost the race to another replica, adopting its certificate",
				"secret", secret.Name, "resourceVersion", current.ResourceVersion)
			return currentCerts, nil
		} else {
			// Error level, not Info: the conflict below is what exits the process, so this line
			// is the only account of why the other replica's certificate could not be used.
			log.Error(err, "Cert writer lost the race and the certificate the other replica wrote "+
				"is not usable for this webhook", "secret", secret.Name,
				"dnsName", s.dnsName, "resourceVersion", current.ResourceVersion,
				"reason", certRejectionReason(secretToCerts(current), s.dnsName))
		}
	}
	if err != nil {
		log.Error(err, "Cert writer update secret failed", "secret", secret.Name)
		return certs, err
	}
	log.Info("Cert writer update secret succeeded",
		"secret", secret.Name,
		"oldResourceVersion", resourceVersion,
		"newResourceVersion", secret.ResourceVersion)
	return certs, err
}

func (s *secretCertWriter) read() (*generator.Artifacts, error) {
	secret, err := GetSecret(s.Client, s.Secret.Name, s.Secret.Namespace)
	if apierrors.IsNotFound(err) {
		return nil, err
	} else if err != nil {
		return nil, err
	}
	certs := secretToCerts(secret)
	if certs != nil && certs.CACert != nil && certs.CAKey != nil {
		// Store the CA for next usage.
		s.CertGenerator.SetCA(certs.CAKey, certs.CACert)
	}
	return certs, nil
}

func secretToCerts(secret *corev1.Secret) *generator.Artifacts {
	if secret.Data == nil {
		return &generator.Artifacts{ResourceVersion: secret.ResourceVersion}
	}
	return &generator.Artifacts{
		CAKey:           secret.Data[CAKeyName],
		CACert:          secret.Data[CACertName],
		Cert:            secret.Data[ServerCertName],
		Key:             secret.Data[ServerKeyName],
		ResourceVersion: secret.ResourceVersion,
	}
}

func certsToSecret(certs *generator.Artifacts, sec types.NamespacedName) *corev1.Secret {
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Secret",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: sec.Namespace,
			Name:      sec.Name,
		},
		Data: map[string][]byte{
			CAKeyName:       certs.CAKey,
			CACertName:      certs.CACert,
			ServerKeyName:   certs.Key,
			ServerKeyName2:  certs.Key,
			ServerCertName:  certs.Cert,
			ServerCertName2: certs.Cert,
		},
	}
}

// certRejectionReason names the first check the certificate in the Secret fails, for the log
// line that is the only account of a startup failure: the process exits on the conflict that
// made it re-read the Secret, so "not usable" on its own says nothing about what to look at.
func certRejectionReason(certs *generator.Artifacts, dnsName string) string {
	if certs == nil || len(certs.Cert) == 0 || len(certs.Key) == 0 {
		return "the secret holds no certificate or key"
	}
	if _, err := tls.X509KeyPair(certs.Cert, certs.Key); err != nil {
		return "the stored certificate and key are not a valid pair"
	}
	block, _ := pem.Decode(certs.Cert)
	if block == nil {
		return "the stored certificate is not PEM"
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "the stored certificate does not parse"
	}
	if err := cert.VerifyHostname(dnsName); err != nil {
		return "the stored certificate does not cover " + dnsName
	}
	if time.Now().After(cert.NotAfter) {
		return "the stored certificate expired at " + cert.NotAfter.Format(time.RFC3339)
	}
	// validCert also requires the certificate to outlive the renewal window, so one that is
	// still valid but due for renewal is a rejection reason of its own.
	if cert.NotAfter.Before(time.Now().AddDate(0, renewalWindowMonths, 0)) {
		return "the stored certificate expires within the renewal window"
	}
	// The chain is the check validCert makes that the ones above do not: a leaf that does not
	// verify against the CA stored beside it is the likeliest real adoption failure.
	if len(certs.CACert) == 0 {
		return "the secret holds no CA certificate"
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certs.CACert) {
		return "the stored CA certificate does not parse"
	}
	if _, err := cert.Verify(x509.VerifyOptions{
		Roots:       pool,
		DNSName:     dnsName,
		CurrentTime: time.Now().AddDate(0, renewalWindowMonths, 0),
	}); err != nil {
		return "the stored certificate does not verify against the stored CA"
	}
	return "the stored certificate did not pass validation for an unlisted reason"
}
