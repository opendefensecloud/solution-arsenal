// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"crypto/x509"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/sigstore/cosign/v3/pkg/cosign"
	corev1 "k8s.io/api/core/v1"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
)

const testKeyPassword = "s3cret-pw"

// genKey returns a cosign key pair, so the PEM types are checked against cosign itself.
func genKey(t *testing.T, password string) *cosign.KeysBytes {
	t.Helper()
	kb, err := cosign.GenerateKeyPair(func(bool) ([]byte, error) { return []byte(password), nil })
	if err != nil {
		t.Fatal(err)
	}

	return kb
}

func keySecret(key, pub []byte, password string) *corev1.Secret {
	data := map[string][]byte{signingKeyField: key, signingPublicKeyField: pub}
	if password != "" {
		data[signingPasswordField] = []byte(password)
	}

	return &corev1.Secret{Name: "key", Namespace: "ns", Data: data}
}

func TestValidateSigningKey(t *testing.T) {
	t.Parallel()
	kb := genKey(t, testKeyPassword)

	if _, err := validateSigningKey(keySecret(kb.PrivateBytes, kb.PublicBytes, testKeyPassword)); err != nil {
		t.Errorf("sigstore PEM type: %v", err)
	}

	// A key under the older cosign PEM type has to be accepted as well.
	blk, _ := pem.Decode(kb.PrivateBytes)
	blk.Type = cosign.CosignPrivateKeyPemType
	if _, err := validateSigningKey(keySecret(pem.EncodeToMemory(blk), kb.PublicBytes, testKeyPassword)); err != nil {
		t.Errorf("cosign PEM type: %v", err)
	}

	badPub := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("not-der")})
	for name, tc := range map[string]struct {
		secret *corev1.Secret
		leak   string // material that must not show up in the error
	}{
		"missing key":        {secret: &corev1.Secret{}},
		"empty key":          {secret: keySecret([]byte{}, kb.PublicBytes, "")},
		"garbage":            {secret: keySecret([]byte("garbage-bytes"), kb.PublicBytes, testKeyPassword), leak: "garbage-bytes"},
		"public as private":  {secret: keySecret(kb.PublicBytes, kb.PublicBytes, testKeyPassword), leak: string(kb.PublicBytes)},
		"missing public key": {secret: keySecret(kb.PrivateBytes, nil, testKeyPassword)},
		"private as public":  {secret: keySecret(kb.PrivateBytes, kb.PrivateBytes, testKeyPassword)},
		"invalid public key": {secret: keySecret(kb.PrivateBytes, badPub, testKeyPassword), leak: "not-der"},
	} {
		_, err := validateSigningKey(tc.secret)
		if err == nil {
			t.Errorf("%s: want error", name)

			continue
		}
		for _, leak := range []string{tc.leak, testKeyPassword, string(kb.PrivateBytes)} {
			if leak != "" && strings.Contains(err.Error(), leak) {
				t.Errorf("%s: error leaks %q", name, leak)
			}
		}
	}
}

func TestSigningKeyID(t *testing.T) {
	t.Parallel()
	a, b := genKey(t, testKeyPassword), genKey(t, testKeyPassword)

	idA, err := validateSigningKey(keySecret(a.PrivateBytes, a.PublicBytes, testKeyPassword))
	if err != nil {
		t.Fatal(err)
	}

	// The ID is the standard one, so operators can compute it from cosign.pub.
	blk, _ := pem.Decode(a.PublicBytes)
	pub, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := solarv1alpha1.SigningKeyID(pub); idA != want || len(idA) != 64 {
		t.Errorf("ID %q, want %q", idA, want)
	}

	if idB, _ := validateSigningKey(keySecret(b.PrivateBytes, b.PublicBytes, testKeyPassword)); idA == idB {
		t.Error("different keys must have different IDs")
	}

	// A fixed password keeps the ID: retries cover that case, not a new name.
	if id, _ := validateSigningKey(keySecret(a.PrivateBytes, a.PublicBytes, "other-pw")); id != idA {
		t.Error("the password must not change the ID")
	}
}
