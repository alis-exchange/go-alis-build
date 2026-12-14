package serviceproxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"

	"google.golang.org/grpc/metadata"
)

// Only inspect metadata the application has prepared for forwarding. Ingress
// authentication and validation of caller credentials belong to the application.
func hasForwardedCaller(ctx context.Context) bool {
	md, _ := metadata.FromOutgoingContext(ctx)
	for _, key := range []string{"x-alis-forwarded-authorization", "authorization"} {
		values := md.Get(key)
		if len(values) > 0 && hasTokenSubject(values[0]) {
			return true
		}
	}
	values := md.Get("x-alis-identity")
	return len(values) > 0 && hasSubject([]byte(values[len(values)-1]))
}

func hasTokenSubject(value string) bool {
	value = strings.TrimSpace(value)
	if scheme, token, ok := strings.Cut(value, " "); ok && strings.EqualFold(scheme, "Bearer") {
		value = strings.TrimSpace(token)
	}
	parts := strings.Split(value, ".")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	return err == nil && hasSubject(payload)
}

func hasSubject(payload []byte) bool {
	var claims struct {
		Subject string `json:"sub"`
	}
	return json.Unmarshal(payload, &claims) == nil && strings.TrimSpace(claims.Subject) != ""
}
