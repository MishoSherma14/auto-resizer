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

// Package certs gives the pod webhook its serving certificate. The Helm chart cannot: a
// template that generates one yields a new certificate on every rendering, which tools
// such as Argo CD would apply over and over.
package certs

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"sync/atomic"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	validFor = 10 * 365 * 24 * time.Hour
	// renewBefore the end, a new certificate is made.
	renewBefore = 365 * 24 * time.Hour

	checkEvery = time.Minute
	retryAfter = 5 * time.Second
)

var log = ctrl.Log.WithName("certs")

// Manager keeps a self-signed certificate in a Secret, which all replicas share, and
// makes the webhook configuration trust it. The Secret and the configuration must exist.
type Manager struct {
	// Reader must not be cached: a cache would need to list and watch all Secrets.
	Reader client.Reader
	Writer client.Writer
	Secret types.NamespacedName
	// Configuration is the name of the MutatingWebhookConfiguration.
	Configuration string
	// Host is the name under which the API server calls the webhook.
	Host string

	current atomic.Pointer[tls.Certificate]
}

// Start implements manager.Runnable. It repairs the Secret and the configuration when
// someone else changes them.
func (m *Manager) Start(ctx context.Context) error {
	for {
		wait := checkEvery
		if err := m.Ensure(ctx, time.Now()); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			log.Error(err, "Webhook certificate is not ready, trying again")
			wait = retryAfter
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// NeedLeaderElection implements manager.LeaderElectionRunnable: every replica serves the webhook.
func (m *Manager) NeedLeaderElection() bool { return false }

// GetCertificate is for tls.Config.
func (m *Manager) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if cert := m.current.Load(); cert != nil {
		return cert, nil
	}
	return nil, errors.New("the webhook certificate is not loaded yet")
}

// Ready is a readiness check.
func (m *Manager) Ready(*http.Request) error {
	_, err := m.GetCertificate(nil)
	return err
}

// Ensure loads the certificate, makes a new one if necessary, and updates the
// configuration if it trusts another one.
func (m *Manager) Ensure(ctx context.Context, now time.Time) error {
	var secret corev1.Secret
	if err := m.Reader.Get(ctx, m.Secret, &secret); err != nil {
		return fmt.Errorf("reading the certificate Secret: %w", err)
	}
	cert, err := m.load(&secret, now)
	if err != nil {
		log.Info("Making a new webhook certificate", "reason", err.Error())
		crt, key, err := generate(m.Host, now)
		if err != nil {
			return fmt.Errorf("making a certificate: %w", err)
		}
		if secret.Data == nil {
			secret.Data = map[string][]byte{}
		}
		secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey] = crt, key
		// If another replica was faster, this is a conflict and the next try loads its certificate.
		if err := m.Writer.Update(ctx, &secret); err != nil {
			return fmt.Errorf("saving the certificate: %w", err)
		}
		if cert, err = m.load(&secret, now); err != nil {
			return err
		}
	}
	m.current.Store(cert)
	return m.trust(ctx, secret.Data[corev1.TLSCertKey])
}

func (m *Manager) load(secret *corev1.Secret, now time.Time) (*tls.Certificate, error) {
	cert, err := tls.X509KeyPair(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return nil, fmt.Errorf("the Secret holds no usable certificate: %w", err)
	}
	if err := cert.Leaf.VerifyHostname(m.Host); err != nil {
		return nil, err
	}
	if now.Add(renewBefore).After(cert.Leaf.NotAfter) {
		return nil, fmt.Errorf("the certificate ends at %s", cert.Leaf.NotAfter)
	}
	return &cert, nil
}

func (m *Manager) trust(ctx context.Context, bundle []byte) error {
	var config admissionv1.MutatingWebhookConfiguration
	if err := m.Reader.Get(ctx, types.NamespacedName{Name: m.Configuration}, &config); err != nil {
		return fmt.Errorf("reading the webhook configuration: %w", err)
	}
	old, changed := config.DeepCopy(), false
	for i := range config.Webhooks {
		c := &config.Webhooks[i].ClientConfig
		if !bytes.Equal(c.CABundle, bundle) {
			c.CABundle, changed = bundle, true
		}
	}
	if !changed {
		return nil
	}
	if err := m.Writer.Patch(ctx, &config, client.MergeFromWithOptions(old, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("updating the webhook configuration: %w", err)
	}
	return nil
}

// generate returns a self-signed certificate for the host and its key, PEM encoded.
func generate(host string, now time.Time) (crt, key []byte, err error) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "auto-resizer webhook"},
		DNSNames:     []string{host},
		NotBefore:    now.Add(-time.Hour), // Clocks differ.
		NotAfter:     now.Add(validFor),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, private.Public(), private)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), nil
}
