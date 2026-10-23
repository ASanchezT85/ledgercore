// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

// Package testauthn is a software WebAuthn authenticator (ES256, "none"
// attestation) for the passkey tests. It is only imported from _test files.
package testauthn

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/fxamacker/cbor/v2"
)

// Key is one credential held by the fake authenticator.
type Key struct {
	RPID, Origin string // the relying party it is registered with and the page's origin
	CredID       []byte
	Count        uint32 // signature counter; tests rewind it to simulate a clone
	priv         *ecdsa.PrivateKey
}

// New makes a key for the relying party rpID served at origin.
func New(t *testing.T, rpID, origin string) *Key {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 32)
	_, _ = rand.Read(id)
	return &Key{RPID: rpID, Origin: origin, CredID: id, priv: k}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (k *Key) rpHash() []byte { h := sha256.Sum256([]byte(k.RPID)); return h[:] }

// challenge pulls the challenge out of the options the server returned (as
// JSON, so any shape of options value works).
func challenge(t *testing.T, options any) string {
	t.Helper()
	raw, _ := json.Marshal(options)
	var m struct {
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(raw, &m); err != nil || m.Challenge == "" {
		t.Fatalf("options carry no challenge: %s", raw)
	}
	return m.Challenge
}

// Register answers a registration challenge: the PublicKeyCredential.toJSON()
// a browser would send.
func (k *Key) Register(t *testing.T, options any) []byte {
	t.Helper()
	x, y := k.priv.PublicKey.X.FillBytes(make([]byte, 32)), k.priv.PublicKey.Y.FillBytes(make([]byte, 32))
	cose, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: x, -3: y})
	if err != nil {
		t.Fatal(err)
	}
	auth := append(k.rpHash(), 0x41) // user present + attested credential data
	auth = binary.BigEndian.AppendUint32(auth, 0)
	auth = append(auth, make([]byte, 16)...) // AAGUID
	auth = binary.BigEndian.AppendUint16(auth, uint16(len(k.CredID)))
	auth = append(append(auth, k.CredID...), cose...)
	att, err := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": auth})
	if err != nil {
		t.Fatal(err)
	}
	cd, _ := json.Marshal(map[string]any{"type": "webauthn.create", "challenge": challenge(t, options), "origin": k.Origin})
	out, _ := json.Marshal(map[string]any{
		"id": b64(k.CredID), "rawId": b64(k.CredID), "type": "public-key",
		"response": map[string]any{"clientDataJSON": b64(cd), "attestationObject": b64(att)},
	})
	return out
}

// Assert answers an assertion challenge, as if the page's origin were origin
// (pass k.Origin for the honest case).
func (k *Key) Assert(t *testing.T, options any, origin string) []byte {
	t.Helper()
	k.Count++
	auth := append(k.rpHash(), 0x01) // user present
	auth = binary.BigEndian.AppendUint32(auth, k.Count)
	cd, _ := json.Marshal(map[string]any{"type": "webauthn.get", "challenge": challenge(t, options), "origin": origin})
	ch := sha256.Sum256(cd)
	digest := sha256.Sum256(append(append([]byte{}, auth...), ch[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, k.priv, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(map[string]any{
		"id": b64(k.CredID), "rawId": b64(k.CredID), "type": "public-key",
		"response": map[string]any{"clientDataJSON": b64(cd), "authenticatorData": b64(auth), "signature": b64(sig)},
	})
	return out
}
