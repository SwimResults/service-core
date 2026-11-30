package security

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupTestAuth(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)

	previous := config
	t.Cleanup(func() { config = previous })
	InitAuthMiddleware(&AuthMiddlewareConfig{ServiceKey: "svc-key", TokenPublicKey: base64.StdEncoding.EncodeToString(der)})
	return key
}

func signToken(t *testing.T, key *rsa.PrivateKey, sub string, roles []string, events []string) string {
	t.Helper()
	claims := &KeycloakClaims{Events: events}
	claims.Subject = sub
	claims.ExpiresAt = jwt.NewNumericDate(time.Now().Add(time.Hour))
	claims.RealmAccess.Roles = roles
	signed, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(key)
	require.NoError(t, err)
	return signed
}

func testContext(header map[string]string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/meeting", nil)
	for k, v := range header {
		c.Request.Header.Set(k, v)
	}
	return c
}

func TestOptionalClaims(t *testing.T) {
	key := setupTestAuth(t)

	claims, err := OptionalClaims(testContext(nil))
	assert.NoError(t, err)
	assert.Nil(t, claims, "anonymous caller")

	_, err = OptionalClaims(testContext(map[string]string{"Authorization": "Bearer nope"}))
	assert.Error(t, err, "invalid token is an error, not anonymous")

	c := testContext(map[string]string{"Authorization": "Bearer " + signToken(t, key, "u1", []string{"manager"}, []string{"BGF26"})})
	claims, err = OptionalClaims(c)
	require.NoError(t, err)
	assert.Equal(t, "u1", claims.Subject)
	assert.Same(t, claims, GetKeycloakClaims(c), "stored for later handlers")
	assert.Equal(t, "u1", GetUserID(c))
}

func TestIsServiceRequest(t *testing.T) {
	setupTestAuth(t)
	assert.True(t, IsServiceRequest(testContext(map[string]string{"X-Swimresults-Service": "svc-key"})))
	assert.False(t, IsServiceRequest(testContext(map[string]string{"X-Swimresults-Service": "other"})))
	assert.False(t, IsServiceRequest(testContext(nil)))

	config = nil
	assert.False(t, IsServiceRequest(testContext(map[string]string{"X-Swimresults-Service": "svc-key"})))
}

func TestRoleHelpers(t *testing.T) {
	admin := &KeycloakClaims{}
	admin.RealmAccess.Roles = []string{"admin"}
	manager := &KeycloakClaims{Events: []string{"BGF26"}}
	manager.RealmAccess.Roles = []string{"manager"}
	user := &KeycloakClaims{Events: []string{"BGF26"}}

	assert.True(t, IsAdmin(admin))
	assert.False(t, IsAdmin(manager))
	assert.False(t, IsAdmin(nil))

	assert.True(t, IsManager(admin))
	assert.True(t, IsManager(manager))
	assert.False(t, IsManager(user))
	assert.False(t, IsManager(nil))

	assert.True(t, CanAccessMeeting(admin, "ANY1"))
	assert.True(t, CanAccessMeeting(manager, "BGF26"))
	assert.False(t, CanAccessMeeting(manager, "IESC25"))
	assert.False(t, CanAccessMeeting(user, "BGF26"), "events claim without manager role")
	assert.False(t, CanAccessMeeting(admin, ""))
	assert.False(t, CanAccessMeeting(nil, "BGF26"))
}
