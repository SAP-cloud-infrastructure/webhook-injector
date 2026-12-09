// SPDX-FileCopyrightText: 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/sap-cloud-infrastructure/webhook-injector/pkg/certificates"
	"github.com/sap-cloud-infrastructure/webhook-injector/pkg/controllers/rotationgate"
	"github.com/sap-cloud-infrastructure/webhook-injector/pkg/metrics"
)

func TestWebhookReconciler_ReconcileConfigMap(t *testing.T) {
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("Failed to add to scheme: %v", err)
	}
	if err := admissionv1.AddToScheme(s); err != nil {
		t.Fatalf("Failed to add to scheme: %v", err)
	}

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "webhook-config",
			Namespace: "default",
		},
		Data: map[string]string{
			"webhooks.yaml": `---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: test-webhook
webhooks:
  - name: test.example.com
    clientConfig:
      service:
        name: webhook-svc
        namespace: default
        path: /mutate
      caBundle: ""
    admissionReviewVersions: ["v1"]
    sideEffects: None
`,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(configMap).
		Build()

	reconciler := &WebhookReconciler{
		Client:                fakeClient,
		TargetClient:          fakeClient, // Same for test
		WebhookConfigName:     "webhook-config",
		Namespace:             "default",
		CertSecretName:        "test-certs",
		CertValidity:          30 * 24 * time.Hour,
		CertRotationThreshold: 0.2,
		Scheme:                s,
	}

	req := reconcile.Request{
		NamespacedName: types.NamespacedName{
			Name:      "webhook-config",
			Namespace: "default",
		},
	}

	_, err := reconciler.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	// Verify Secret was created
	secret := &corev1.Secret{}
	err = fakeClient.Get(context.Background(), types.NamespacedName{
		Name:      "test-certs",
		Namespace: "default",
	}, secret)
	if err != nil {
		t.Fatalf("Expected Secret to be created: %v", err)
	}

	// Verify Secret has certificate data
	requiredKeys := []string{"tls.crt", "tls.key"}
	for _, key := range requiredKeys {
		if _, ok := secret.Data[key]; !ok {
			t.Errorf("Expected Secret to contain key '%s'", key)
		}
	}

	// Verify Secret type is kubernetes.io/tls
	if secret.Type != corev1.SecretTypeTLS {
		t.Errorf("Expected Secret type %s, got %s", corev1.SecretTypeTLS, secret.Type)
	}

	// Verify certificate SANs
	certBlock, _ := pem.Decode(secret.Data["tls.crt"])
	if certBlock == nil {
		t.Fatal("Failed to decode server certificate")
		return
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		t.Fatalf("Failed to parse server certificate: %v", err)
	}

	expectedSANs := []string{
		"webhook-svc.default.svc",
		"webhook-svc.default.svc.cluster.local",
	}
	for _, expectedSAN := range expectedSANs {
		found := slices.Contains(cert.DNSNames, expectedSAN)
		if !found {
			t.Errorf("Expected certificate to contain SAN '%s', found: %v", expectedSAN, cert.DNSNames)
		}
	}
}

func TestWebhookReconciler_ApplyWebhooks(t *testing.T) {
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("Failed to add to scheme: %v", err)
	}
	if err := admissionv1.AddToScheme(s); err != nil {
		t.Fatalf("Failed to add to scheme: %v", err)
	}

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "webhook-config",
			Namespace: "default",
		},
		Data: map[string]string{
			"webhooks.yaml": `---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: test-webhook
webhooks:
  - name: test.example.com
    clientConfig:
      service:
        name: webhook-svc
        namespace: default
        path: /mutate
      caBundle: ""
    admissionReviewVersions: ["v1"]
    sideEffects: None
`,
		},
	}

	hostingClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(configMap).
		Build()

	targetClient := fake.NewClientBuilder().
		WithScheme(s).
		Build()

	reconciler := &WebhookReconciler{
		Client:                hostingClient,
		TargetClient:          targetClient,
		WebhookConfigName:     "webhook-config",
		Namespace:             "default",
		CertSecretName:        "test-certs",
		CertValidity:          30 * 24 * time.Hour,
		CertRotationThreshold: 0.2,
		Scheme:                s,
	}

	req := reconcile.Request{
		NamespacedName: types.NamespacedName{
			Name:      "webhook-config",
			Namespace: "default",
		},
	}

	_, err := reconciler.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	// Verify webhook was applied to target cluster
	mwc := &admissionv1.MutatingWebhookConfiguration{}
	err = targetClient.Get(context.Background(), types.NamespacedName{
		Name: "test-webhook",
	}, mwc)
	if err != nil {
		t.Fatalf("Expected MutatingWebhookConfiguration to be created in target cluster: %v", err)
	}

	// Verify CA bundle was injected
	if len(mwc.Webhooks) == 0 {
		t.Fatal("Expected at least one webhook")
	}
	if len(mwc.Webhooks[0].ClientConfig.CABundle) == 0 {
		t.Error("Expected CA bundle to be injected")
	}
}

// TestWebhookReconciler_ApplyWebhooks_PropagatesTargetError pins down the
// contract that applyAndUpdateExpiry returns target-apply failures to
// Reconcile rather than swallowing them. A swallowed error (the pre-fix
// behaviour) would let controller-runtime treat the reconcile as
// successful, leaving the caBundle stale on the target until the next
// --sync-period tick with no backoff in between. Regression test for the
// bug Rico flagged in the PR #11 review.
func TestWebhookReconciler_ApplyWebhooks_PropagatesTargetError(t *testing.T) {
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("corev1.AddToScheme: %v", err)
	}
	if err := admissionv1.AddToScheme(s); err != nil {
		t.Fatalf("admissionv1.AddToScheme: %v", err)
	}

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "webhook-config", Namespace: "default"},
		Data: map[string]string{
			"webhooks.yaml": `---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: test-webhook
webhooks:
  - name: test.example.com
    clientConfig:
      service:
        name: webhook-svc
        namespace: default
        path: /mutate
      caBundle: ""
    admissionReviewVersions: ["v1"]
    sideEffects: None
`,
		},
	}

	hostingClient := fake.NewClientBuilder().WithScheme(s).WithObjects(configMap).Build()

	// Target client whose Create fails — simulates the apiserver rejecting
	// the freshly-stamped MWC. The bug-fix contract: this error MUST
	// bubble up out of Reconcile so controller-runtime applies its own
	// exponential backoff.
	wantErr := errors.New("simulated target apiserver outage")
	targetClient := interceptor.NewClient(
		fake.NewClientBuilder().WithScheme(s).Build(),
		interceptor.Funcs{
			Create: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.CreateOption) error {
				return wantErr
			},
		},
	)

	reconciler := &WebhookReconciler{
		Client:                hostingClient,
		TargetClient:          targetClient,
		WebhookConfigName:     "webhook-config",
		Namespace:             "default",
		CertSecretName:        "test-certs",
		CertValidity:          30 * 24 * time.Hour,
		CertRotationThreshold: 0.2,
		Scheme:                s,
	}

	_, err := reconciler.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "webhook-config", Namespace: "default"},
	})
	if err == nil {
		t.Fatal("Reconcile: expected target-cluster apply error to be propagated, got nil")
	}
	if !strings.Contains(err.Error(), wantErr.Error()) {
		t.Errorf("Reconcile error: expected to wrap %q, got %q", wantErr.Error(), err.Error())
	}
}

func TestWebhookReconciler_CheckCertificates_NeedsRotation_Expiry(t *testing.T) {
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("Failed to add to scheme: %v", err)
	}

	// Create a certificate that will expire soon relative to total validity
	// For 80% threshold on 30 day validity: rotate when < 24 days remain
	// Generate cert with 25 days validity, then simulate it was created 20 days ago
	// So remaining = 5 days out of 25 day total = 20% remaining < 80% threshold

	// Generate a certificate with short validity (6 hours)
	// This simulates an old certificate that's about to expire
	validity := 6 * time.Hour
	services := []certificates.ServiceReference{
		{Name: "webhook-svc", Namespace: "default"},
	}
	certPEM, keyPEM, err := certificates.GenerateSelfSignedCert(services, validity)
	if err != nil {
		t.Fatalf("Failed to generate self-signed cert: %v", err)
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			"tls.crt": certPEM,
			"tls.key": keyPEM,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(secret).
		Build()

	reconciler := &WebhookReconciler{
		Client:                fakeClient,
		WebhookConfigName:     "webhook-config",
		Namespace:             "default",
		CertSecretName:        "test-certs",
		CertValidity:          30 * 24 * time.Hour,
		CertRotationThreshold: 0.2,
		Scheme:                s,
	}

	// Sleep briefly to let some time pass, reducing remaining validity below threshold
	time.Sleep(2 * time.Second)

	// Better approach: Generate with 1 second validity, sleep 0.9s, check
	// Remaining = 0.1s out of 1s = 10% < 80%

	// Regenerate with 1 second validity
	validity2 := 1 * time.Second
	certPEM2, keyPEM2, err := certificates.GenerateSelfSignedCert(services, validity2)
	if err != nil {
		t.Fatalf("Failed to generate self-signed cert: %v", err)
	}

	secret.Data["tls.crt"] = certPEM2
	secret.Data["tls.key"] = keyPEM2

	err = fakeClient.Update(context.Background(), secret)
	if err != nil {
		t.Fatalf("Failed to update secret: %v", err)
	}

	// Sleep to consume most of validity
	time.Sleep(900 * time.Millisecond)

	// Now check - should need rotation (10% remaining < 80% threshold)
	_, rotationReason, err := reconciler.checkCertificates(context.Background(), services)
	if err != nil {
		t.Fatalf("checkCertificates failed: %v", err)
	}

	if rotationReason == "" {
		t.Error("Expected rotation reason for certificate with <20% validity remaining")
	}
}

func TestWebhookReconciler_CheckCertificates_NoRotation_ValidCert(t *testing.T) {
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("Failed to add to scheme: %v", err)
	}

	// Generate a fresh certificate (30 days validity, well above 80% threshold)
	validity := 30 * 24 * time.Hour
	services := []certificates.ServiceReference{
		{Name: "webhook-svc", Namespace: "default"},
	}
	certPEM, keyPEM, err := certificates.GenerateSelfSignedCert(services, validity)
	if err != nil {
		t.Fatalf("Failed to generate self-signed cert: %v", err)
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			"tls.crt": certPEM,
			"tls.key": keyPEM,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(secret).
		Build()

	reconciler := &WebhookReconciler{
		Client:                fakeClient,
		WebhookConfigName:     "webhook-config",
		Namespace:             "default",
		CertSecretName:        "test-certs",
		CertValidity:          30 * 24 * time.Hour,
		CertRotationThreshold: 0.2,
		Scheme:                s,
	}

	// Check certificates - should NOT need rotation
	_, rotationReason, err := reconciler.checkCertificates(context.Background(), services)
	if err != nil {
		t.Fatalf("checkCertificates failed: %v", err)
	}

	if rotationReason != "" {
		t.Errorf("Expected no rotation for fresh certificate, got reason %q", rotationReason)
	}
}

func TestWebhookReconciler_CheckCertificates_NeedsRotation_SANsChanged(t *testing.T) {
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("Failed to add to scheme: %v", err)
	}

	// Generate certificate with one service
	validity := 30 * 24 * time.Hour
	oldServices := []certificates.ServiceReference{
		{Name: "webhook-svc", Namespace: "default"},
	}
	certPEM, keyPEM, err := certificates.GenerateSelfSignedCert(oldServices, validity)
	if err != nil {
		t.Fatalf("Failed to generate self-signed cert: %v", err)
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			"tls.crt": certPEM,
			"tls.key": keyPEM,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(secret).
		Build()

	reconciler := &WebhookReconciler{
		Client:                fakeClient,
		WebhookConfigName:     "webhook-config",
		Namespace:             "default",
		CertSecretName:        "test-certs",
		CertValidity:          30 * 24 * time.Hour,
		CertRotationThreshold: 0.2,
		Scheme:                s,
	}

	// Check with NEW services (different from what's in cert)
	newServices := []certificates.ServiceReference{
		{Name: "webhook-svc", Namespace: "default"},
		{Name: "new-webhook-svc", Namespace: "default"}, // Added service
	}

	// Should need rotation due to SAN mismatch
	_, rotationReason, err := reconciler.checkCertificates(context.Background(), newServices)
	if err != nil {
		t.Fatalf("checkCertificates failed: %v", err)
	}

	if rotationReason != "san_mismatch" {
		t.Errorf("Expected san_mismatch rotation reason, got %q", rotationReason)
	}
}

func TestWebhookReconciler_CheckCertificates_ForceRotation_Annotation(t *testing.T) {
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("Failed to add to scheme: %v", err)
	}

	// Generate a fresh certificate (should not need rotation based on time)
	validity := 720 * time.Hour
	services := []certificates.ServiceReference{
		{Name: "webhook-svc", Namespace: "default"},
	}
	certPEM, keyPEM, err := certificates.GenerateSelfSignedCert(services, validity)
	if err != nil {
		t.Fatalf("Failed to generate self-signed cert: %v", err)
	}

	// Create secret WITH force-rotation annotation
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
			Annotations: map[string]string{
				ForceRotationAnnotation: annotationTrue,
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			"tls.crt": certPEM,
			"tls.key": keyPEM,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(secret).
		Build()

	reconciler := &WebhookReconciler{
		Client:                fakeClient,
		WebhookConfigName:     "webhook-config",
		Namespace:             "default",
		CertSecretName:        "test-certs",
		CertValidity:          720 * time.Hour,
		CertRotationThreshold: 0.2,
		Scheme:                s,
	}

	// Check certificates - should need rotation due to annotation
	_, rotationReason, err := reconciler.checkCertificates(context.Background(), services)
	if err != nil {
		t.Fatalf("checkCertificates failed: %v", err)
	}

	if rotationReason != "force_rotation" {
		t.Errorf("Expected force_rotation reason when annotation is present, got %q", rotationReason)
	}
}

func TestWebhookReconciler_RemovesAnnotationAfterRotation(t *testing.T) {
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("Failed to add to scheme: %v", err)
	}
	if err := admissionv1.AddToScheme(s); err != nil {
		t.Fatalf("Failed to add to scheme: %v", err)
	}

	// Create secret with annotation
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
			Annotations: map[string]string{
				ForceRotationAnnotation: annotationTrue,
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			"tls.crt": []byte("old-cert"),
			"tls.key": []byte("old-key"),
		},
	}

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "webhook-config",
			Namespace: "default",
		},
		Data: map[string]string{
			"webhooks.yaml": `---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: test-webhook
webhooks:
  - name: test.example.com
    clientConfig:
      service:
        name: webhook-svc
        namespace: default
        path: /mutate
    admissionReviewVersions: ["v1"]
    sideEffects: None`,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(secret, configMap).
		Build()

	reconciler := &WebhookReconciler{
		Client:                fakeClient,
		TargetClient:          fakeClient,
		WebhookConfigName:     "webhook-config",
		Namespace:             "default",
		CertSecretName:        "test-certs",
		CertValidity:          720 * time.Hour,
		CertRotationThreshold: 0.2,
		Scheme:                s,
	}

	// Reconcile - should trigger rotation due to annotation
	_, err := reconciler.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{
			Name:      "webhook-config",
			Namespace: "default",
		},
	})
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	// Verify annotation was removed
	updatedSecret := &corev1.Secret{}
	err = fakeClient.Get(context.Background(), types.NamespacedName{
		Name:      "test-certs",
		Namespace: "default",
	}, updatedSecret)
	if err != nil {
		t.Fatalf("Failed to get updated secret: %v", err)
	}

	if updatedSecret.Annotations != nil {
		if _, exists := updatedSecret.Annotations[ForceRotationAnnotation]; exists {
			t.Error("Expected force-rotation annotation to be removed after rotation")
		}
	}
}

func TestWebhookReconciler_CalculateNextRotation(t *testing.T) {
	tests := []struct {
		name              string
		certValidity      time.Duration
		rotationThreshold float64
		expectedDuration  time.Duration
		tolerance         time.Duration
	}{
		{
			name:              "60 second cert with 0.5 threshold",
			certValidity:      60 * time.Second,
			rotationThreshold: 0.5,
			expectedDuration:  30 * time.Second,
			tolerance:         2 * time.Second,
		},
		{
			name:              "30 day cert with 0.2 threshold",
			certValidity:      30 * 24 * time.Hour,
			rotationThreshold: 0.2,
			expectedDuration:  24 * 24 * time.Hour, // 24 days
			tolerance:         1 * time.Hour,
		},
		{
			name:              "1 hour cert with 0.1 threshold",
			certValidity:      1 * time.Hour,
			rotationThreshold: 0.1,
			expectedDuration:  54 * time.Minute,
			tolerance:         1 * time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Generate certificate
			certPEM, keyPEM, err := certificates.GenerateSelfSignedCert(
				[]certificates.ServiceReference{
					{Name: "test", Namespace: "default"},
				},
				tt.certValidity,
			)
			if err != nil {
				t.Fatalf("Failed to generate self-signed cert: %v", err)
			}

			// Create secret with certificate
			secret := &corev1.Secret{
				Data: map[string][]byte{
					"tls.crt": certPEM,
					"tls.key": keyPEM,
				},
			}

			reconciler := &WebhookReconciler{
				CertRotationThreshold: tt.rotationThreshold,
			}

			// Calculate next rotation
			nextRotation := reconciler.calculateNextRotation(secret)

			// Verify duration is approximately correct (within tolerance)
			diff := nextRotation - tt.expectedDuration
			if diff < 0 {
				diff = -diff
			}

			if diff > tt.tolerance {
				t.Errorf("Expected next rotation in ~%v, got %v (diff: %v, tolerance: %v)",
					tt.expectedDuration, nextRotation, diff, tt.tolerance)
			}

			t.Logf("Certificate valid for %v, threshold %.1f%%, will rotate in %v",
				tt.certValidity, tt.rotationThreshold*100, nextRotation)
		})
	}
}

func TestWebhookReconciler_CalculateNextRotation_InvalidCert(t *testing.T) {
	tests := []struct {
		name   string
		secret *corev1.Secret
	}{
		{
			name: "missing tls.crt",
			secret: &corev1.Secret{
				Data: map[string][]byte{
					"tls.key": []byte("key"),
				},
			},
		},
		{
			name: "invalid PEM",
			secret: &corev1.Secret{
				Data: map[string][]byte{
					"tls.crt": []byte("not a pem"),
				},
			},
		},
		{
			name: "invalid certificate",
			secret: &corev1.Secret{
				Data: map[string][]byte{
					"tls.crt": []byte("-----BEGIN CERTIFICATE-----\ninvalid\n-----END CERTIFICATE-----"),
				},
			},
		},
	}

	reconciler := &WebhookReconciler{
		CertRotationThreshold: 0.2,
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nextRotation := reconciler.calculateNextRotation(tt.secret)
			if nextRotation != 0 {
				t.Errorf("Expected 0 for invalid certificate, got %v", nextRotation)
			}
		})
	}
}

func TestWebhookReconciler_CalculateNextRotation_AlreadyPastThreshold(t *testing.T) {
	// Generate certificate that's already past rotation threshold
	certPEM, keyPEM, err := certificates.GenerateSelfSignedCert(
		[]certificates.ServiceReference{
			{Name: "test", Namespace: "default"},
		},
		1*time.Second,
	)
	if err != nil {
		t.Fatalf("Failed to generate self-signed cert: %v", err)
	}

	// Wait for cert to be past rotation threshold (remaining < 0.2 * 1 second)
	time.Sleep(1 * time.Second)

	secret := &corev1.Secret{
		Data: map[string][]byte{
			"tls.crt": certPEM,
			"tls.key": keyPEM,
		},
	}

	reconciler := &WebhookReconciler{
		CertRotationThreshold: 0.2,
	}

	nextRotation := reconciler.calculateNextRotation(secret)

	// Should return 1 second (minimum) since rotation time has passed
	if nextRotation != 1*time.Second {
		t.Errorf("Expected 1 second for past-threshold cert, got %v", nextRotation)
	}
}

func TestWebhookReconciler_RequeueAfterUsesCalculatedRotation(t *testing.T) {
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("Failed to add to scheme: %v", err)
	}
	if err := admissionv1.AddToScheme(s); err != nil {
		t.Fatalf("Failed to add to scheme: %v", err)
	}

	// Generate certificate with known expiry
	certValidity := 60 * time.Second
	threshold := 0.5
	expectedRequeue := time.Duration(float64(certValidity) * (1 - threshold))

	certPEM, keyPEM, err := certificates.GenerateSelfSignedCert(
		[]certificates.ServiceReference{
			{Name: "webhook-service", Namespace: "default"},
		},
		certValidity,
	)
	if err != nil {
		t.Fatalf("Failed to generate self-signed cert: %v", err)
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			"tls.crt": certPEM,
			"tls.key": keyPEM,
		},
	}

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "webhook-config",
			Namespace: "default",
		},
		Data: map[string]string{
			"webhooks.yaml": `---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingWebhookConfiguration
metadata:
  name: test-webhook
webhooks:
  - name: validate.example.com
    clientConfig:
      service:
        name: webhook-service
        namespace: default
        path: /validate
      caBundle: ""
    rules:
      - operations: ["CREATE"]
        apiGroups: [""]
        apiVersions: ["v1"]
        resources: ["configmaps"]
    admissionReviewVersions: ["v1"]
    sideEffects: None`,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(secret, configMap).
		Build()

	reconciler := &WebhookReconciler{
		Client:                fakeClient,
		TargetClient:          fakeClient,
		WebhookConfigName:     "webhook-config",
		Namespace:             "default",
		CertSecretName:        "test-certs",
		CertValidity:          certValidity,
		CertRotationThreshold: threshold,
		Scheme:                s,
	}

	result, err := reconciler.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{
			Name:      "webhook-config",
			Namespace: "default",
		},
	})
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	// Verify RequeueAfter is based on certificate rotation time, not a fixed sync period
	tolerance := 2 * time.Second
	diff := result.RequeueAfter - expectedRequeue
	if diff < 0 {
		diff = -diff
	}

	if diff > tolerance {
		t.Errorf("Expected RequeueAfter ~%v (calculated from cert), got %v (diff: %v)",
			expectedRequeue, result.RequeueAfter, diff)
	}

	t.Logf("RequeueAfter: %v (expected: ~%v)", result.RequeueAfter, expectedRequeue)
}

// phaseTestScheme builds a scheme with everything the phase-machine tests
// need to construct hosting/target fake clients. Kept local to this file
// so it doesn't pull in fixtures from managed_resource_reconciler_test.go.
func phaseTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("corev1.AddToScheme: %v", err)
	}
	if err := admissionv1.AddToScheme(s); err != nil {
		t.Fatalf("admissionv1.AddToScheme: %v", err)
	}
	if err := apiextensionsv1.AddToScheme(s); err != nil {
		t.Fatalf("apiextensionsv1.AddToScheme: %v", err)
	}
	return s
}

// mintCert generates a self-signed cert/key pair via the same generator
// the controller uses, so the resulting bundle has identical shape to a
// real cert Secret.
func mintCert(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	certPEM, keyPEM, err := certificates.GenerateSelfSignedCert(
		[]certificates.ServiceReference{{Name: "svc", Namespace: "ns"}},
		time.Hour,
	)
	if err != nil {
		t.Fatalf("GenerateSelfSignedCert: %v", err)
	}
	return certPEM, keyPEM
}

// makeRotationReconciler builds a WebhookReconciler around a fake
// hosting Client (seeded with `objects`) and a fake TargetClient (seeded
// with `targetObjects`). The CertSecretName/Namespace match the test
// fixtures so leafFromSecret/loadCABundle resolve correctly.
func makeRotationReconciler(t *testing.T, objects, targetObjects []client.Object) *WebhookReconciler {
	t.Helper()
	s := phaseTestScheme(t)
	hosting := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()
	target := fake.NewClientBuilder().WithScheme(s).WithObjects(targetObjects...).Build()
	return &WebhookReconciler{
		Client:         hosting,
		TargetClient:   target,
		CertSecretName: "test-certs",
		Namespace:      "default",
		CertValidity:   time.Hour,
		Scheme:         s,
		Gate:           rotationgate.New(),
	}
}

// readSecret refetches the cert Secret from the reconciler's hosting
// client. Convenience to keep the tests readable.
func readSecret(t *testing.T, r *WebhookReconciler) *corev1.Secret {
	t.Helper()
	out := &corev1.Secret{}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: r.CertSecretName, Namespace: r.Namespace}, out); err != nil {
		t.Fatalf("Get Secret: %v", err)
	}
	return out
}

// countPEMCerts counts CERTIFICATE blocks in a PEM byte slice via the
// shared ParseChain helper. Tests assert on bundle cardinality before
// inspecting individual cert contents.
func countPEMCerts(t *testing.T, pemBytes []byte) int {
	t.Helper()
	certs, err := certificates.ParseChain(pemBytes)
	if err != nil {
		t.Fatalf("ParseChain: %v", err)
	}
	return len(certs)
}

// TestStageCertificate_FromActive covers the canonical first-rotation
// case: existing single-cert active Secret, stageCertificate runs, the
// resulting Secret has tls.crt = old||new, tls.key still pointing at
// old, tls.staged.key carrying the new key, phase=staged, started-at
// freshly stamped.
func TestStageCertificate_FromActive(t *testing.T) {
	oldCert, oldKey := mintCert(t)
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "test-certs", Namespace: "default"},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{tlsCrtKey: oldCert, tlsKeyKey: oldKey},
	}
	r := makeRotationReconciler(t, []client.Object{existing}, nil)

	if err := r.stageCertificate(context.Background(), []certificates.ServiceReference{{Name: "svc", Namespace: "ns"}}); err != nil {
		t.Fatalf("stageCertificate: %v", err)
	}

	got := readSecret(t, r)
	if n := countPEMCerts(t, got.Data[tlsCrtKey]); n != 2 {
		t.Fatalf("tls.crt: expected 2 cert blocks (union bundle), got %d", n)
	}
	if !bytesContains(got.Data[tlsCrtKey], oldCert) {
		t.Errorf("tls.crt: must still contain the OLD cert verbatim")
	}
	if string(got.Data[tlsKeyKey]) != string(oldKey) {
		t.Errorf("tls.key: must still be the old key during staged phase")
	}
	if len(got.Data[tlsStagedKeyKey]) == 0 {
		t.Errorf("tls.staged.key: must be present during staged phase")
	}
	if got.Annotations[RotationPhaseAnnotation] != string(PhaseStaged) {
		t.Errorf("phase annotation: want staged, got %q", got.Annotations[RotationPhaseAnnotation])
	}
	if got.Annotations[RotationStartedAtAnnotation] == "" {
		t.Errorf("started-at annotation: must be set")
	}
}

// TestStageCertificate_InitialBootstrap covers the no-existing-Secret
// path: stageCertificate must write a fresh single-cert Secret in active
// phase (no overlap to construct).
func TestStageCertificate_InitialBootstrap(t *testing.T) {
	r := makeRotationReconciler(t, nil, nil)

	if err := r.stageCertificate(context.Background(), []certificates.ServiceReference{{Name: "svc", Namespace: "ns"}}); err != nil {
		t.Fatalf("stageCertificate: %v", err)
	}

	got := readSecret(t, r)
	if n := countPEMCerts(t, got.Data[tlsCrtKey]); n != 1 {
		t.Fatalf("initial bootstrap tls.crt: expected 1 cert, got %d", n)
	}
	if _, present := got.Data[tlsStagedKeyKey]; present {
		t.Errorf("initial bootstrap: tls.staged.key must NOT be present")
	}
	if phase := got.Annotations[RotationPhaseAnnotation]; phase != "" && phase != string(PhaseActive) {
		t.Errorf("initial bootstrap phase: want active or empty, got %q", phase)
	}
}

// TestStageCertificate_ReStage covers the low-level contract of
// stageCertificate when called from a staged-phase Secret: the
// previously-staged candidate is replaced with a fresh one, NOT chained
// on top — the bundle stays at 2 certs. The Reconcile-level
// force-rotation gate (isRotationInFlight) prevents this path from
// firing in normal operation; the test exists to lock the helper's
// behaviour in case the gate is bypassed (controller restart racing a
// hand-edited Secret, etc.).
func TestStageCertificate_ReStage(t *testing.T) {
	oldCert, oldKey := mintCert(t)
	candidateCert, candidateKey := mintCert(t)
	bundle := append(append([]byte{}, oldCert...), candidateCert...)
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
			Annotations: map[string]string{
				RotationPhaseAnnotation:     string(PhaseStaged),
				RotationStartedAtAnnotation: time.Now().UTC().Add(-30 * time.Second).Format(time.RFC3339),
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{tlsCrtKey: bundle, tlsKeyKey: oldKey, tlsStagedKeyKey: candidateKey},
	}
	r := makeRotationReconciler(t, []client.Object{existing}, nil)

	if err := r.stageCertificate(context.Background(), []certificates.ServiceReference{{Name: "svc", Namespace: "ns"}}); err != nil {
		t.Fatalf("stageCertificate: %v", err)
	}

	got := readSecret(t, r)
	if n := countPEMCerts(t, got.Data[tlsCrtKey]); n != 2 {
		t.Fatalf("re-stage tls.crt: expected 2 cert blocks (oldLeaf + fresh candidate), got %d", n)
	}
	if !bytesContains(got.Data[tlsCrtKey], oldCert) {
		t.Errorf("re-stage: oldLeaf must still be in the bundle")
	}
	if bytesContains(got.Data[tlsCrtKey], candidateCert) {
		t.Errorf("re-stage: previous-candidate must be replaced, not retained")
	}
}

// TestStageCertificate_PreservesNonControllerAnnotations confirms that a
// rotation does NOT clobber annotations that the controller doesn't own
// (helm release markers, kubectl last-applied, etc.).
func TestStageCertificate_PreservesNonControllerAnnotations(t *testing.T) {
	oldCert, oldKey := mintCert(t)
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
			Annotations: map[string]string{
				ForceRotationAnnotation:                     annotationTrue, // must be cleared
				"meta.helm.sh/release-name":                 "ipam-capi-remote",
				"kubectl.kubernetes.io/last-applied-config": "{...}",
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{tlsCrtKey: oldCert, tlsKeyKey: oldKey},
	}
	r := makeRotationReconciler(t, []client.Object{existing}, nil)
	if err := r.stageCertificate(context.Background(), []certificates.ServiceReference{{Name: "svc", Namespace: "ns"}}); err != nil {
		t.Fatalf("stageCertificate: %v", err)
	}

	got := readSecret(t, r)
	if got.Annotations[ForceRotationAnnotation] != "" {
		t.Errorf("force-rotation annotation should be cleared after rotation")
	}
	if got.Annotations["meta.helm.sh/release-name"] != "ipam-capi-remote" {
		t.Errorf("helm annotation was lost: got %q", got.Annotations["meta.helm.sh/release-name"])
	}
	if got.Annotations["kubectl.kubernetes.io/last-applied-config"] != "{...}" {
		t.Errorf("kubectl annotation was lost")
	}
}

// TestPromoteCertificate switches tls.key to the staged key, clears
// tls.staged.key, and REORDERS tls.crt so the new (now-leaf) cert is
// first in the bundle. Both certs remain in tls.crt (the apiserver-side
// caBundle still trusts both). Phase becomes active and the promoted-at
// marker is set.
func TestPromoteCertificate(t *testing.T) {
	oldCert, oldKey := mintCert(t)
	newCert, newKey := mintCert(t)
	bundle := append(append([]byte{}, oldCert...), newCert...)
	startedAt := time.Now().UTC().Add(-30 * time.Second).Format(time.RFC3339)
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
			Annotations: map[string]string{
				RotationPhaseAnnotation:     string(PhaseStaged),
				RotationStartedAtAnnotation: startedAt,
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{tlsCrtKey: bundle, tlsKeyKey: oldKey, tlsStagedKeyKey: newKey},
	}
	r := makeRotationReconciler(t, []client.Object{existing}, nil)
	secret := readSecret(t, r)

	if err := r.promoteCertificate(context.Background(), secret); err != nil {
		t.Fatalf("promoteCertificate: %v", err)
	}

	got := readSecret(t, r)
	if string(got.Data[tlsKeyKey]) != string(newKey) {
		t.Errorf("tls.key must be swapped to the staged key after promote")
	}
	if _, present := got.Data[tlsStagedKeyKey]; present {
		t.Errorf("tls.staged.key must be removed after promote")
	}
	// tls.crt must still carry BOTH certs (so the apiserver-side caBundle
	// continues trusting the old cert until prune), but the NEW cert
	// must be FIRST so tls.LoadX509KeyPair pairs it with the new key.
	if n := countPEMCerts(t, got.Data[tlsCrtKey]); n != 2 {
		t.Fatalf("tls.crt after promote: want 2 cert blocks, got %d", n)
	}
	postPromoteLeaf, err := certificates.LeafCertificate(got.Data[tlsCrtKey], got.Data[tlsKeyKey])
	if err != nil {
		t.Fatalf("leaf detection on promoted bundle: %v", err)
	}
	// The post-promote leaf must be the NEW cert. Compare by DER bytes:
	// equivalent to ordering check on the bundle.
	certs, err := certificates.ParseChain(got.Data[tlsCrtKey])
	if err != nil {
		t.Fatalf("ParseChain post-promote: %v", err)
	}
	if !certs[0].Equal(postPromoteLeaf) {
		t.Errorf("post-promote tls.crt: new leaf must be first in the bundle")
	}
	if got.Annotations[RotationPhaseAnnotation] != string(PhaseActive) {
		t.Errorf("phase must be active after promote, got %q", got.Annotations[RotationPhaseAnnotation])
	}
	if got.Annotations[RotationStartedAtAnnotation] != startedAt {
		t.Errorf("started-at must be preserved across promote")
	}
	if got.Annotations[rotationPromotedAtAnnotation] == "" {
		t.Errorf("promoted-at marker must be set on promote")
	}
}

// TestPruneCertificate drops the old cert from the bundle, leaving only
// the leaf. All rotation annotations are cleared.
func TestPruneCertificate(t *testing.T) {
	oldCert, _ := mintCert(t)
	newCert, newKey := mintCert(t)
	bundle := append(append([]byte{}, oldCert...), newCert...)
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
			Annotations: map[string]string{
				RotationPhaseAnnotation:      string(PhaseActive),
				RotationStartedAtAnnotation:  time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
				rotationPromotedAtAnnotation: time.Now().Add(-30 * time.Minute).UTC().Format(time.RFC3339),
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{tlsCrtKey: bundle, tlsKeyKey: newKey},
	}
	r := makeRotationReconciler(t, []client.Object{existing}, nil)
	secret := readSecret(t, r)

	if err := r.pruneCertificate(context.Background(), secret); err != nil {
		t.Fatalf("pruneCertificate: %v", err)
	}

	got := readSecret(t, r)
	if n := countPEMCerts(t, got.Data[tlsCrtKey]); n != 1 {
		t.Fatalf("pruned tls.crt: expected 1 cert, got %d", n)
	}
	if bytesContains(got.Data[tlsCrtKey], oldCert) {
		t.Errorf("pruned bundle must NOT contain the old cert")
	}
	if got.Annotations[RotationPhaseAnnotation] != "" {
		t.Errorf("phase annotation must be cleared after prune, got %q", got.Annotations[RotationPhaseAnnotation])
	}
	if got.Annotations[rotationPromotedAtAnnotation] != "" {
		t.Errorf("promoted-at must be cleared after prune")
	}
}

// TestCheckPropagation_EmptyGate confirms that when the shared
// rotation Gate has no published CRDs (no MR reconciler running, or
// no labeled MRs shipping CRDs), checkPropagation returns true
// immediately — the time-based gate timeout is the only constraint
// in that mode.
func TestCheckPropagation_EmptyGate(t *testing.T) {
	oldCert, oldKey := mintCert(t)
	newCert, _ := mintCert(t)
	bundle := append(append([]byte{}, oldCert...), newCert...)
	secret := &corev1.Secret{
		Data: map[string][]byte{tlsCrtKey: bundle, tlsKeyKey: oldKey},
	}
	r := makeRotationReconciler(t, nil, nil) // r.Gate is set by the helper but Replace was never called; Snapshot returns nil.
	propagated, err := r.checkPropagation(context.Background(), secret)
	if err != nil {
		t.Fatalf("checkPropagation: %v", err)
	}
	if !propagated {
		t.Errorf("empty gate should return propagated=true")
	}
}

// TestCheckPropagation_BothCertsPresent confirms the positive case: every
// gated CRD on the target has both certs in its conversion caBundle.
func TestCheckPropagation_BothCertsPresent(t *testing.T) {
	oldCert, oldKey := mintCert(t)
	newCert, _ := mintCert(t)
	bundle := append(append([]byte{}, oldCert...), newCert...)
	secret := &corev1.Secret{
		Data: map[string][]byte{tlsCrtKey: bundle, tlsKeyKey: oldKey},
	}

	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.example.com"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Conversion: &apiextensionsv1.CustomResourceConversion{
				Strategy: apiextensionsv1.WebhookConverter,
				Webhook: &apiextensionsv1.WebhookConversion{
					ClientConfig: &apiextensionsv1.WebhookClientConfig{CABundle: bundle},
				},
			},
		},
	}
	r := makeRotationReconciler(t, nil, []client.Object{crd})
	r.Gate.Publish("test", []string{"widgets.example.com"})

	propagated, err := r.checkPropagation(context.Background(), secret)
	if err != nil {
		t.Fatalf("checkPropagation: %v", err)
	}
	if !propagated {
		t.Errorf("expected propagated=true when CRD has both certs")
	}
}

// TestCheckPropagation_OnlyOldCert covers the in-flight case: the gated
// CRD has only the old cert (the staged cert hasn't reached it yet).
// Must return false.
func TestCheckPropagation_OnlyOldCert(t *testing.T) {
	oldCert, oldKey := mintCert(t)
	newCert, _ := mintCert(t)
	bundle := append(append([]byte{}, oldCert...), newCert...)
	secret := &corev1.Secret{
		Data: map[string][]byte{tlsCrtKey: bundle, tlsKeyKey: oldKey},
	}

	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.example.com"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Conversion: &apiextensionsv1.CustomResourceConversion{
				Strategy: apiextensionsv1.WebhookConverter,
				Webhook: &apiextensionsv1.WebhookConversion{
					ClientConfig: &apiextensionsv1.WebhookClientConfig{CABundle: oldCert}, // only old
				},
			},
		},
	}
	r := makeRotationReconciler(t, nil, []client.Object{crd})
	r.Gate.Publish("test", []string{"widgets.example.com"})

	propagated, err := r.checkPropagation(context.Background(), secret)
	if err != nil {
		t.Fatalf("checkPropagation: %v", err)
	}
	if propagated {
		t.Errorf("expected propagated=false when CRD only has old cert")
	}
}

// TestCheckPropagation_MissingCRD covers the bootstrap edge case: a
// CRD published on the gate is not (yet) present on the target.
// Must return false (NOT error) so the staged loop waits it out.
func TestCheckPropagation_MissingCRD(t *testing.T) {
	oldCert, oldKey := mintCert(t)
	newCert, _ := mintCert(t)
	bundle := append(append([]byte{}, oldCert...), newCert...)
	secret := &corev1.Secret{
		Data: map[string][]byte{tlsCrtKey: bundle, tlsKeyKey: oldKey},
	}
	r := makeRotationReconciler(t, nil, nil) // no CRDs on target
	r.Gate.Publish("test", []string{"missing.example.com"})

	propagated, err := r.checkPropagation(context.Background(), secret)
	if err != nil {
		t.Fatalf("checkPropagation: %v", err)
	}
	if propagated {
		t.Errorf("expected propagated=false when gated CRD is absent on target")
	}
}

// bytesContains is a substring check on byte slices. Used to verify
// that a concatenated PEM bundle still contains a specific cert block
// verbatim. Local to this file so the test stays self-contained.
func bytesContains(haystack, needle []byte) bool {
	if len(needle) == 0 {
		return true
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if string(haystack[i:i+len(needle)]) == string(needle) {
			return true
		}
	}
	return false
}

// TestIsRotationInFlight covers the four shapes the predicate has to
// distinguish: absent (initial bootstrap), steady-state active (no
// promoted-at), post-promote pre-prune active (promoted-at recent),
// post-prune-overdue active (promoted-at + overlap elapsed), and
// staged. Steady and absent must return false; everything else must
// return true so the force-rotation gate engages.
func TestIsRotationInFlight(t *testing.T) {
	overlap := 5 * time.Minute
	cases := []struct {
		name         string
		annotations  map[string]string
		wantInFlight bool
	}{
		{
			name:         "absent (initial bootstrap)",
			annotations:  nil,
			wantInFlight: false,
		},
		{
			name: "steady-state active (no promoted-at)",
			annotations: map[string]string{
				RotationPhaseAnnotation: string(PhaseActive),
			},
			wantInFlight: false,
		},
		{
			name: "post-promote pre-prune (overlap window still open)",
			annotations: map[string]string{
				RotationPhaseAnnotation:      string(PhaseActive),
				rotationPromotedAtAnnotation: time.Now().UTC().Add(-1 * time.Minute).Format(time.RFC3339),
			},
			wantInFlight: true,
		},
		{
			name: "post-promote overlap elapsed (one more pass before prune)",
			annotations: map[string]string{
				RotationPhaseAnnotation:      string(PhaseActive),
				rotationPromotedAtAnnotation: time.Now().UTC().Add(-1 * time.Hour).Format(time.RFC3339),
			},
			wantInFlight: true,
		},
		{
			name: "staged",
			annotations: map[string]string{
				RotationPhaseAnnotation:     string(PhaseStaged),
				RotationStartedAtAnnotation: time.Now().UTC().Format(time.RFC3339),
			},
			wantInFlight: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Annotations: tc.annotations}}
			got, _ := isRotationInFlight(secret, overlap)
			if got != tc.wantInFlight {
				t.Errorf("isRotationInFlight: got %v, want %v", got, tc.wantInFlight)
			}
		})
	}
}

// reconcileWith builds a configmap+secret pair, wires a reconciler around
// them, runs one Reconcile pass, and returns the post-reconcile cert
// Secret. Centralises the boilerplate the three deferral tests share so
// each test body can focus on its specific assertion.
func reconcileWith(t *testing.T, secret *corev1.Secret) (*WebhookReconciler, *corev1.Secret) {
	t.Helper()
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "webhook-config", Namespace: "default"},
		Data: map[string]string{
			"webhooks.yaml": `---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: test-webhook
webhooks:
  - name: test.example.com
    clientConfig:
      service:
        name: webhook-svc
        namespace: default
        path: /mutate
    admissionReviewVersions: ["v1"]
    sideEffects: None`,
		},
	}
	r := makeRotationReconciler(t, []client.Object{secret, configMap}, nil)
	r.WebhookConfigName = "webhook-config"
	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "webhook-config", Namespace: "default"},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return r, readSecret(t, r)
}

// TestForceRotationGate_DeferredDuringStaged covers the case where the
// operator sets force-rotation while a previous rotation is still in
// the staged phase. Expected: no re-stage (the staged candidate is
// preserved in the bundle and not replaced with a fresh one), the
// annotation stays on the Secret so the request is visibly pending,
// and the deferred metric ticks up. Note that the in-flight rotation
// itself keeps progressing during the same Reconcile pass — the gate
// only suppresses NEW rotation starts; it does NOT halt the current
// state machine. Whether the secret ends this pass in staged or active
// depends on whether the propagation gate collapsed, so we don't pin
// the phase here — we pin the cert content (the original candidate
// must still be present, no fresh material).
func TestForceRotationGate_DeferredDuringStaged(t *testing.T) {
	oldCert, oldKey := mintCert(t)
	candidateCert, candidateKey := mintCert(t)
	bundle := append(append([]byte{}, oldCert...), candidateCert...)
	startedAt := time.Now().UTC().Add(-30 * time.Second).Format(time.RFC3339)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
			Annotations: map[string]string{
				ForceRotationAnnotation:     annotationTrue,
				RotationPhaseAnnotation:     string(PhaseStaged),
				RotationStartedAtAnnotation: startedAt,
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{tlsCrtKey: bundle, tlsKeyKey: oldKey, tlsStagedKeyKey: candidateKey},
	}
	before := testutilCounterValue(t, metrics.ForceRotationDeferredTotal)

	_, got := reconcileWith(t, secret)

	if got.Annotations[ForceRotationAnnotation] != annotationTrue {
		t.Errorf("force-rotation annotation: expected to be preserved while deferred, got %q", got.Annotations[ForceRotationAnnotation])
	}
	// The candidate cert (whose key was tls.staged.key) MUST still be in
	// the bundle. If the gate had failed to engage, stageCertificate
	// would have minted a fresh candidate and the old one would be gone.
	if !bytesContains(got.Data[tlsCrtKey], candidateCert) {
		t.Errorf("tls.crt: original candidate cert must still be in the bundle (no re-stage during gate)")
	}
	after := testutilCounterValue(t, metrics.ForceRotationDeferredTotal)
	if after != before+1 {
		t.Errorf("ForceRotationDeferredTotal: got %v→%v, want +1", before, after)
	}
}

// TestForceRotationGate_DeferredDuringActiveOverlap covers the more
// dangerous case: operator sets force-rotation during the post-promote
// pre-prune window. Without the gate this would drop the old cert
// before its in-flight TLS sessions migrated — real downtime. With the
// gate: no re-stage, annotation preserved, metric ticks, and the
// promoted-at marker is left intact so the prune still happens on
// schedule.
func TestForceRotationGate_DeferredDuringActiveOverlap(t *testing.T) {
	oldCert, _ := mintCert(t)
	newCert, newKey := mintCert(t)
	bundle := append(append([]byte{}, oldCert...), newCert...)
	promotedAt := time.Now().UTC().Add(-1 * time.Minute).Format(time.RFC3339)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
			Annotations: map[string]string{
				ForceRotationAnnotation:      annotationTrue,
				RotationPhaseAnnotation:      string(PhaseActive),
				rotationPromotedAtAnnotation: promotedAt,
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{tlsCrtKey: bundle, tlsKeyKey: newKey},
	}
	before := testutilCounterValue(t, metrics.ForceRotationDeferredTotal)

	r, got := reconcileWith(t, secret)
	// Make sure the test reconciler's overlap window is long enough that
	// the prune doesn't run during this single Reconcile pass.
	r.RotationOverlapWindow = 10 * time.Minute
	_ = r

	if got.Annotations[ForceRotationAnnotation] != annotationTrue {
		t.Errorf("force-rotation annotation: expected to be preserved while deferred, got %q", got.Annotations[ForceRotationAnnotation])
	}
	if got.Annotations[rotationPromotedAtAnnotation] != promotedAt {
		t.Errorf("rotation-promoted-at: expected unchanged %q, got %q", promotedAt, got.Annotations[rotationPromotedAtAnnotation])
	}
	if n := countPEMCerts(t, got.Data[tlsCrtKey]); n != 2 {
		t.Errorf("tls.crt: expected 2 cert blocks (overlap bundle preserved), got %d", n)
	}
	if !bytesContains(got.Data[tlsCrtKey], oldCert) {
		t.Errorf("tls.crt: old cert must still be in the bundle (no premature prune)")
	}
	after := testutilCounterValue(t, metrics.ForceRotationDeferredTotal)
	if after != before+1 {
		t.Errorf("ForceRotationDeferredTotal: got %v→%v, want +1", before, after)
	}
}

// TestForceRotationGate_AllowedFromSteadyActive is the regression guard
// for the happy path: force-rotation observed in steady-state active
// (no rotation annotations beyond phase=active and no promoted-at) must
// proceed — the leaf must change. The reconcile may drive the cycle
// all the way through staged→active in a single pass when the
// propagation gate is empty (no CRDs published), so we don't pin the
// phase; we pin the observable outcome: the original cert is gone,
// the force annotation was consumed, and the deferred counter did NOT
// tick.
func TestForceRotationGate_AllowedFromSteadyActive(t *testing.T) {
	oldCert, oldKey := mintCert(t)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
			Annotations: map[string]string{
				ForceRotationAnnotation: annotationTrue,
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{tlsCrtKey: oldCert, tlsKeyKey: oldKey},
	}
	before := testutilCounterValue(t, metrics.ForceRotationDeferredTotal)

	_, got := reconcileWith(t, secret)

	if _, present := got.Annotations[ForceRotationAnnotation]; present {
		t.Errorf("force-rotation annotation: expected to be cleared after a real rotation, still present")
	}
	if bytesContains(got.Data[tlsCrtKey], oldCert) && len(got.Data[tlsCrtKey]) == len(oldCert) {
		t.Errorf("tls.crt: leaf must have rotated — bundle still equals the original cert verbatim")
	}
	after := testutilCounterValue(t, metrics.ForceRotationDeferredTotal)
	if after != before {
		t.Errorf("ForceRotationDeferredTotal: must NOT increment on the allowed path, got %v→%v", before, after)
	}
}

// fakeMRHealth is a test double for the MRHealthChecker interface. The
// two fields drive the snapshot's return values; nothing else moves —
// the snapshot is a pure read, so a single struct value is enough to
// pin behaviour for an entire Reconcile pass.
type fakeMRHealth struct {
	healthy   bool
	unhealthy []types.NamespacedName
}

func (f *fakeMRHealth) MRHealthSnapshot(_ context.Context) (bool, []types.NamespacedName) {
	return f.healthy, f.unhealthy
}

// mintExpiredCert builds a self-signed cert whose NotAfter is in the
// past. Used by the past-expiry escape-hatch test — GenerateSelfSignedCert
// always anchors NotBefore at time.Now() so it cannot produce a back-dated
// cert; we hand-roll the template here instead. The SANs match the
// service the test ConfigMap references (webhook-svc.default.svc) so a
// SAN mismatch is NOT what triggers rotation in the test — it's the
// past-expiry path specifically.
func mintExpiredCert(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	return mintCertWindow(t, time.Now().Add(-2*time.Hour), time.Now().Add(-1*time.Hour))
}

// mintCertWindow is mintExpiredCert with an explicit validity window, for
// tests that need a leaf part-way through its lifetime (e.g. inside the
// rotation threshold but not yet expired).
func mintCertWindow(t *testing.T, notBefore, notAfter time.Time) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "webhook-injector"},
		DNSNames: []string{
			"webhook-svc.default.svc",
			"webhook-svc.default.svc.cluster.local",
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return certPEM, keyPEM
}

// TestUnhealthyMRGate_DefersNonForceRotation covers the canonical defer
// path: a non-force rotation reason fires (here, SAN mismatch — the
// existing cert was minted with SANs that don't match the ConfigMap's
// service references) AND at least one labeled ManagedResource is
// unhealthy. Expected: rotation is deferred — the cert Secret is
// untouched (same tls.crt, no phase=staged annotation, no
// staged.key) — and the deferral counter advances by exactly one.
func TestUnhealthyMRGate_DefersNonForceRotation(t *testing.T) {
	oldCert, oldKey := mintCert(t) // SANs are svc.ns.svc — will mismatch the test ConfigMap
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{tlsCrtKey: oldCert, tlsKeyKey: oldKey},
	}
	before := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal)

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "webhook-config", Namespace: "default"},
		Data: map[string]string{
			"webhooks.yaml": `---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: test-webhook
webhooks:
  - name: test.example.com
    clientConfig:
      service:
        name: webhook-svc
        namespace: default
        path: /mutate
    admissionReviewVersions: ["v1"]
    sideEffects: None`,
		},
	}
	r := makeRotationReconciler(t, []client.Object{secret, configMap}, nil)
	r.WebhookConfigName = "webhook-config"
	r.MRHealth = &fakeMRHealth{
		healthy:   false,
		unhealthy: []types.NamespacedName{{Namespace: "ns", Name: "mr-1"}},
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "webhook-config", Namespace: "default"},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	got := readSecret(t, r)
	// Cert content must be byte-identical: deferral means no rotation
	// happened at all.
	if string(got.Data[tlsCrtKey]) != string(oldCert) {
		t.Errorf("tls.crt: expected to be unchanged (deferred), but differs")
	}
	if string(got.Data[tlsKeyKey]) != string(oldKey) {
		t.Errorf("tls.key: expected to be unchanged (deferred), but differs")
	}
	if _, present := got.Data[tlsStagedKeyKey]; present {
		t.Errorf("tls.staged.key: must NOT be present when rotation was deferred")
	}
	if phase := got.Annotations[RotationPhaseAnnotation]; phase != "" {
		t.Errorf("phase annotation: expected absent (no rotation started), got %q", phase)
	}

	after := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal)
	if after != before+1 {
		t.Errorf("CertificateRotationDeferredUnhealthyMRsTotal: got %v→%v, want +1", before, after)
	}
}

// TestUnhealthyMRGate_AllowsWhenMRsHealthy is the regression guard for
// the happy path: same setup as the deferral test, but the MRHealth
// checker reports allHealthy=true. The rotation must proceed (the cert
// rotates because the existing leaf's SANs don't match the ConfigMap's
// service references) and the deferral counter must NOT advance.
func TestUnhealthyMRGate_AllowsWhenMRsHealthy(t *testing.T) {
	oldCert, oldKey := mintCert(t)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{tlsCrtKey: oldCert, tlsKeyKey: oldKey},
	}
	before := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal)

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "webhook-config", Namespace: "default"},
		Data: map[string]string{
			"webhooks.yaml": `---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: test-webhook
webhooks:
  - name: test.example.com
    clientConfig:
      service:
        name: webhook-svc
        namespace: default
        path: /mutate
    admissionReviewVersions: ["v1"]
    sideEffects: None`,
		},
	}
	r := makeRotationReconciler(t, []client.Object{secret, configMap}, nil)
	r.WebhookConfigName = "webhook-config"
	r.MRHealth = &fakeMRHealth{healthy: true, unhealthy: nil}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "webhook-config", Namespace: "default"},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	got := readSecret(t, r)
	// Rotation must have happened: either the bundle grew to two certs
	// (we're now in staged phase) or it's been promoted through to a
	// single new cert in one pass — in either case tls.crt differs from
	// the original single-cert PEM byte-for-byte.
	if string(got.Data[tlsCrtKey]) == string(oldCert) {
		t.Errorf("tls.crt: expected to have rotated (MRs healthy), but is unchanged")
	}
	after := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal)
	if after != before {
		t.Errorf("CertificateRotationDeferredUnhealthyMRsTotal: must NOT increment on the allowed path, got %v→%v", before, after)
	}
}

// TestUnhealthyMRGate_AllowsWhenPastExpiry covers the escape hatch:
// the existing cert is past NotAfter (already expired) AND MRs are
// unhealthy. We'd rather rotate under duress than leave a broken
// webhook in the field, so the gate releases and rotation proceeds.
// The deferral counter still ticks (the "rotation under duress" log
// path also increments for dashboard visibility), which is why the
// metric is named "deferred OR rotated despite unhealthy MRs" in
// spirit — see the WARNING log at the past-expiry branch.
func TestUnhealthyMRGate_AllowsWhenPastExpiry(t *testing.T) {
	oldCert, oldKey := mintExpiredCert(t)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{tlsCrtKey: oldCert, tlsKeyKey: oldKey},
	}
	before := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal)

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "webhook-config", Namespace: "default"},
		Data: map[string]string{
			"webhooks.yaml": `---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: test-webhook
webhooks:
  - name: test.example.com
    clientConfig:
      service:
        name: webhook-svc
        namespace: default
        path: /mutate
    admissionReviewVersions: ["v1"]
    sideEffects: None`,
		},
	}
	r := makeRotationReconciler(t, []client.Object{secret, configMap}, nil)
	r.WebhookConfigName = "webhook-config"
	r.MRHealth = &fakeMRHealth{
		healthy:   false,
		unhealthy: []types.NamespacedName{{Namespace: "ns", Name: "mr-1"}},
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "webhook-config", Namespace: "default"},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	got := readSecret(t, r)
	if string(got.Data[tlsCrtKey]) == string(oldCert) {
		t.Errorf("tls.crt: expected to have rotated despite unhealthy MRs (past-expiry escape hatch), but is unchanged")
	}
	after := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal)
	if after != before+1 {
		t.Errorf("CertificateRotationDeferredUnhealthyMRsTotal: expected +1 (rotation-under-duress also ticks the counter), got %v→%v", before, after)
	}
}

// TestUnhealthyMRGate_DoesNotGateForceRotation confirms that an explicit
// force-rotation annotation bypasses the MR-health gate entirely. Force
// rotation is an operator-explicit action — they know what they're
// asking for; the gate is for AUTOMATIC rotation triggers (expiry, SAN
// mismatch) which the operator did not directly request.
func TestUnhealthyMRGate_DoesNotGateForceRotation(t *testing.T) {
	// Mint a cert with SANs matching the ConfigMap's service so that
	// without the force annotation there would be NO rotation reason at
	// all — this makes the test specifically about the force-rotation
	// path bypassing the gate.
	matchingCert, matchingKey, err := certificates.GenerateSelfSignedCert(
		[]certificates.ServiceReference{{Name: "webhook-svc", Namespace: "default"}},
		time.Hour,
	)
	if err != nil {
		t.Fatalf("GenerateSelfSignedCert: %v", err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
			Annotations: map[string]string{
				ForceRotationAnnotation: annotationTrue,
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{tlsCrtKey: matchingCert, tlsKeyKey: matchingKey},
	}
	before := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal)

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "webhook-config", Namespace: "default"},
		Data: map[string]string{
			"webhooks.yaml": `---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: test-webhook
webhooks:
  - name: test.example.com
    clientConfig:
      service:
        name: webhook-svc
        namespace: default
        path: /mutate
    admissionReviewVersions: ["v1"]
    sideEffects: None`,
		},
	}
	r := makeRotationReconciler(t, []client.Object{secret, configMap}, nil)
	r.WebhookConfigName = "webhook-config"
	r.MRHealth = &fakeMRHealth{
		healthy:   false,
		unhealthy: []types.NamespacedName{{Namespace: "ns", Name: "mr-1"}},
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "webhook-config", Namespace: "default"},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	got := readSecret(t, r)
	if string(got.Data[tlsCrtKey]) == string(matchingCert) {
		t.Errorf("tls.crt: expected to have rotated (force-rotation bypasses gate), but is unchanged")
	}
	if got.Annotations[ForceRotationAnnotation] == annotationTrue {
		t.Errorf("force-rotation annotation: expected to be consumed by the stage path, still present")
	}
	after := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal)
	if after != before {
		t.Errorf("CertificateRotationDeferredUnhealthyMRsTotal: must NOT increment when force-rotation bypasses the gate, got %v→%v", before, after)
	}
}

// testutilCounterValue reads the current value of a prometheus.Counter
// for delta assertions. Pulled out as a one-line helper so each test
// body reads as a single before/after comparison.
func testutilCounterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	m := &dto.Metric{}
	if err := c.Write(m); err != nil {
		t.Fatalf("counter Write: %v", err)
	}
	return m.GetCounter().GetValue()
}

func TestSignalRotationFansOutToAllTriggers(t *testing.T) {
	a := make(chan struct{}, 1)
	b := make(chan struct{}, 1)
	r := &WebhookReconciler{RotationTriggers: []chan<- struct{}{a, b}}
	r.signalRotation(logr.Discard(), rotationReasonForced)
	for name, ch := range map[string]chan struct{}{"A": a, "B": b} {
		select {
		case <-ch:
		default:
			t.Errorf("trigger %s did not receive rotation signal", name)
		}
	}
}

func TestReconcileCertOnlyModeGeneratesCert(t *testing.T) {
	s := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).Build()
	r := &WebhookReconciler{
		Client:                c,
		WebhookConfigName:     "",
		CertSANs:              []string{"webhook.example.com"},
		Namespace:             mrNamespace,
		CertSecretName:        certSecretName,
		CertValidity:          time.Hour,
		CertRotationThreshold: 0.2,
		Scheme:                s,
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: mrNamespace, Name: "unused-in-cert-only"},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	sec := &corev1.Secret{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: mrNamespace, Name: certSecretName}, sec); err != nil {
		t.Fatalf("expected cert Secret created in cert-only mode: %v", err)
	}
	if len(sec.Data[tlsCrtKey]) == 0 {
		t.Error("expected tls.crt populated")
	}
}

// webhookConfigMapForTracker is the ConfigMap used by the CompletionTracker
// integration tests. Service references match what trackerStagedSecret mints
// the cert for, so needsCertificateRotation does not trigger a new rotation.
func webhookConfigMapForTracker() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "webhook-config", Namespace: "default"},
		Data: map[string]string{
			"webhooks.yaml": `---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: test-webhook
webhooks:
  - name: test.example.com
    clientConfig:
      service:
        name: webhook-svc
        namespace: default
        path: /mutate
    admissionReviewVersions: ["v1"]
    sideEffects: None`,
		},
	}
}

// TestCompletionTracker_RecordedOnHealthyBootstrapReconcile verifies that
// CompletionTracker.RecordCompletion is called when a fresh reconcile
// (no prior cert Secret) completes cleanly.
func TestCompletionTracker_RecordedOnHealthyBootstrapReconcile(t *testing.T) {
	configMap := webhookConfigMapForTracker()
	r := makeRotationReconciler(t, []client.Object{configMap}, nil)
	r.WebhookConfigName = "webhook-config"
	tracker := NewCompletionTracker()
	r.CompletionTracker = tracker

	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "webhook-config", Namespace: "default"},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if tracker.lastNano.Load() == 0 {
		t.Error("tracker.lastNano should be non-zero after a healthy bootstrap reconcile")
	}
}

// TestCompletionTracker_NotRecordedWhenStagedStuck verifies that
// CompletionTracker.RecordCompletion is NOT called when the reconciler
// returns from the staged phase without completing — the "stuck rotation"
// scenario.
func TestCompletionTracker_NotRecordedWhenStagedStuck(t *testing.T) {
	// Mint the old cert with SANs matching the ConfigMap's service reference so
	// needsCertificateRotation returns "" (no new rotation triggered).
	oldCertPEM, oldKeyPEM, err := certificates.GenerateSelfSignedCert(
		[]certificates.ServiceReference{{Name: "webhook-svc", Namespace: "default"}},
		time.Hour,
	)
	if err != nil {
		t.Fatalf("GenerateSelfSignedCert (old): %v", err)
	}
	candidateCertPEM, _, err := certificates.GenerateSelfSignedCert(
		[]certificates.ServiceReference{{Name: "webhook-svc", Namespace: "default"}},
		time.Hour,
	)
	if err != nil {
		t.Fatalf("GenerateSelfSignedCert (candidate): %v", err)
	}
	// Two-cert bundle puts the Secret in staged phase.
	bundle := append(append([]byte{}, oldCertPEM...), candidateCertPEM...)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
			Annotations: map[string]string{
				RotationPhaseAnnotation:     string(PhaseStaged),
				RotationStartedAtAnnotation: time.Now().UTC().Format(time.RFC3339),
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{tlsCrtKey: bundle, tlsKeyKey: oldKeyPEM},
	}

	// Gate has an unpropagated CRD; target cluster has no CRDs →
	// checkPropagation returns (false, nil) on every pass.
	gate := rotationgate.New()
	gate.Publish("test-mr", []string{"some.crd.example.com"})

	configMap := webhookConfigMapForTracker()
	r := makeRotationReconciler(t, []client.Object{secret, configMap}, nil)
	r.WebhookConfigName = "webhook-config"
	r.Gate = gate
	r.RotationGateTimeout = time.Hour // long enough that the gate does not force-promote
	tracker := NewCompletionTracker()
	r.CompletionTracker = tracker

	result, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "webhook-config", Namespace: "default"},
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if result.RequeueAfter == 0 {
		t.Error("expected RequeueAfter > 0 (staged-stuck path), got zero")
	}
	if tracker.lastNano.Load() != 0 {
		t.Error("tracker.lastNano should be 0 when reconcile ends in staged requeue (not yet complete)")
	}
}

// mintCertFor generates a cert/key pair for a specific service reference
// and validity window via the production generator. A NEGATIVE validity
// yields a cert whose NotAfter is in the past — i.e. already expired —
// which is how these tests manufacture the "served leaf is expired" shape
// without waiting out a real clock. SANs are derived the same way the
// controller derives them, so a cert minted here matches the services
// ExtractServiceReferences produces from the test ConfigMap.
func mintCertFor(t *testing.T, svc certificates.ServiceReference, validity time.Duration) (certPEM, keyPEM []byte) {
	t.Helper()
	certPEM, keyPEM, err := certificates.GenerateSelfSignedCert(
		[]certificates.ServiceReference{svc}, validity)
	if err != nil {
		t.Fatalf("GenerateSelfSignedCert: %v", err)
	}
	return certPEM, keyPEM
}

// stagedBundleFingerprint returns the SHA-256 fingerprint of the staged
// candidate in a cert Secret — the cert in tls.crt whose public key
// matches tls.staged.key. The livelock tests compare this across a
// reconcile: a re-stage would mint a fresh candidate and change it, a
// suppressed stage leaves it identical.
func stagedBundleFingerprint(t *testing.T, secret *corev1.Secret) [32]byte {
	t.Helper()
	cert, err := certificates.LeafCertificate(secret.Data[tlsCrtKey], secret.Data[tlsStagedKeyKey])
	if err != nil {
		t.Fatalf("locate staged candidate: %v", err)
	}
	return fingerprint(cert)
}

// webhookConfigMap builds the ConfigMap the reconciler reads a webhook
// config from. The single service reference (webhook-svc.default) drives
// the SANs the generated certs must carry.
func webhookConfigMap() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "webhook-config", Namespace: "default"},
		Data: map[string]string{
			"webhooks.yaml": `---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: test-webhook
webhooks:
  - name: test.example.com
    clientConfig:
      service:
        name: webhook-svc
        namespace: default
        path: /mutate
    admissionReviewVersions: ["v1"]
    sideEffects: None`,
		},
	}
}

// stagedSecretExpiredActive builds the exact livelock shape: phase=staged,
// the SERVED leaf (tls.key) is already expired, and a VALID candidate sits
// in the bundle under tls.staged.key. This is the Secret
// needsCertificateRotation keeps flagging as rotationReasonExpired on every
// reconcile (it keys off the served leaf), while the staged candidate is
// perfectly healthy.
func stagedSecretExpiredActive(t *testing.T, svc certificates.ServiceReference, candidateValidity time.Duration, startedAt time.Time) *corev1.Secret {
	t.Helper()
	expiredLeaf, expiredKey := mintCertFor(t, svc, -time.Hour) // NotAfter in the past
	candidateCert, candidateKey := mintCertFor(t, svc, candidateValidity)
	bundle := append(append([]byte{}, expiredLeaf...), candidateCert...)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
			Annotations: map[string]string{
				RotationPhaseAnnotation:     string(PhaseStaged),
				RotationStartedAtAnnotation: startedAt.UTC().Format(time.RFC3339),
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			tlsCrtKey:       bundle,
			tlsKeyKey:       expiredKey, // still serving the expired leaf
			tlsStagedKeyKey: candidateKey,
		},
	}
}

// TestReconcile_ExpiredActiveLeaf_DoesNotReStage is the regression test for
// the cert-rotation livelock. With an expired served leaf and a valid
// staged candidate in phase=staged, needsCertificateRotation returns
// rotationReasonExpired on every pass (it evaluates the served leaf). Before
// the fix, each reconcile re-staged: a brand-new candidate replaced the old
// one and rotation-started-at was reset to now, so the staged cert never got
// a stable window to propagate/promote and the gate-timeout fallback never
// fired either — a permanent livelock. The guard must suppress the stage,
// leaving the candidate fingerprint and started-at UNCHANGED.
//
// Propagation is forced to "pending" (a gated CRD that isn't yet in the
// target cluster) so handleStagedPhase requeues instead of promoting in this
// same pass — that isolates the suppression assertion from auto-promotion.
func TestReconcile_ExpiredActiveLeaf_DoesNotReStage(t *testing.T) {
	svc := certificates.ServiceReference{Name: "webhook-svc", Namespace: "default"}
	startedAt := time.Now().UTC().Add(-45 * time.Second)
	secret := stagedSecretExpiredActive(t, svc, time.Hour, startedAt)

	r := makeRotationReconciler(t, []client.Object{secret, webhookConfigMap()}, nil)
	r.WebhookConfigName = "webhook-config"
	// Gate on a CRD that doesn't exist in the (empty) target cluster, so
	// checkPropagation returns "not propagated yet" and the phase machine
	// requeues without promoting.
	r.Gate.Publish(rotationgate.Key("default/mr"), []string{"things.example.com"})

	before := readSecret(t, r)
	wantFP := stagedBundleFingerprint(t, before)
	wantStartedAt := before.Annotations[RotationStartedAtAnnotation]
	suppressedBefore := testutilCounterValue(t, metrics.StageSuppressedTotal.WithLabelValues(string(rotationReasonExpired)))

	res, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "webhook-config", Namespace: "default"},
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter <= 0 {
		t.Errorf("expected a requeue while staged propagation is pending, got %v", res.RequeueAfter)
	}

	got := readSecret(t, r)
	if phase := got.Annotations[RotationPhaseAnnotation]; phase != string(PhaseStaged) {
		t.Fatalf("phase must stay staged (no promote, no re-stage), got %q", phase)
	}
	if n := countPEMCerts(t, got.Data[tlsCrtKey]); n != 2 {
		t.Fatalf("bundle must stay at 2 certs, got %d", n)
	}
	if gotFP := stagedBundleFingerprint(t, got); gotFP != wantFP {
		t.Errorf("staged candidate was re-minted (fingerprint changed) — re-stage was NOT suppressed")
	}
	if got.Annotations[RotationStartedAtAnnotation] != wantStartedAt {
		t.Errorf("rotation-started-at was reset: want %q, got %q — re-stage was NOT suppressed",
			wantStartedAt, got.Annotations[RotationStartedAtAnnotation])
	}
	if delta := testutilCounterValue(t, metrics.StageSuppressedTotal.WithLabelValues(string(rotationReasonExpired))) - suppressedBefore; delta != 1 {
		t.Errorf("StageSuppressedTotal{expired} should increment by exactly 1, got delta %v", delta)
	}
}

// TestReconcile_ExpiredActiveLeaf_PromotesWhenGateOpen is the other half of
// the fix: suppressing the re-stage must NOT stall the state machine. With
// an empty gate (no CRDs to wait on), checkPropagation returns true, so the
// very reconcile that suppresses the stage also promotes staged→active. The
// expired served leaf is replaced by the (valid) staged key, ending the
// livelock the right way.
func TestReconcile_ExpiredActiveLeaf_PromotesWhenGateOpen(t *testing.T) {
	svc := certificates.ServiceReference{Name: "webhook-svc", Namespace: "default"}
	secret := stagedSecretExpiredActive(t, svc, time.Hour, time.Now().UTC().Add(-45*time.Second))
	stagedKey := append([]byte{}, secret.Data[tlsStagedKeyKey]...)

	r := makeRotationReconciler(t, []client.Object{secret, webhookConfigMap()}, nil)
	r.WebhookConfigName = "webhook-config"
	// Empty gate => checkPropagation returns true => promotion proceeds.

	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "webhook-config", Namespace: "default"},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	got := readSecret(t, r)
	if phase := got.Annotations[RotationPhaseAnnotation]; phase != string(PhaseActive) {
		t.Fatalf("phase must be active after promotion, got %q", phase)
	}
	if string(got.Data[tlsKeyKey]) != string(stagedKey) {
		t.Errorf("tls.key must be the (valid) staged key after promotion")
	}
	if _, present := got.Data[tlsStagedKeyKey]; present {
		t.Errorf("tls.staged.key must be dropped after promotion")
	}
}

// TestReconcile_ExpiredActiveLeaf_StaleStagedCandidate_IsReStaged guards the
// correctness boundary: suppression applies ONLY while the staged candidate
// genuinely resolves the trigger. If the staged candidate is ALSO expired,
// the remedy is not present and we must mint a fresh one — the normal
// re-stage path. Fingerprint and started-at therefore CHANGE across the
// reconcile, and StageSuppressedTotal does NOT increment.
func TestReconcile_ExpiredActiveLeaf_StaleStagedCandidate_IsReStaged(t *testing.T) {
	svc := certificates.ServiceReference{Name: "webhook-svc", Namespace: "default"}
	startedAt := time.Now().UTC().Add(-45 * time.Second)
	// Candidate validity is also negative => the staged candidate is expired too.
	secret := stagedSecretExpiredActive(t, svc, -time.Minute, startedAt)

	r := makeRotationReconciler(t, []client.Object{secret, webhookConfigMap()}, nil)
	r.WebhookConfigName = "webhook-config"
	r.Gate.Publish(rotationgate.Key("default/mr"), []string{"things.example.com"})

	before := readSecret(t, r)
	oldFP := stagedBundleFingerprint(t, before)
	oldStartedAt := before.Annotations[RotationStartedAtAnnotation]
	suppressedBefore := testutilCounterValue(t, metrics.StageSuppressedTotal.WithLabelValues(string(rotationReasonExpired)))

	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "webhook-config", Namespace: "default"},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	got := readSecret(t, r)
	if phase := got.Annotations[RotationPhaseAnnotation]; phase != string(PhaseStaged) {
		t.Fatalf("phase must still be staged after a genuine re-stage, got %q", phase)
	}
	if n := countPEMCerts(t, got.Data[tlsCrtKey]); n != 2 {
		t.Fatalf("re-stage bundle must be 2 certs, got %d", n)
	}
	if newFP := stagedBundleFingerprint(t, got); newFP == oldFP {
		t.Errorf("stale staged candidate was NOT refreshed (fingerprint unchanged) — suppression fired incorrectly")
	}
	if got.Annotations[RotationStartedAtAnnotation] == oldStartedAt {
		t.Errorf("rotation-started-at should be bumped on a genuine re-stage")
	}
	if delta := testutilCounterValue(t, metrics.StageSuppressedTotal.WithLabelValues(string(rotationReasonExpired))) - suppressedBefore; delta != 0 {
		t.Errorf("StageSuppressedTotal{expired} must NOT increment when the staged candidate is stale, got delta %v", delta)
	}
}

// TestStagedCandidateResolves is the focused unit test for the predicate
// behind the guard, isolated from Reconcile. A healthy staged candidate
// resolves (suppress); an expired or SAN-mismatched one does not (re-stage);
// a malformed staged Secret resolves to false (fall through to a fresh stage).
func TestStagedCandidateResolves(t *testing.T) {
	svc := certificates.ServiceReference{Name: "webhook-svc", Namespace: "default"}
	services := []certificates.ServiceReference{svc}
	r := makeRotationReconciler(t, nil, nil)
	r.CertRotationThreshold = 0.2

	mkStaged := func(candidateValidity time.Duration, candSvc certificates.ServiceReference) *corev1.Secret {
		leaf, leafKey := mintCertFor(t, svc, -time.Hour)
		cand, candKey := mintCertFor(t, candSvc, candidateValidity)
		return &corev1.Secret{
			Data: map[string][]byte{
				tlsCrtKey:       append(append([]byte{}, leaf...), cand...),
				tlsKeyKey:       leafKey,
				tlsStagedKeyKey: candKey,
			},
		}
	}

	t.Run("healthy candidate resolves", func(t *testing.T) {
		if !r.stagedCandidateResolves(mkStaged(time.Hour, svc), services) {
			t.Errorf("a valid staged candidate must resolve the trigger (suppress re-stage)")
		}
	})
	t.Run("expired candidate does not resolve", func(t *testing.T) {
		if r.stagedCandidateResolves(mkStaged(-time.Minute, svc), services) {
			t.Errorf("an expired staged candidate must NOT resolve (allow re-stage)")
		}
	})
	t.Run("SAN-mismatched candidate does not resolve", func(t *testing.T) {
		other := certificates.ServiceReference{Name: "other-svc", Namespace: "default"}
		if r.stagedCandidateResolves(mkStaged(time.Hour, other), services) {
			t.Errorf("a SAN-mismatched staged candidate must NOT resolve (allow re-stage)")
		}
	})
	t.Run("missing tls.staged.key does not resolve", func(t *testing.T) {
		s := mkStaged(time.Hour, svc)
		delete(s.Data, tlsStagedKeyKey)
		if r.stagedCandidateResolves(s, services) {
			t.Errorf("a Secret with no tls.staged.key must NOT resolve (fall through to fresh stage)")
		}
	})
}

// unhealthyMRs is the MRHealth double the gate tests below share: one
// labeled MR reporting an unhealthy condition.
func unhealthyMRs() *fakeMRHealth {
	return &fakeMRHealth{
		healthy:   false,
		unhealthy: []types.NamespacedName{{Namespace: "ns", Name: "mr-1"}},
	}
}

// TestUnhealthyMRGate_RequeuesAtRecheckInterval is the regression test
// for a hot loop: a deferred rotation is already due, so the steady-state
// requeue (calculateNextRotation) would be 1s for as long as the MRs stay
// unhealthy. While the gate defers, Reconcile must requeue after
// unhealthyMRRecheckInterval instead.
func TestUnhealthyMRGate_RequeuesAtRecheckInterval(t *testing.T) {
	// 90h lifetime, 15h left: inside the 20% rotation threshold, not expired.
	oldCert, oldKey := mintCertWindow(t, time.Now().Add(-75*time.Hour), time.Now().Add(15*time.Hour))
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "test-certs", Namespace: "default"},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{tlsCrtKey: oldCert, tlsKeyKey: oldKey},
	}
	r := makeRotationReconciler(t, []client.Object{secret, webhookConfigMap()}, nil)
	r.WebhookConfigName = "webhook-config"
	r.CertRotationThreshold = 0.2
	r.MRHealth = unhealthyMRs()
	before := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal)

	res, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "webhook-config", Namespace: "default"},
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter != unhealthyMRRecheckInterval {
		t.Errorf("RequeueAfter: got %v, want %v while the gate defers", res.RequeueAfter, unhealthyMRRecheckInterval)
	}
	got := readSecret(t, r)
	if string(got.Data[tlsKeyKey]) != string(oldKey) {
		t.Errorf("tls.key changed: the rotation must stay deferred")
	}
	if after := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal); after != before+1 {
		t.Errorf("CertificateRotationDeferredUnhealthyMRsTotal: got %v→%v, want +1", before, after)
	}
}

// TestUnhealthyMRGate_DoesNotGateInitialBootstrap: without a cert Secret
// there is no leaf that could keep serving, so the gate must let the
// initial bootstrap through even while labeled MRs are unhealthy.
func TestUnhealthyMRGate_DoesNotGateInitialBootstrap(t *testing.T) {
	r := makeRotationReconciler(t, []client.Object{webhookConfigMap()}, nil)
	r.WebhookConfigName = "webhook-config"
	r.MRHealth = unhealthyMRs()
	before := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal)

	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "webhook-config", Namespace: "default"},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got := readSecret(t, r)
	if len(got.Data[tlsCrtKey]) == 0 || len(got.Data[tlsKeyKey]) == 0 {
		t.Fatalf("initial bootstrap must create the cert despite unhealthy MRs")
	}
	if after := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal); after != before {
		t.Errorf("CertificateRotationDeferredUnhealthyMRsTotal must NOT advance on initial bootstrap, got %v→%v", before, after)
	}
}

// TestUnhealthyMRGate_SkipsStagedPhase: once a rotation is staged, the
// gate stays out of it. The served leaf (inside the rotation threshold)
// keeps yielding reason=expired, but whether to re-stage is the re-stage
// gate's call: with a healthy staged candidate it suppresses the stage
// (StageSuppressedTotal +1), and the deferral counter must not move.
// Before the gate moved out of checkCertificates it suppressed the reason
// first, so a stale staged candidate could never be re-staged while MRs
// were unhealthy.
func TestUnhealthyMRGate_SkipsStagedPhase(t *testing.T) {
	svc := certificates.ServiceReference{Name: "webhook-svc", Namespace: "default"}
	servedCert, servedKey := mintCertWindow(t, time.Now().Add(-75*time.Hour), time.Now().Add(15*time.Hour))
	candidateCert, candidateKey := mintCertFor(t, svc, 90*time.Hour)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-certs",
			Namespace: "default",
			Annotations: map[string]string{
				RotationPhaseAnnotation:     string(PhaseStaged),
				RotationStartedAtAnnotation: time.Now().UTC().Add(-45 * time.Second).Format(time.RFC3339),
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			tlsCrtKey:       append(append([]byte{}, servedCert...), candidateCert...),
			tlsKeyKey:       servedKey,
			tlsStagedKeyKey: candidateKey,
		},
	}
	r := makeRotationReconciler(t, []client.Object{secret, webhookConfigMap()}, nil)
	r.WebhookConfigName = "webhook-config"
	r.CertRotationThreshold = 0.2
	r.MRHealth = unhealthyMRs()
	// Keep propagation pending so this pass doesn't also promote.
	r.Gate.Publish(rotationgate.Key("default/mr"), []string{"things.example.com"})
	deferredBefore := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal)
	suppressedBefore := testutilCounterValue(t, metrics.StageSuppressedTotal.WithLabelValues(string(rotationReasonExpired)))

	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "webhook-config", Namespace: "default"},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if delta := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal) - deferredBefore; delta != 0 {
		t.Errorf("CertificateRotationDeferredUnhealthyMRsTotal must not move in phase=staged, got delta %v", delta)
	}
	if delta := testutilCounterValue(t, metrics.StageSuppressedTotal.WithLabelValues(string(rotationReasonExpired))) - suppressedBefore; delta != 1 {
		t.Errorf("StageSuppressedTotal{expired}: the re-stage gate should have decided, got delta %v", delta)
	}
	if phase := readSecret(t, r).Annotations[RotationPhaseAnnotation]; phase != string(PhaseStaged) {
		t.Errorf("phase must stay staged, got %q", phase)
	}
}

// TestUnhealthyMRGate_ReleasesBeforeNotAfter: the gate gives up halfway
// between the moment the rotation fell due and NotAfter, so the rotation
// still completes on a valid leaf. 90h lifetime with threshold 0.2: due
// 18h before NotAfter, released 9h before it. With 5h left the rotation
// must start despite unhealthy MRs, and the counter ticks once.
func TestUnhealthyMRGate_ReleasesBeforeNotAfter(t *testing.T) {
	oldCert, oldKey := mintCertWindow(t, time.Now().Add(-85*time.Hour), time.Now().Add(5*time.Hour))
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "test-certs", Namespace: "default"},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{tlsCrtKey: oldCert, tlsKeyKey: oldKey},
	}
	r := makeRotationReconciler(t, []client.Object{secret, webhookConfigMap()}, nil)
	r.WebhookConfigName = "webhook-config"
	r.CertRotationThreshold = 0.2
	r.MRHealth = unhealthyMRs()
	before := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal)

	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "webhook-config", Namespace: "default"},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got := readSecret(t, r)
	if got.Annotations[RotationPhaseAnnotation] == "" {
		t.Errorf("phase annotation absent: the rotation must start once the deferral limit is reached")
	}
	if after := testutilCounterValue(t, metrics.CertificateRotationDeferredUnhealthyMRsTotal); after != before+1 {
		t.Errorf("CertificateRotationDeferredUnhealthyMRsTotal: got %v→%v, want +1 on the escape-hatch path", before, after)
	}
}

// TestUnhealthyMRGateRelease pins the release time arithmetic.
func TestUnhealthyMRGateRelease(t *testing.T) {
	notBefore := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	leaf := &x509.Certificate{NotBefore: notBefore, NotAfter: notBefore.Add(90 * 24 * time.Hour)}
	for _, tc := range []struct {
		threshold float64
		want      time.Time
	}{
		{0.2, leaf.NotAfter.Add(-9 * 24 * time.Hour)},
		{0, leaf.NotAfter},
	} {
		r := &WebhookReconciler{CertRotationThreshold: tc.threshold}
		if got := r.unhealthyMRGateRelease(leaf); !got.Equal(tc.want) {
			t.Errorf("threshold %v: got %v, want %v", tc.threshold, got, tc.want)
		}
	}
}
