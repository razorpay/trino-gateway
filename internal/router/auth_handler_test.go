package router

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/razorpay/trino-gateway/pkg/logger"
	gatewayv1 "github.com/razorpay/trino-gateway/rpc/gateway"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// usernamesFormerlyExempt were hardcoded in AuthHandler and skipped credential
// validation on non-delegated ports (ISS-3925810). They must now be treated
// like any other BasicAuth caller.
var usernamesFormerlyExempt = []string{
	"capital-scorecard",
	"care",
	"cyber-helpdesk",
	"datum",
	"disputes",
	"magic-checkout",
	"partnerships",
	"prod_api",
	"api-service-payments.de-apps@razorpay.com",
	"settlements",
}

type stubPolicyApi struct {
	gatewayv1.PolicyApi
	delegated bool
}

func (s *stubPolicyApi) EvaluateAuthDelegationForClient(context.Context, *gatewayv1.EvaluateAuthDelegationRequest) (*gatewayv1.EvaluateAuthDelegationResponse, error) {
	return &gatewayv1.EvaluateAuthDelegationResponse{IsAuthDelegated: s.delegated}, nil
}

// stubAuthService accepts exactly one username/password pair and counts calls.
type stubAuthService struct {
	user     string
	password string
	err      error
	calls    int
}

func (s *stubAuthService) Authenticate(_ *context.Context, username, password string) (bool, error) {
	s.calls++
	if s.err != nil {
		return false, s.err
	}
	return username == s.user && password == s.password, nil
}

// randomSecret returns a fresh throwaway value so no credential literal is
// committed with the tests.
func randomSecret(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return hex.EncodeToString(b)
}

type handlerOutcome struct {
	status         int
	reachedBackend bool
	backendHeaders http.Header
}

func invokeAuthHandler(t *testing.T, delegated bool, auth *stubAuthService, shape func(*http.Request)) handlerOutcome {
	t.Helper()

	l, err := logger.NewLogger(logger.Config{LogLevel: logger.Warn})
	require.NoError(t, err)
	ctx := context.WithValue(context.Background(), logger.LoggerCtxKey, l)

	srv := &RouterServer{
		port:             8082,
		gatewayApiClient: &GatewayApiClient{Policy: &stubPolicyApi{delegated: delegated}},
		authService:      auth,
	}

	out := handlerOutcome{}
	backend := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		out.reachedBackend = true
		out.backendHeaders = req.Header.Clone()
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/statement", nil)
	shape(req)
	rec := httptest.NewRecorder()
	srv.AuthHandler(&ctx, backend).ServeHTTP(rec, req)

	out.status = rec.Code
	return out
}

func TestNonDelegated_FormerlyExemptUser_WrongPasswordRejected(t *testing.T) {
	for _, user := range usernamesFormerlyExempt {
		t.Run(user, func(t *testing.T) {
			auth := &stubAuthService{user: user, password: randomSecret(t)}
			out := invokeAuthHandler(t, false, auth, func(req *http.Request) {
				req.SetBasicAuth(user, randomSecret(t))
				req.Header.Set("X-Trino-User", user)
			})
			assert.Equal(t, http.StatusUnauthorized, out.status)
			assert.False(t, out.reachedBackend, "must not reach backend")
			assert.Equal(t, 1, auth.calls, "credential must be checked with the provider")
		})
	}
}

func TestNonDelegated_FormerlyExemptUser_CannotPickAnotherPrincipal(t *testing.T) {
	secret := randomSecret(t)
	auth := &stubAuthService{user: "care", password: secret}
	out := invokeAuthHandler(t, false, auth, func(req *http.Request) {
		req.SetBasicAuth("care", secret)
		req.Header.Set("X-Trino-User", "admin")
	})
	assert.Equal(t, http.StatusUnauthorized, out.status)
	assert.False(t, out.reachedBackend)
	assert.Zero(t, auth.calls, "principal mismatch must be rejected before the provider is called")
}

func TestNonDelegated_ValidCredentials_ProxiedWithoutAuthorizationHeader(t *testing.T) {
	secret := randomSecret(t)
	auth := &stubAuthService{user: "care", password: secret}
	out := invokeAuthHandler(t, false, auth, func(req *http.Request) {
		req.SetBasicAuth("care", secret)
		req.Header.Set("X-Trino-User", "care")
	})
	assert.Equal(t, http.StatusOK, out.status)
	assert.True(t, out.reachedBackend)
	assert.Empty(t, out.backendHeaders.Get("Authorization"), "credentials must not be forwarded")
	assert.Equal(t, "care", out.backendHeaders.Get("X-Trino-User"))
}

func TestNonDelegated_EmptyPassword_RejectedWithoutProviderCall(t *testing.T) {
	auth := &stubAuthService{user: "someone@razorpay.com", password: ""}
	out := invokeAuthHandler(t, false, auth, func(req *http.Request) {
		req.SetBasicAuth("someone@razorpay.com", "")
		req.Header.Set("X-Trino-User", "someone@razorpay.com")
	})
	assert.Equal(t, http.StatusUnauthorized, out.status)
	assert.False(t, out.reachedBackend)
	assert.Zero(t, auth.calls, "an empty password must never reach the provider")
}

func TestNonDelegated_ProviderError_NotProxied(t *testing.T) {
	auth := &stubAuthService{err: errors.New("validation provider unreachable")}
	out := invokeAuthHandler(t, false, auth, func(req *http.Request) {
		req.SetBasicAuth("care", randomSecret(t))
		req.Header.Set("X-Trino-User", "care")
	})
	assert.Equal(t, http.StatusNotFound, out.status)
	assert.False(t, out.reachedBackend)
}

// Non-delegated ports (for example the in-cluster Airflow port) rely on the
// backend for authentication when no BasicAuth is presented. That pass-through
// is intentional and must survive the removal of the exempt list.
func TestNonDelegated_NoBasicAuth_PassesThrough(t *testing.T) {
	auth := &stubAuthService{}
	out := invokeAuthHandler(t, false, auth, func(req *http.Request) {
		req.Header.Set("X-Trino-User", "airflow")
	})
	assert.Equal(t, http.StatusOK, out.status)
	assert.True(t, out.reachedBackend)
	assert.Zero(t, auth.calls)
}

func TestDelegated_ValidCredentials_StillProxied(t *testing.T) {
	secret := randomSecret(t)
	auth := &stubAuthService{user: "someone@razorpay.com", password: secret}
	out := invokeAuthHandler(t, true, auth, func(req *http.Request) {
		req.SetBasicAuth("someone@razorpay.com", secret)
		req.Header.Set("X-Trino-User", "someone@razorpay.com")
	})
	assert.Equal(t, http.StatusOK, out.status)
	assert.True(t, out.reachedBackend)
	assert.Empty(t, out.backendHeaders.Get("Authorization"))
}

// The delegated branch rejects a request that carries no password at all,
// while the non-delegated branch passes it through. This is the one input on
// which the two branches diverge, so it pins that the policy flag is honoured.
func TestDelegated_NoCredentials_Rejected(t *testing.T) {
	auth := &stubAuthService{}
	out := invokeAuthHandler(t, true, auth, func(req *http.Request) {
		req.Header.Set("X-Trino-User", "someone@razorpay.com")
	})
	assert.Equal(t, http.StatusUnauthorized, out.status)
	assert.False(t, out.reachedBackend, "delegated port must not pass through without a password")
	assert.Zero(t, auth.calls)
}

// A client that sends BasicAuth but no X-Trino-User header fails the principal
// match. This is the first thing a formerly exempt caller will hit if it was
// relying on the skip.
func TestNonDelegated_BasicAuthWithoutPrincipalHeader_Rejected(t *testing.T) {
	secret := randomSecret(t)
	auth := &stubAuthService{user: "care", password: secret}
	out := invokeAuthHandler(t, false, auth, func(req *http.Request) {
		req.SetBasicAuth("care", secret)
	})
	assert.Equal(t, http.StatusUnauthorized, out.status)
	assert.False(t, out.reachedBackend)
	assert.Zero(t, auth.calls)
}
