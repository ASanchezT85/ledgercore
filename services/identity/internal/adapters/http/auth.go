// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpadapter

import (
	"context"
	"crypto/subtle"
	"errors"
	"github.com/go-webauthn/webauthn/protocol"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// SessionCookie and CSRFHeader are the console session contract.
const (
	SessionCookie = "lc_session"
	CSRFHeader    = "X-CSRF-Token"
	// The console's server reports the browser's address in ClientIPHeader,
	// believed only next to ConsoleTokenHeader carrying the shared secret
	// (LEDGERCORE_CONSOLE_TOKEN). It works wherever the console runs: the
	// gateway strips X-Forwarded-For from hosts it does not trust.
	ConsoleTokenHeader = "X-Ledgercore-Console-Token"
	ClientIPHeader     = "X-Ledgercore-Client-Ip"
)

// AuthPort is the console-user use case set; *app.AuthService implements it.
type AuthPort interface {
	Login(ctx context.Context, email, password, ip string) (app.LoginResult, error)
	Authenticate(ctx context.Context, cookie string) (app.Authenticated, error)
	Logout(ctx context.Context, cookie string) error
	MintToken(au app.Authenticated) (app.IssuedToken, error)
	Invite(ctx context.Context, actor domain.User, email string, role domain.Role) (domain.User, error)
	InviteOwner(ctx context.Context, tenantID uuid.UUID, email string) (domain.User, error)
	AcceptInvitation(ctx context.Context, token, password string) (domain.User, error)
	RequestPasswordReset(ctx context.Context, email string) error
	ResetPassword(ctx context.Context, token, password string) error
	ListUsers(ctx context.Context, actor domain.User) ([]domain.User, error)
	ChangeRole(ctx context.Context, actor domain.User, id uuid.UUID, role domain.Role) (domain.User, error)
	SetStatus(ctx context.Context, actor domain.User, id uuid.UUID, status string) (domain.User, error)

	// Second factor (7.3).
	AuthenticatePending(ctx context.Context, cookie string) (app.Authenticated, error)
	TwoFactorStatus(ctx context.Context, au app.Authenticated) (app.TwoFactorStatus, error)
	StartEnrollment(ctx context.Context, au app.Authenticated) (app.Enrollment, error)
	ConfirmEnrollment(ctx context.Context, au app.Authenticated, code, ip string) ([]string, error)
	VerifySecondFactor(ctx context.Context, au app.Authenticated, in app.SecondFactorInput, ip string) (int, error)
	RegenerateRecoveryCodes(ctx context.Context, au app.Authenticated, code, ip string) ([]string, error)
	StepUp(ctx context.Context, au app.Authenticated, in app.SecondFactorInput, ip string) (app.IssuedToken, error)
	ResetTwoFactor(ctx context.Context, actor domain.User, id uuid.UUID) error

	// Passkeys (WebAuthn), a second method next to TOTP.
	ListPasskeys(ctx context.Context, au app.Authenticated) ([]domain.Passkey, error)
	BeginPasskeyRegistration(ctx context.Context, au app.Authenticated, code, ip string) (uuid.UUID, *protocol.CredentialCreation, error)
	FinishPasskeyRegistration(ctx context.Context, au app.Authenticated, challenge uuid.UUID, name string, credential []byte) (domain.Passkey, error)
	RevokePasskey(ctx context.Context, au app.Authenticated, id uuid.UUID) error
	BeginPasskeyAssertion(ctx context.Context, au app.Authenticated) (uuid.UUID, *protocol.CredentialAssertion, error)

	// LedgerCore staff (7.5), invited with the admin token.
	InvitePlatformOperator(ctx context.Context, email string) (domain.User, error)
}

// WithAuth enables the console-user endpoints. trustForwardedFor makes the
// lockout read the client IP from X-Forwarded-For (only safe when identity is
// reachable solely through proxies that set it).
func (s *Server) WithAuth(auth AuthPort, trustForwardedFor bool) *Server {
	s.auth = auth
	s.trustXFF = trustForwardedFor
	return s
}

// WithConsoleToken sets the secret that lets the console's server report the
// client address (ClientIPHeader). Empty: that header is never read.
func (s *Server) WithConsoleToken(token string) *Server {
	s.consoleToken = token
	return s
}

func (s *Server) registerAuth(mux *http.ServeMux) {
	// Pre-session: the credentials travel in the body.
	mux.Handle("POST /v1/auth/login", s.consoleOnly(s.handleLogin))
	mux.Handle("POST /v1/auth/invitations/accept", s.consoleOnly(s.handleAcceptInvitation))
	mux.Handle("POST /v1/auth/password/forgot", s.consoleOnly(s.handleForgotPassword))
	mux.Handle("POST /v1/auth/password/reset", s.consoleOnly(s.handleResetPassword))
	// Session: cookie + CSRF header on everything that is not a read.
	mux.Handle("GET /v1/auth/session", s.session(s.handleSession))
	mux.Handle("POST /v1/auth/session/token", s.session(s.handleSessionToken))
	mux.Handle("POST /v1/auth/logout", s.consoleOnly(s.handleLogout))
	mux.Handle("GET /v1/users", s.session(s.handleListUsers))
	mux.Handle("POST /v1/users/invitations", s.session(s.handleInviteUser))
	mux.Handle("PATCH /v1/users/{id}", s.session(s.handleUpdateUser))
	mux.Handle("DELETE /v1/users/{id}/2fa", s.session(s.handleResetTwoFactor))
	s.registerTwoFactor(mux)
	s.registerPasskeys(mux)
	// Bootstrap: invite a tenant's first owner (admin token).
	mux.Handle("POST /v1/tenants/{id}/owner-invitations", s.admin(s.handleInviteOwner))
}

// consoleOnly refuses requests that carry an Origin header. The session
// endpoints are meant to be called by the console's server (same-origin proxy)
// and never by a browser cross-origin: browsers always attach Origin to
// cross-origin requests, so this closes the credentialed-CORS door that the
// CORS middleware would otherwise leave open (it allows any origin in dev).
func (s *Server) consoleOnly(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			httpx.WriteError(w, r, http.StatusForbidden, httpx.CodeForbidden, "this endpoint is not available cross-origin; call it through the console")
			return
		}
		next(w, r)
	})
}

type sessionHandler func(w http.ResponseWriter, r *http.Request, au app.Authenticated)

// session authenticates the cookie (active sessions only) and, for any method
// but GET/HEAD, the CSRF header. The audit actor becomes the user.
func (s *Server) session(next sessionHandler) http.Handler {
	return s.sessionWith(func(ctx context.Context, cookie string) (app.Authenticated, error) {
		return s.auth.Authenticate(ctx, cookie)
	}, next)
}

// pendingSession is session for the second-factor endpoints: it also accepts a
// password_verified session, which authorizes nothing else.
func (s *Server) pendingSession(next sessionHandler) http.Handler {
	return s.sessionWith(func(ctx context.Context, cookie string) (app.Authenticated, error) {
		return s.auth.AuthenticatePending(ctx, cookie)
	}, next)
}

func (s *Server) sessionWith(authenticate func(context.Context, string) (app.Authenticated, error), next sessionHandler) http.Handler {
	return s.consoleOnly(func(w http.ResponseWriter, r *http.Request) {
		c, _ := r.Cookie(SessionCookie)
		var cookie string
		if c != nil {
			cookie = c.Value
		}
		au, err := authenticate(r.Context(), cookie)
		if err != nil {
			if errors.Is(err, app.ErrInvalidCredentials) {
				clearSessionCookie(w)
				httpx.WriteError(w, r, http.StatusUnauthorized, httpx.CodeUnauthorized, "no active session")
				return
			}
			writeServiceError(w, r, err)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get(CSRFHeader)), []byte(au.Session.CSRFSecret)) != 1 {
				httpx.WriteError(w, r, http.StatusForbidden, httpx.CodeForbidden, "missing or wrong "+CSRFHeader+" header")
				return
			}
		}
		next(w, r.WithContext(audit.WithActor(r.Context(), "user:"+au.User.ID.String())), au)
	})
}

func setSessionCookie(w http.ResponseWriter, value string) {
	http.SetCookie(w, &http.Cookie{
		Name: SessionCookie, Value: value, Path: "/",
		MaxAge:   int(domain.SessionMaxAge.Seconds()),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: SessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clientIP(r *http.Request) string {
	if s.consoleToken != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get(ConsoleTokenHeader)), []byte(s.consoleToken)) == 1 {
		if ip, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get(ClientIPHeader))); err == nil {
			return ip.Unmap().String()
		}
	}
	if s.trustXFF {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first, _, _ := strings.Cut(xff, ",")
			return strings.TrimSpace(first)
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---- Shapes ----------------------------------------------------------------

type userResponse struct {
	ID          uuid.UUID  `json:"id"`
	Email       string     `json:"email"`
	Role        string     `json:"role"`
	Status      string     `json:"status"`
	CreatedAt   time.Time  `json:"created_at"`
	LastLoginAt *time.Time `json:"last_login_at"`
	// TwoFactorEnabled: the user has a confirmed authenticator.
	TwoFactorEnabled bool `json:"two_factor_enabled"`
}

func toUserResponse(u domain.User) userResponse {
	return userResponse{ID: u.ID, Email: u.Email, Role: string(u.Role), Status: u.Status, CreatedAt: u.CreatedAt, LastLoginAt: u.LastLoginAt, TwoFactorEnabled: u.TwoFactorEnabled}
}

type sessionResponse struct {
	User          userResponse  `json:"user"`
	Tenant        sessionTenant `json:"tenant"`
	Environment   string        `json:"environment"`
	AccountStatus string        `json:"account_status"`
	Scopes        []string      `json:"scopes"`
	CSRFToken     string        `json:"csrf_token"`
	ExpiresAt     time.Time     `json:"expires_at"`
}

type sessionTenant struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	Slug string    `json:"slug"`
}

func toSessionResponse(au app.Authenticated) sessionResponse {
	return sessionResponse{
		User:          toUserResponse(au.User),
		Tenant:        sessionTenant{ID: au.Tenant.ID, Name: au.Tenant.Name, Slug: au.Tenant.Slug},
		Environment:   au.Environment(),
		AccountStatus: string(au.Account),
		Scopes:        au.User.Role.Scopes(),
		CSRFToken:     au.Session.CSRFSecret,
		ExpiresAt:     au.Session.ExpiresAt,
	}
}

// ---- Pre-session handlers ----------------------------------------------------------------

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if req.Email == "" || req.Password == "" || len(req.Password) > 1024 {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "email and password are required")
		return
	}
	res, err := s.auth.Login(r.Context(), req.Email, req.Password, s.clientIP(r))
	var locked app.LockedOutError
	switch {
	case errors.As(err, &locked):
		secs := int(locked.RetryAfter.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		httpx.WriteError(w, r, http.StatusTooManyRequests, httpx.CodeRateLimited, "too many attempts; try again later")
		return
	case errors.Is(err, app.ErrInvalidCredentials):
		httpx.WriteError(w, r, http.StatusUnauthorized, httpx.CodeUnauthorized, "email or password is incorrect")
		return
	case err != nil:
		writeServiceError(w, r, err)
		return
	}
	setSessionCookie(w, res.Cookie)
	out := map[string]any{
		"user":       toUserResponse(res.User),
		"csrf_token": res.Session.CSRFSecret,
		// "active", or "password_verified" while the second factor is pending.
		"state": res.Session.State,
	}
	if res.Session.State != domain.SessionActive {
		// What the console must show next: the code prompt, or the enrolment
		// the user has to finish before anything else.
		out["second_factor"] = "enroll"
		if res.User.TwoFactorEnabled {
			out["second_factor"] = "verify"
		}
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

func (s *Server) handleAcceptInvitation(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil || req.Token == "" {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "token and password are required")
		return
	}
	u, err := s.auth.AcceptInvitation(r.Context(), req.Token, req.Password)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toUserResponse(u))
}

func (s *Server) handleForgotPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email string `json:"email"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if err := s.auth.RequestPasswordReset(r.Context(), req.Email); err != nil {
		writeServiceError(w, r, err)
		return
	}
	// Same answer whether or not the address belongs to anyone.
	httpx.WriteJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

func (s *Server) handleResetPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil || req.Token == "" {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "token and password are required")
		return
	}
	if err := s.auth.ResetPassword(r.Context(), req.Token, req.Password); err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusNoContent, nil)
}

// handleLogout needs the CSRF header only when the cookie maps to a live
// session; a stale or absent cookie just gets cleared.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	c, _ := r.Cookie(SessionCookie)
	if c != nil && c.Value != "" {
		if au, err := s.auth.Authenticate(r.Context(), c.Value); err == nil {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get(CSRFHeader)), []byte(au.Session.CSRFSecret)) != 1 {
				httpx.WriteError(w, r, http.StatusForbidden, httpx.CodeForbidden, "missing or wrong "+CSRFHeader+" header")
				return
			}
		}
		if err := s.auth.Logout(r.Context(), c.Value); err != nil {
			writeServiceError(w, r, err)
			return
		}
	}
	clearSessionCookie(w)
	httpx.WriteJSON(w, http.StatusNoContent, nil)
}

// ---- Session handlers ----------------------------------------------------------------

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	httpx.WriteJSON(w, http.StatusOK, toSessionResponse(au))
}

func (s *Server) handleSessionToken(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	tok, err := s.auth.MintToken(au)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, tok)
}

func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	users, err := s.auth.ListUsers(r.Context(), au.User)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	out := make([]userResponse, 0, len(users))
	for _, u := range users {
		out = append(out, toUserResponse(u))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Server) handleInviteUser(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	var req struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	u, err := s.auth.Invite(r.Context(), au.User, req.Email, domain.Role(req.Role))
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toUserResponse(u))
}

func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	var req struct {
		Role   *string `json:"role"`
		Status *string `json:"status"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	if (req.Role == nil) == (req.Status == nil) {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, "send exactly one of role or status")
		return
	}
	var u domain.User
	var err error
	if req.Role != nil {
		u, err = s.auth.ChangeRole(r.Context(), au.User, id, domain.Role(*req.Role))
	} else {
		u, err = s.auth.SetStatus(r.Context(), au.User, id, *req.Status)
	}
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toUserResponse(u))
}

func (s *Server) handleResetTwoFactor(w http.ResponseWriter, r *http.Request, au app.Authenticated) {
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	if err := s.auth.ResetTwoFactor(r.Context(), au.User, id); err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusNoContent, nil)
}

// ---- Admin ----------------------------------------------------------------

func (s *Server) handleInviteOwner(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	var req struct {
		Email string `json:"email"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, httpx.CodeValidationFailed, err.Error())
		return
	}
	u, err := s.auth.InviteOwner(r.Context(), tenantID, req.Email)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toUserResponse(u))
}
