package security

import (
	"github.com/gin-gonic/gin"
)

const claimsContextKey = "keycloak_claims"

// IsServiceRequest reports whether the request carries the shared service key (X-Swimresults-Service).
// Usable in handlers of public routes, where the middleware doesn't check it.
func IsServiceRequest(c *gin.Context) bool {
	if config == nil {
		return false
	}
	return isServiceRequest(c)
}

// OptionalClaims returns the caller's claims on any route: the ones stored by the middleware, otherwise the
// validated Authorization header. Without a header it returns (nil, nil); an invalid token is an error, so callers
// can answer 401 instead of silently treating the caller as anonymous.
func OptionalClaims(c *gin.Context) (*KeycloakClaims, error) {
	if claims := GetKeycloakClaims(c); claims != nil {
		return claims, nil
	}
	header := c.GetHeader("Authorization")
	if header == "" {
		return nil, nil
	}
	claims, err := ValidateAuthorizationHeader(header)
	if err != nil {
		return nil, err
	}
	c.Set(claimsContextKey, claims)
	c.Set("user_id", claims.Subject)
	return claims, nil
}

// IsAdmin reports whether the claims have the realm role admin. Nil-safe.
func IsAdmin(claims *KeycloakClaims) bool {
	return claims != nil && claims.HasRole("admin")
}

// IsManager reports whether the claims have the realm role manager or admin. Nil-safe.
func IsManager(claims *KeycloakClaims) bool {
	return claims != nil && isAuthorizedForManager(claims)
}

// CanAccessMeeting applies the PermissionMeeting rule (admin, or manager with the meeting id in the events claim)
// for handlers that resolve the meeting id themselves, e.g. from a stored document. Nil-safe.
func CanAccessMeeting(claims *KeycloakClaims, meetingID string) bool {
	return claims != nil && meetingID != "" && isAuthorizedForMeeting(claims, meetingID)
}
