// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package ident

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/reqsig"
)

// Environment variables read by the signed-request path (ADR-023).
const (
	// EnvInternalToken is the token this service presents to identity's /internal routes.
	EnvInternalToken = "LEDGERCORE_INTERNAL_TOKEN"
	// EnvAPIEnvironment is the environment this deployment serves ("sandbox" or
	// "live"). A credential of the other environment is refused with
	// environment_mismatch. Unset accepts both (local development).
	EnvAPIEnvironment = "LEDGERCORE_API_ENVIRONMENT"
)

// verifyTimeout bounds the call to identity. Longer than any healthy
// verification (two indexed queries) and short enough that a hung identity
// turns into a fast 503 instead of piling up requests.
const verifyTimeout = 3 * time.Second

// relayedCodes are the identity verdicts that pass through to the client
// unchanged. Anything else from identity (5xx, unknown body) is an outage and
// becomes 503: a failure to verify is never an acceptance.
var relayedCodes = map[string]bool{
	httpx.CodeSignatureMissing:    true,
	httpx.CodeSignatureInvalid:    true,
	httpx.CodeTimestampSkew:       true,
	httpx.CodeNonceReused:         true,
	httpx.CodeCredentialExpired:   true,
	httpx.CodeCredentialRevoked:   true,
	httpx.CodeEnvironmentMismatch: true,
	httpx.CodeForbidden:           true, // an inactive tenant
	httpx.CodeIPNotAllowed:        true,
}

// signatureVerifier asks identity to verify each signed request.
type signatureVerifier struct {
	verifyURL     string // "" when identity's URL could not be derived
	internalToken string
	environment   string
	maxBody       int64
	client        *http.Client
	trustedProxy  []netip.Prefix // proxies whose X-Forwarded-For is believed (7.7)
}

func newSignatureVerifier(cfg AuthConfig) *signatureVerifier {
	base := cfg.IdentityURL
	if base == "" {
		base = identityBaseFromJWKS(cfg.JWKSURL)
	}
	v := &signatureVerifier{
		internalToken: cfg.InternalToken,
		environment:   cfg.Environment,
		maxBody:       cfg.MaxSignedBodyBytes,
		client:        cfg.HTTPClient,
		trustedProxy:  trustedProxiesFromConfig(cfg.TrustedProxies),
	}
	if v.internalToken == "" {
		v.internalToken = os.Getenv(EnvInternalToken)
	}
	if v.environment == "" {
		v.environment = os.Getenv(EnvAPIEnvironment)
	}
	if v.environment != "" && v.environment != EnvSandbox && v.environment != EnvLive {
		slog.Error("invalid "+EnvAPIEnvironment+": every signed request will be refused", "value", v.environment)
	}
	if v.maxBody <= 0 {
		v.maxBody = httpx.MaxBodyBytes
	}
	if v.client == nil {
		v.client = &http.Client{
			Timeout:   verifyTimeout,
			Transport: &http.Transport{MaxIdleConnsPerHost: 64, IdleConnTimeout: 90 * time.Second},
		}
	}
	if base != "" {
		v.verifyURL = strings.TrimRight(base, "/") + reqsig.VerifyPath
	}
	if v.internalToken == "" && !cfg.AuthDisabled {
		slog.Warn(EnvInternalToken + " is not set: signed requests will be refused with 503 until it is")
	}
	return v
}

// identityBaseFromJWKS derives identity's base URL from the JWKS URL every
// service already has (http://identity:8082/.well-known/jwks.json).
func identityBaseFromJWKS(jwksURL string) string {
	u, err := url.Parse(jwksURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// hasSignatureHeaders reports whether the request tries to authenticate with a
// signature: any of the four headers present selects the signed path, so a
// partial set is reported as signature_missing instead of falling back to a
// bearer token.
func hasSignatureHeaders(r *http.Request) bool {
	for _, h := range []string{reqsig.HeaderAPIKey, reqsig.HeaderTimestamp, reqsig.HeaderNonce, reqsig.HeaderSignature} {
		if r.Header.Get(h) != "" {
			return true
		}
	}
	return false
}

// authenticate verifies the signature of r through identity. On success it
// returns the claims of the credential and leaves r.Body readable again; on
// failure it has already written the response.
func (v *signatureVerifier) authenticate(w http.ResponseWriter, r *http.Request) (Claims, bool) {
	apiKey := r.Header.Get(reqsig.HeaderAPIKey)
	ts := r.Header.Get(reqsig.HeaderTimestamp)
	nonce := r.Header.Get(reqsig.HeaderNonce)
	sig := r.Header.Get(reqsig.HeaderSignature)
	if apiKey == "" || ts == "" || nonce == "" || sig == "" {
		writeAuthError(w, r, http.StatusUnauthorized, httpx.CodeSignatureMissing,
			"X-Api-Key, X-Timestamp, X-Nonce and X-Signature are all required on a signed request")
		return Claims{}, false
	}
	if v.verifyURL == "" || v.internalToken == "" {
		writeAuthError(w, r, http.StatusServiceUnavailable, httpx.CodeServiceUnavailable,
			"request signatures cannot be verified right now")
		return Claims{}, false
	}

	// Buffer the body (bounded): the signature covers its hash and the handler
	// still has to read it.
	var body []byte
	if r.Body != nil {
		var err error
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, v.maxBody))
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				writeAuthError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "request body is too large")
			} else {
				writeAuthError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "request body could not be read")
			}
			return Claims{}, false
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	sum := sha256.Sum256(body)

	req := reqsig.VerifyRequest{
		Request: reqsig.Request{
			Method:         r.Method,
			Host:           r.Host,
			Path:           r.URL.EscapedPath(),
			RawQuery:       r.URL.RawQuery,
			IdempotencyKey: r.Header.Get(reqsig.HeaderIdempotencyKey),
			APIKey:         apiKey,
			Timestamp:      ts,
			Nonce:          nonce,
			BodySHA256:     hex.EncodeToString(sum[:]),
		},
		Signature:   sig,
		Environment: v.environment,
		ClientIP:    ClientIP(r, v.trustedProxy),
	}
	res, status, code, msg, err := v.call(r.Context(), req)
	switch {
	case err != nil:
		slog.Error("signature verification unavailable", "error", err, "request_id", httpx.RequestIDFromContext(r.Context()))
		writeAuthError(w, r, http.StatusServiceUnavailable, httpx.CodeServiceUnavailable, "request signatures cannot be verified right now")
		return Claims{}, false
	case code != "":
		writeAuthError(w, r, status, code, msg)
		return Claims{}, false
	}

	tenantID, perr := uuid.Parse(res.TenantID)
	if perr != nil || (res.Environment != EnvSandbox && res.Environment != EnvLive) || res.CredentialID == "" {
		slog.Error("identity returned a malformed verification", "request_id", httpx.RequestIDFromContext(r.Context()))
		writeAuthError(w, r, http.StatusServiceUnavailable, httpx.CodeServiceUnavailable, "request signatures cannot be verified right now")
		return Claims{}, false
	}
	return Claims{
		Subject:     "api_credential:" + res.CredentialID,
		TenantID:    tenantID,
		Environment: res.Environment,
		Scopes:      res.Scopes,
	}, true
}

// call POSTs the verification request. A non-empty code is a verdict to relay;
// err is an outage (network, 5xx, unreadable or unexpected answer).
func (v *signatureVerifier) call(ctx context.Context, req reqsig.VerifyRequest) (res reqsig.VerifyResponse, status int, code, msg string, err error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return res, 0, "", "", err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, v.verifyURL, bytes.NewReader(payload))
	if err != nil {
		return res, 0, "", "", err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set(reqsig.InternalTokenHeader, v.internalToken)
	if id := httpx.RequestIDFromContext(ctx); id != "" {
		hreq.Header.Set(httpx.RequestIDHeader, id)
	}
	resp, err := v.client.Do(hreq)
	if err != nil {
		return res, 0, "", "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return res, 0, "", "", err
	}
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &res); err != nil {
			return res, 0, "", "", err
		}
		return res, http.StatusOK, "", "", nil
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 && json.Unmarshal(raw, &body) == nil && relayedCodes[body.Error.Code] {
		return res, resp.StatusCode, body.Error.Code, body.Error.Message, nil
	}
	return res, 0, "", "", errors.New("identity answered " + resp.Status)
}

// legacyWarner logs the use of an old API key at most once per key and hour, so
// the deprecation is visible in the logs without one line per request.
type legacyWarner struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func (l *legacyWarner) warn(r *http.Request, subject string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[string]time.Time{}
	}
	if last, ok := l.seen[subject]; ok && now.Sub(last) < time.Hour {
		return
	}
	l.seen[subject] = now
	slog.Warn("deprecated api key used",
		"subject", subject, "sunset", LegacySunset.Format(time.DateOnly), "path", r.URL.Path,
		"request_id", httpx.RequestIDFromContext(r.Context()))
}
