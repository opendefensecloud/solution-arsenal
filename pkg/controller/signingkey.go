// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
)

const (
	signingKeyField       = "cosign.key"
	signingPasswordField  = "cosign.password"
	signingPublicKeyField = "cosign.pub"

	// annotationSigningKeyVersion records the keyDataVersion of the signing key
	// Secret a RenderTask was created with. A failed task whose key data has
	// changed since is created again, so fixing a wrong password retries it.
	annotationSigningKeyVersion = "solar.opendefense.cloud/signing-key-version"

	// signingKeyTagLen is how many hex chars of the key ID go into chart tags
	// and task names
	signingKeyTagLen = 16
)

// signingKey is a Target's validated signing key. A nil *signingKey means the
// Target signs nothing.
type signingKey struct {
	secret *corev1.Secret
	// id is the solarv1alpha1.SigningKeyID of the key's public half.
	id string
}

// tag identifies the key in chart tags and task names, "" when unsigned.
func (k *signingKey) tag() string {
	if k == nil {
		return ""
	}

	return k.id[:signingKeyTagLen]
}

// config is the SigningConfig a RenderTask for this key carries, nil when unsigned.
func (k *signingKey) config() *solarv1alpha1.SigningConfig {
	if k == nil {
		return nil
	}

	return &solarv1alpha1.SigningConfig{KeyID: k.id}
}

// annotations records the key data version a RenderTask is created with.
func (k *signingKey) annotations() map[string]string {
	if k == nil {
		return nil
	}

	return map[string]string{annotationSigningKeyVersion: keyDataVersion(k.secret)}
}

// retries reports whether rt failed under other key data, such as a wrong password.
// The key ID only covers the public key, so a fixed password keeps the task
// name and tag: this is what makes the fix render again.
func (k *signingKey) retries(rt *solarv1alpha1.RenderTask) bool {
	return k != nil && apimeta.IsStatusConditionTrue(rt.Status.Conditions, ConditionTypeJobFailed) &&
		rt.Annotations[annotationSigningKeyVersion] != keyDataVersion(k.secret)
}

// validateSigningKey checks the shape of the cosign key pair in the Secret and
// returns the key ID of its public half. It does not decrypt the private key or
// check that it belongs to the public one: decrypting runs scrypt, which needs
// more memory than the controller's limit, and the renderer checks both before
// it pushes anything. Errors never include key material.
func validateSigningKey(s *corev1.Secret) (string, error) {
	raw := s.Data[signingKeyField]
	if len(raw) == 0 {
		return "", fmt.Errorf("secret %s has no %s", s.Name, signingKeyField)
	}
	block, _ := pem.Decode(raw)
	// The PEM types are cosign's CosignPrivateKeyPemType and SigstorePrivateKeyPemType,
	// spelled out here to keep cosign out of the controller binary.
	if block == nil || (block.Type != "ENCRYPTED SIGSTORE PRIVATE KEY" && block.Type != "ENCRYPTED COSIGN PRIVATE KEY") {
		return "", fmt.Errorf("%s in secret %s is not an encrypted cosign private key", signingKeyField, s.Name)
	}

	pubBlock, _ := pem.Decode(s.Data[signingPublicKeyField])
	if pubBlock == nil || pubBlock.Type != "PUBLIC KEY" {
		return "", fmt.Errorf("secret %s has no PEM public key in %s", s.Name, signingPublicKeyField)
	}
	pub, err := x509.ParsePKIXPublicKey(pubBlock.Bytes)
	if err != nil {
		return "", fmt.Errorf("%s in secret %s is not a valid public key", signingPublicKeyField, s.Name)
	}

	return solarv1alpha1.SigningKeyID(pub)
}

// resolveSigningKey returns the Target's validated signing key and keeps
// ConditionTypeSigningKeyResolved in sync. nil, true, nil means unsigned. With
// ready=false the condition is set and the caller stops: the Secret watch
// re-enqueues the Target once the key changes.
func (r *TargetReconciler) resolveSigningKey(ctx context.Context, target *solarv1alpha1.Target) (key *signingKey, ready bool, err error) {
	if target.Spec.Signing == nil {
		if apimeta.RemoveStatusCondition(&target.Status.Conditions, ConditionTypeSigningKeyResolved) {
			if err := r.Status().Update(ctx, target); err != nil {
				return nil, false, fmt.Errorf("failed to remove Target status condition %s: %w", ConditionTypeSigningKeyResolved, err)
			}
		}

		return nil, true, nil
	}

	name := target.Spec.Signing.SolarPrivateKeySecretRef.Name
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: target.Namespace, Name: name}, secret); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, false, fmt.Errorf("failed to get signing key Secret %s: %w", name, err)
		}

		return nil, false, r.setCondition(ctx, target, ConditionTypeSigningKeyResolved, metav1.ConditionFalse, ReasonNotFound,
			"Signing key Secret not found: "+name)
	}

	id, err := validateSigningKey(secret)
	if err != nil {
		return nil, false, r.setCondition(ctx, target, ConditionTypeSigningKeyResolved, metav1.ConditionFalse, ReasonInvalidSigningKey,
			err.Error())
	}

	if err := r.setCondition(ctx, target, ConditionTypeSigningKeyResolved, metav1.ConditionTrue, ReasonResolved,
		"Signing key resolved: "+name); err != nil {
		return nil, false, err
	}

	return &signingKey{secret: secret, id: id}, true, nil
}

// mapSigningKeySecretToTargets enqueues the Targets in the Secret's namespace
// that use it as their signing key.
func (r *TargetReconciler) mapSigningKeySecretToTargets(ctx context.Context, obj client.Object) []reconcile.Request {
	targets := &solarv1alpha1.TargetList{}
	if err := r.List(ctx, targets, client.InNamespace(obj.GetNamespace())); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list Targets for signing key Secret", "secret", obj.GetName())

		return nil
	}

	var requests []reconcile.Request
	for i := range targets.Items {
		t := &targets.Items[i]
		if t.Spec.Signing != nil && t.Spec.Signing.SolarPrivateKeySecretRef.Name == obj.GetName() {
			requests = append(requests, reconcile.Request{Namespace: t.Namespace, Name: t.Name})
		}
	}

	return requests
}

// keyDataVersion identifies the key pair and password in s by the first 8 hex
// chars of the sha256 over them, so edits to the Secret's metadata retry
// nothing. The annotation is readable with the RenderTask, and the short hash
// matches too many passwords to serve as a cheaper check than the key's scrypt.
func keyDataVersion(s *corev1.Secret) string {
	h := sha256.New()
	for _, field := range []string{signingKeyField, signingPasswordField, signingPublicKeyField} {
		// The length prefix keeps one field's bytes from passing for the next's.
		fmt.Fprintf(h, "%d:", len(s.Data[field]))
		h.Write(s.Data[field])
	}

	return hex.EncodeToString(h.Sum(nil))[:8]
}
