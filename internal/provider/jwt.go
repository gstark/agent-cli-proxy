package provider

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// ParseJWTClaims decodes the unverified JSON payload claims of a JWT.
func ParseJWTClaims(token string) (map[string]any, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, false
	}
	payload, err := decodeBase64URL(parts[1])
	if err != nil {
		return nil, false
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, false
	}
	return claims, true
}

// ParseJWTExpiry extracts the standard "exp" claim from an unverified JWT payload.
// Returns (zero, false) when the token is not a JWT or has no numeric exp claim.
func ParseJWTExpiry(token string) (time.Time, bool) {
	claims, ok := ParseJWTClaims(token)
	if !ok {
		return time.Time{}, false
	}
	expVal, ok := claims["exp"].(float64)
	if !ok || expVal <= 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(expVal), 0).UTC(), true
}

func decodeBase64URL(s string) ([]byte, error) {
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.URLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return nil, errors.New("invalid base64url segment")
}
