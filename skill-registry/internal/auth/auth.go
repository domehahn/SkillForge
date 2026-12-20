package auth

import (
	"context"
	"database/sql"
	"net"
	"net/http"
	"strings"
)

type contextKey string

const actorKey contextKey = "actor"
const userKey contextKey = "user"
const scopesKey contextKey = "scopes"

// Authenticator handles token-based authentication
type Authenticator struct {
	enabled  bool
	userRepo *UserRepository
	// clientCerts, when set, makes a verified and mapped TLS client certificate the authentication of every request.
	clientCerts *ClientCertAuth
}

// NewAuthenticator creates a new authenticator
func NewAuthenticator(enabled bool, db *sql.DB) (*Authenticator, error) {
	return NewAuthenticatorWithBcryptCost(enabled, db, 10)
}

// NewAuthenticatorWithBcryptCost creates an authenticator with configurable password hashing cost.
func NewAuthenticatorWithBcryptCost(enabled bool, db *sql.DB, bcryptCost int) (*Authenticator, error) {
	userRepo, err := NewUserRepositoryWithBcryptCost(db, bcryptCost)
	if err != nil {
		return nil, err
	}

	return &Authenticator{
		enabled:  enabled,
		userRepo: userRepo,
	}, nil
}

// GetUserRepo returns the user repository
func (a *Authenticator) GetUserRepo() *UserRepository {
	return a.userRepo
}

// Middleware returns an authentication middleware
func (a *Authenticator) Middleware(requiredScopes ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Client-certificate (mTLS) authentication: the certificate is the identity; a bearer token may only narrow it.
			if a.clientCerts != nil {
				a.withCertPrincipal(w, r, requiredScopes, next)
				return
			}
			// Authentication disabled: only the explicit loopback-only development mode gets here (config.Validate
			// refuses to start otherwise). Defence in depth: anything that did not arrive over loopback, or that
			// went through a proxy, is refused. The anonymous actor can read and publish/yank, nothing administrative.
			if !a.enabled {
				if !directLoopback(r) {
					http.Error(w, `{"error": {"code": "FORBIDDEN", "message": "Unauthenticated mode accepts loopback connections only"}}`, http.StatusForbidden)
					return
				}
				ctx := context.WithValue(r.Context(), actorKey, "anonymous")
				ctx = context.WithValue(ctx, scopesKey, []string{"read", "write"})
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			// Extract token
			authHeader := r.Header.Get("Authorization")
			if authHeader == "" {
				if len(requiredScopes) > 0 {
					http.Error(w, `{"error": {"code": "UNAUTHORIZED", "message": "Missing authorization header"}}`, http.StatusUnauthorized)
					return
				}
				// No auth required for this endpoint (public read access)
				ctx := context.WithValue(r.Context(), actorKey, "anonymous")
				ctx = context.WithValue(ctx, scopesKey, []string{"read"})
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			parts := strings.SplitN(authHeader, " ", 2)
			if len(parts) != 2 || parts[0] != "Bearer" {
				http.Error(w, `{"error": {"code": "UNAUTHORIZED", "message": "Invalid authorization header"}}`, http.StatusUnauthorized)
				return
			}

			token := parts[1]
			user, scopes, err := a.userRepo.ValidateToken(r.Context(), token)
			if err != nil {
				http.Error(w, `{"error": {"code": "UNAUTHORIZED", "message": "Invalid or expired token"}}`, http.StatusUnauthorized)
				return
			}

			// Check if token has required scopes
			if len(requiredScopes) > 0 && !hasScopes(scopes, requiredScopes) {
				http.Error(w, `{"error": {"code": "FORBIDDEN", "message": "Insufficient permissions"}}`, http.StatusForbidden)
				return
			}

			// Add user, actor and scopes to context
			ctx := context.WithValue(r.Context(), actorKey, user.Username)
			ctx = context.WithValue(ctx, userKey, user)
			ctx = context.WithValue(ctx, scopesKey, scopes)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// directLoopback is true when the TCP peer is a loopback address and no proxy header is present.
func directLoopback(r *http.Request) bool {
	for _, h := range []string{"X-Forwarded-For", "Forwarded", "X-Real-Ip"} {
		if r.Header.Get(h) != "" {
			return false
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ActorFromContext retrieves the actor from context
func ActorFromContext(ctx context.Context) string {
	if actor, ok := ctx.Value(actorKey).(string); ok {
		return actor
	}
	return "anonymous"
}

// UserFromContext retrieves the user from context
func UserFromContext(ctx context.Context) *User {
	if user, ok := ctx.Value(userKey).(*User); ok {
		return user
	}
	return nil
}

// ScopesFromContext retrieves the scopes from context
func ScopesFromContext(ctx context.Context) []string {
	if scopes, ok := ctx.Value(scopesKey).([]string); ok {
		return scopes
	}
	return []string{}
}

func hasScopes(userScopes, requiredScopes []string) bool {
	scopeMap := make(map[string]bool)
	for _, s := range userScopes {
		scopeMap[s] = true
	}
	if scopeMap["admin"] {
		return true
	}
	for _, required := range requiredScopes {
		if !scopeMap[required] {
			return false
		}
	}
	return true
}

// IsAdmin reports whether the request acts with administrator authority: the principal has the administrator role
// AND the credential it presented carries the "admin" scope. A narrowly scoped credential (a read-only or publish-only
// token or client certificate) of an administrator account never elevates to administrator.
func IsAdmin(ctx context.Context) bool {
	user := UserFromContext(ctx)
	if user == nil || user.Role != "admin" {
		return false
	}
	for _, s := range ScopesFromContext(ctx) {
		if s == "admin" {
			return true
		}
	}
	return false
}
