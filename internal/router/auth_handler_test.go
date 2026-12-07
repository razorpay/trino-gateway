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
)

type fakePolicyApi struct {
	gatewayv1.PolicyApi
	isAuthDelegated bool
}

func (f *fakePolicyApi) EvaluateAuthDelegationForClient(context.Context, *gatewayv1.EvaluateAuthDelegationRequest) (*gatewayv1.EvaluateAuthDelegationResponse, error) {
	return &gatewayv1.EvaluateAuthDelegationResponse{IsAuthDelegated: f.isAuthDelegated}, nil
}

// fakeAuthService accepts exactly one username/password pair.
type fakeAuthService struct {
	validUser     string
	validPassword string
	err           error
	calls         int
}

func (f *fakeAuthService) Authenticate(_ *context.Context, username string, password string) (bool, error) {
	f.calls++
	if f.err != nil {
		return false, f.err
	}
	return username == f.validUser && password == f.validPassword, nil
}

// testPassword returns a throwaway password generated at runtime, so the
// tests carry no credential literals. Two calls never return the same value.
func testPassword(t *testing.T) string {
	t.Helper()

	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("failed to generate test password: %v", err)
	}
	return hex.EncodeToString(b)
}

type authHandlerResult struct {
	status        int
	proxied       bool
	proxiedHeader http.Header
	authCalls     int
}

func runNonDelegatedAuthHandler(t *testing.T, authSvc *fakeAuthService, build func(req *http.Request)) authHandlerResult {
	t.Helper()
	return runAuthHandler(t, false, authSvc, build)
}

func runAuthHandler(t *testing.T, isAuthDelegated bool, authSvc *fakeAuthService, build func(req *http.Request)) authHandlerResult {
	t.Helper()

	l, err := logger.NewLogger(logger.Config{LogLevel: logger.Warn})
	if err != nil {
		t.Fatalf("failed to initialize logger: %v", err)
	}
	ctx := context.WithValue(context.Background(), logger.LoggerCtxKey, l)

	r := &RouterServer{
		port:             8080,
		gatewayApiClient: &GatewayApiClient{Policy: &fakePolicyApi{isAuthDelegated: isAuthDelegated}},
		authService:      authSvc,
	}

	res := authHandlerResult{}
	next := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		res.proxied = true
		res.proxiedHeader = req.Header.Clone()
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/statement", nil)
	build(req)
	rec := httptest.NewRecorder()

	r.AuthHandler(&ctx, next).ServeHTTP(rec, req)

	res.status = rec.Code
	res.authCalls = authSvc.calls
	return res
}

// Every username that used to be on the hardcoded exempt list.
var formerlyExemptedUsers = []string{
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

func Test_AuthHandler_NonDelegated_FormerlyExemptUserWithWrongPasswordIsRejected(t *testing.T) {
	for _, user := range formerlyExemptedUsers {
		t.Run(user, func(t *testing.T) {
			authSvc := &fakeAuthService{validUser: user, validPassword: testPassword(t)}
			wrongPassword := testPassword(t)

			res := runNonDelegatedAuthHandler(t, authSvc, func(req *http.Request) {
				req.SetBasicAuth(user, wrongPassword)
				req.Header.Set("X-Trino-User", user)
			})

			assert.Equal(t, http.StatusUnauthorized, res.status)
			assert.False(t, res.proxied, "request must not reach the backend")
		})
	}
}

func Test_AuthHandler_NonDelegated_FormerlyExemptUserCannotSpoofPrincipal(t *testing.T) {
	password := testPassword(t)
	authSvc := &fakeAuthService{validUser: "care", validPassword: password}

	res := runNonDelegatedAuthHandler(t, authSvc, func(req *http.Request) {
		req.SetBasicAuth("care", password)
		req.Header.Set("X-Trino-User", "admin")
	})

	assert.Equal(t, http.StatusUnauthorized, res.status)
	assert.False(t, res.proxied, "request must not reach the backend")
}

func Test_AuthHandler_NonDelegated_FormerlyExemptUserWithValidPasswordIsProxiedWithoutAuthorization(t *testing.T) {
	password := testPassword(t)
	authSvc := &fakeAuthService{validUser: "care", validPassword: password}

	res := runNonDelegatedAuthHandler(t, authSvc, func(req *http.Request) {
		req.SetBasicAuth("care", password)
		req.Header.Set("X-Trino-User", "care")
	})

	assert.Equal(t, http.StatusOK, res.status)
	assert.True(t, res.proxied)
	assert.Empty(t, res.proxiedHeader.Get("Authorization"), "credentials must not be forwarded to the backend")
}

func Test_AuthHandler_NonDelegated_EmptyPasswordIsRejectedWithoutCallingProvider(t *testing.T) {
	authSvc := &fakeAuthService{validUser: "someone", validPassword: ""}

	res := runNonDelegatedAuthHandler(t, authSvc, func(req *http.Request) {
		req.SetBasicAuth("someone", "")
		req.Header.Set("X-Trino-User", "someone")
	})

	assert.Equal(t, http.StatusUnauthorized, res.status)
	assert.False(t, res.proxied, "request must not reach the backend")
	assert.Zero(t, res.authCalls, "an empty password must not be sent to the validation provider")
}

func Test_AuthHandler_NonDelegated_RegularUserWithValidPasswordIsProxied(t *testing.T) {
	password := testPassword(t)
	authSvc := &fakeAuthService{validUser: "someone@razorpay.com", validPassword: password}

	res := runNonDelegatedAuthHandler(t, authSvc, func(req *http.Request) {
		req.SetBasicAuth("someone@razorpay.com", password)
		req.Header.Set("X-Trino-User", "someone@razorpay.com")
	})

	assert.Equal(t, http.StatusOK, res.status)
	assert.True(t, res.proxied)
	assert.Empty(t, res.proxiedHeader.Get("Authorization"))
}

func Test_AuthHandler_NonDelegated_RequestWithoutBasicAuthIsStillProxied(t *testing.T) {
	authSvc := &fakeAuthService{}

	res := runNonDelegatedAuthHandler(t, authSvc, func(req *http.Request) {
		req.Header.Set("X-Trino-User", "cyber-helpdesk")
	})

	assert.Equal(t, http.StatusOK, res.status)
	assert.True(t, res.proxied)
	assert.Zero(t, res.authCalls)
}

func Test_AuthHandler_NonDelegated_ProviderErrorIsNotProxied(t *testing.T) {
	password := testPassword(t)
	authSvc := &fakeAuthService{err: errors.New("validation provider unreachable")}

	res := runNonDelegatedAuthHandler(t, authSvc, func(req *http.Request) {
		req.SetBasicAuth("care", password)
		req.Header.Set("X-Trino-User", "care")
	})

	assert.Equal(t, http.StatusNotFound, res.status)
	assert.False(t, res.proxied, "request must not reach the backend when validation fails")
}

// The delegated branch rejects a request that carries no password at all,
// while the non-delegated branch passes it through. This is the one input on
// which the two branches diverge, so it pins that the policy flag is honoured.
func Test_AuthHandler_Delegated_NoCredentialsIsRejected(t *testing.T) {
	authSvc := &fakeAuthService{}

	res := runAuthHandler(t, true, authSvc, func(req *http.Request) {
		req.Header.Set("X-Trino-User", "someone@razorpay.com")
	})

	assert.Equal(t, http.StatusUnauthorized, res.status)
	assert.False(t, res.proxied, "delegated port must not pass through without a password")
	assert.Zero(t, res.authCalls)
}

// A client that sends BasicAuth but no X-Trino-User header fails the principal
// match before the provider is consulted. This is the first thing a formerly
// exempt caller hits if it relied on the skip.
func Test_AuthHandler_NonDelegated_BasicAuthWithoutPrincipalHeaderIsRejected(t *testing.T) {
	password := testPassword(t)
	authSvc := &fakeAuthService{validUser: "care", validPassword: password}

	res := runNonDelegatedAuthHandler(t, authSvc, func(req *http.Request) {
		req.SetBasicAuth("care", password)
	})

	assert.Equal(t, http.StatusUnauthorized, res.status)
	assert.False(t, res.proxied, "request must not reach the backend")
	assert.Zero(t, res.authCalls, "principal mismatch must be rejected before the provider is called")
}
