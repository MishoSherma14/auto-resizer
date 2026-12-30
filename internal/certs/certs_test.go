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

package certs

import (
	"context"
	"crypto/x509"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	host          = "resizer-webhook.system.svc"
	configuration = "resizer"
)

var name = types.NamespacedName{Namespace: "system", Name: "resizer-webhook-cert"}

func replica(c client.Client) *Manager {
	return &Manager{Reader: c, Writer: c, Secret: name, Configuration: configuration, Host: host}
}

func cluster() client.Client {
	return fake.NewClientBuilder().WithObjects(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: name.Namespace, Name: name.Name}},
		&admissionv1.MutatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: configuration},
			Webhooks:   []admissionv1.MutatingWebhook{{Name: "pods.example.io"}},
		},
	).Build()
}

func ensure(t *testing.T, m *Manager, now time.Time) {
	t.Helper()
	if err := m.Ensure(context.Background(), now); err != nil {
		t.Fatal(err)
	}
}

func bundle(t *testing.T, c client.Client) []byte {
	t.Helper()
	var config admissionv1.MutatingWebhookConfiguration
	if err := c.Get(context.Background(), types.NamespacedName{Name: configuration}, &config); err != nil {
		t.Fatal(err)
	}
	return config.Webhooks[0].ClientConfig.CABundle
}

func wantTrusted(t *testing.T, c client.Client, m *Manager, now time.Time) {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(bundle(t, c))
	cert, err := m.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cert.Leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: roots, CurrentTime: now}); err != nil {
		t.Fatalf("the API server would not trust the webhook: %v", err)
	}
}

func TestReplicasShareOneTrustedCertificate(t *testing.T) {
	c, now := cluster(), time.Now()
	first, second := replica(c), replica(c)
	if first.Ready(nil) == nil {
		t.Fatal("ready without a certificate")
	}
	ensure(t, first, now)
	before := string(bundle(t, c))
	ensure(t, second, now)
	ensure(t, first, now)
	if string(bundle(t, c)) != before {
		t.Fatal("the certificate changed without need")
	}
	wantTrusted(t, c, first, now)
	wantTrusted(t, c, second, now)
}

func TestLostTrustIsRestored(t *testing.T) {
	c, now := cluster(), time.Now()
	m := replica(c)
	ensure(t, m, now)
	var config admissionv1.MutatingWebhookConfiguration
	if err := c.Get(context.Background(), types.NamespacedName{Name: configuration}, &config); err != nil {
		t.Fatal(err)
	}
	config.Webhooks[0].ClientConfig.CABundle = nil
	if err := c.Update(context.Background(), &config); err != nil {
		t.Fatal(err)
	}
	ensure(t, m, now)
	wantTrusted(t, c, m, now)
}

func TestCertificateIsRenewedInTime(t *testing.T) {
	c, now := cluster(), time.Now()
	m := replica(c)
	ensure(t, m, now)
	before := string(bundle(t, c))
	later := now.Add(validFor - renewBefore + time.Hour)
	ensure(t, m, later)
	if string(bundle(t, c)) == before {
		t.Fatal("not renewed")
	}
	wantTrusted(t, c, m, later)
}
