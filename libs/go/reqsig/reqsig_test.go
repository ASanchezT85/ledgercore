// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package reqsig

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

const vectorsPath = "../../../contracts/test-vectors/request-signatures.json"

type vectorFile struct {
	Version  string   `json:"version"`
	Note     string   `json:"note"`
	Vectors  []vec    `json:"vectors"`
	Queries  []qcase  `json:"query_cases"`
	BadQuery []string `json:"invalid_queries"`
	Window   struct {
		Now   int64 `json:"now"`
		Cases []struct {
			Timestamp string `json:"timestamp"`
			OK        bool   `json:"ok"`
		} `json:"cases"`
	} `json:"window"`
	Nonces struct {
		Valid   []string `json:"valid"`
		Invalid []string `json:"invalid"`
	} `json:"nonces"`
}

type qcase struct {
	Raw       string `json:"raw"`
	Canonical string `json:"canonical"`
}

type vec struct {
	Name      string `json:"name"`
	Secret    string `json:"secret"`
	APIKey    string `json:"api_key"`
	Timestamp string `json:"timestamp"`
	Nonce     string `json:"nonce"`
	Request   struct {
		Method         string `json:"method"`
		Host           string `json:"host"`
		Path           string `json:"path"`
		Query          string `json:"query"`
		IdempotencyKey string `json:"idempotency_key"`
		Body           string `json:"body"`
	} `json:"request"`
	Expected struct {
		BodySHA256 string `json:"body_sha256"`
		Canonical  string `json:"canonical"`
		Signature  string `json:"signature"`
	} `json:"expected"`
}

func (v vec) req() Request {
	return Request{
		Method: v.Request.Method, Host: v.Request.Host, Path: v.Request.Path, RawQuery: v.Request.Query,
		IdempotencyKey: v.Request.IdempotencyKey, APIKey: v.APIKey, Timestamp: v.Timestamp, Nonce: v.Nonce,
		BodySHA256: BodyHash([]byte(v.Request.Body)),
	}
}

func loadVectors(t *testing.T) vectorFile {
	t.Helper()
	raw, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var f vectorFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// TestVectors pins the shared test vectors: the TypeScript and PHP SDKs run the
// same file, so a change here that is not mirrored there fails their suites.
func TestVectors(t *testing.T) {
	f := loadVectors(t)
	if f.Version != Version {
		t.Fatalf("vectors are for %q, code is %q", f.Version, Version)
	}
	for _, v := range f.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			r := v.req()
			if r.BodySHA256 != v.Expected.BodySHA256 {
				t.Errorf("body_sha256 = %s, want %s", r.BodySHA256, v.Expected.BodySHA256)
			}
			c, err := Canonical(r)
			if err != nil {
				t.Fatal(err)
			}
			if c != v.Expected.Canonical {
				t.Errorf("canonical =\n%q\nwant\n%q", c, v.Expected.Canonical)
			}
			if got := Sign(v.Secret, c); got != v.Expected.Signature {
				t.Errorf("signature = %s, want %s", got, v.Expected.Signature)
			}
			if !Valid(v.Secret, c, v.Expected.Signature) {
				t.Error("Valid rejected the expected signature")
			}
		})
	}
	for _, q := range f.Queries {
		got, err := CanonicalQuery(q.Raw)
		if err != nil || got != q.Canonical {
			t.Errorf("CanonicalQuery(%q) = %q, %v; want %q", q.Raw, got, err, q.Canonical)
		}
	}
	for _, q := range f.BadQuery {
		if _, err := CanonicalQuery(q); err == nil {
			t.Errorf("CanonicalQuery(%q) accepted a malformed escape", q)
		}
	}
	now := time.Unix(f.Window.Now, 0)
	for _, c := range f.Window.Cases {
		if ok := CheckTimestamp(c.Timestamp, now) == nil; ok != c.OK {
			t.Errorf("CheckTimestamp(%q) ok=%v, want %v", c.Timestamp, ok, c.OK)
		}
	}
	for _, n := range f.Nonces.Valid {
		if !ValidNonce(n) {
			t.Errorf("ValidNonce(%q) = false", n)
		}
	}
	for _, n := range f.Nonces.Invalid {
		if ValidNonce(n) {
			t.Errorf("ValidNonce(%q) = true", n)
		}
	}
}

// TestEveryFieldIsCovered flips each signed field in turn: the signature must
// change every time, otherwise that field could be tampered with undetected.
func TestEveryFieldIsCovered(t *testing.T) {
	base := Request{
		Method: "POST", Host: "api.example.com", Path: "/v1/transactions", RawQuery: "a=1",
		IdempotencyKey: "k1", APIKey: "ak_live_x", Timestamp: "1700000000",
		Nonce: "nonce-nonce-nonce-1", BodySHA256: BodyHash([]byte("{}")),
	}
	sig := func(r Request) string {
		c, err := Canonical(r)
		if err != nil {
			t.Fatal(err)
		}
		return Sign("secret", c)
	}
	want := sig(base)
	mut := map[string]func(*Request){
		"method":      func(r *Request) { r.Method = "PUT" },
		"host":        func(r *Request) { r.Host = "sandbox.example.com" },
		"path":        func(r *Request) { r.Path = "/v1/accounts" },
		"query":       func(r *Request) { r.RawQuery = "a=2" },
		"idempotency": func(r *Request) { r.IdempotencyKey = "k2" },
		"api key":     func(r *Request) { r.APIKey = "ak_live_y" },
		"timestamp":   func(r *Request) { r.Timestamp = "1700000001" },
		"nonce":       func(r *Request) { r.Nonce = "nonce-nonce-nonce-2" },
		"body":        func(r *Request) { r.BodySHA256 = BodyHash([]byte("{ }")) },
	}
	for name, m := range mut {
		r := base
		m(&r)
		if sig(r) == want {
			t.Errorf("changing the %s does not change the signature", name)
		}
	}
}

func TestPathKeepsEncodedSlashApart(t *testing.T) {
	a, _ := canonicalPath("/v1/a%2Fb")
	b, _ := canonicalPath("/v1/a/b")
	if a == b {
		t.Fatalf("%%2F collapsed into a separator: %q", a)
	}
}

func TestValidRejectsGarbage(t *testing.T) {
	for _, s := range []string{"", "zz", "00"} {
		if Valid("s", "c", s) {
			t.Errorf("Valid accepted %q", s)
		}
	}
}
