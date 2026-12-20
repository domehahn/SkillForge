package auth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// AllowedScopes are the credential scopes the registry knows. A client-certificate identity may hold any subset.
var AllowedScopes = []string{"read", "write", "delete", "admin", "token:create", "token:revoke", "namespace:admin"}

// ClientIdentity maps a verified client certificate to a registry principal and the scopes that certificate grants.
// Exactly one matcher is set: URISAN (an exact URI subject alternative name, e.g. a SPIFFE ID) or CommonName (the exact
// subject common name). The principal (Username) must exist as a registry user; its namespace roles and account role apply
// as for a token, narrowed to Scopes.
type ClientIdentity struct {
	URISAN     string   `yaml:"uri_san"`
	CommonName string   `yaml:"common_name"`
	Username   string   `yaml:"username"`
	Scopes     []string `yaml:"scopes"`
}

func (c ClientIdentity) matcher() string {
	if c.URISAN != "" {
		return "uri:" + c.URISAN
	}
	return "cn:" + c.CommonName
}

// ClientCertAuth authenticates requests by their verified TLS client certificate.
type ClientCertAuth struct {
	identities []ClientIdentity
	now        func() time.Time
}

// NewClientCertAuth validates the identity mapping. It refuses empty, ambiguous or over-broad mappings.
func NewClientCertAuth(identities []ClientIdentity) (*ClientCertAuth, error) {
	if err := ValidateClientIdentities(identities); err != nil {
		return nil, err
	}
	return &ClientCertAuth{identities: append([]ClientIdentity(nil), identities...), now: time.Now}, nil
}

// ValidateClientIdentities checks a client-certificate identity mapping.
func ValidateClientIdentities(identities []ClientIdentity) error {
	if len(identities) == 0 {
		return errors.New("at least one client certificate identity is required")
	}
	seen := map[string]bool{}
	for i, id := range identities {
		if (id.URISAN == "") == (id.CommonName == "") {
			return fmt.Errorf("identity %d: set exactly one of uri_san or common_name", i)
		}
		if strings.TrimSpace(id.URISAN) != id.URISAN || strings.TrimSpace(id.CommonName) != id.CommonName || strings.ContainsAny(id.URISAN+id.CommonName, "*?") {
			return fmt.Errorf("identity %d: matchers are exact values (no surrounding space, no wildcards)", i)
		}
		if strings.TrimSpace(id.Username) == "" {
			return fmt.Errorf("identity %d: username is required", i)
		}
		if len(id.Scopes) == 0 {
			return fmt.Errorf("identity %d (%s): at least one scope is required", i, id.Username)
		}
		for _, s := range id.Scopes {
			if !containsString(AllowedScopes, s) {
				return fmt.Errorf("identity %d (%s): unknown scope %q", i, id.Username, s)
			}
		}
		if seen[id.matcher()] {
			return fmt.Errorf("identity %d: duplicate matcher %s", i, id.matcher())
		}
		seen[id.matcher()] = true
	}
	return nil
}

// match returns the single identity a certificate maps to. A certificate matching several identities is refused.
func (c *ClientCertAuth) match(cert *x509.Certificate) (*ClientIdentity, error) {
	var found *ClientIdentity
	for i := range c.identities {
		id := &c.identities[i]
		ok := false
		if id.URISAN != "" {
			for _, u := range cert.URIs {
				if u.String() == id.URISAN {
					ok = true
				}
			}
		} else {
			ok = cert.Subject.CommonName == id.CommonName
		}
		if !ok {
			continue
		}
		if found != nil {
			return nil, errors.New("client certificate matches more than one identity")
		}
		found = id
	}
	if found == nil {
		return nil, errors.New("client certificate is not mapped to a registry principal")
	}
	return found, nil
}

// LoadClientCAPool reads a PEM bundle of client CA certificates. It fails when the file holds no certificate.
func LoadClientCAPool(caFile string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("client CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("client CA file %q contains no PEM certificate", caFile)
	}
	return pool, nil
}

// ServerTLSConfig returns the server TLS configuration that demands and verifies a client certificate issued by the
// given CA pool (TLS 1.2+). Go's verification also enforces validity period and the clientAuth extended key usage.
func ServerTLSConfig(clientCAs *x509.CertPool) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs:  clientCAs,
	}
}

// SetClientCertAuth switches the authenticator to client-certificate authentication: every request must carry a verified
// client certificate mapped to an existing principal. A bearer token is then optional and may only narrow the scopes of the
// same principal.
func (a *Authenticator) SetClientCertAuth(c *ClientCertAuth) { a.clientCerts = c }

// ClientCertEnabled reports whether client-certificate authentication is active.
func (a *Authenticator) ClientCertEnabled() bool { return a.clientCerts != nil }

type certError struct {
	status int
	code   string
	msg    string
}

// certPrincipal derives the principal of a request from its verified client certificate (and an optional bearer token of
// the same principal). It fails closed.
func (a *Authenticator) certPrincipal(r *http.Request) (*User, []string, *certError) {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		return nil, nil, &certError{http.StatusUnauthorized, "UNAUTHORIZED", "A verified client certificate is required"}
	}
	leaf := r.TLS.VerifiedChains[0][0]
	if now := a.clientCerts.now(); now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
		return nil, nil, &certError{http.StatusUnauthorized, "UNAUTHORIZED", "Client certificate is not valid at this time"}
	}
	id, err := a.clientCerts.match(leaf)
	if err != nil {
		return nil, nil, &certError{http.StatusForbidden, "FORBIDDEN", err.Error()}
	}
	user, err := a.userRepo.GetUser(r.Context(), id.Username)
	if err != nil || user == nil {
		return nil, nil, &certError{http.StatusForbidden, "FORBIDDEN", "The principal of this client certificate does not exist"}
	}
	scopes := append([]string(nil), id.Scopes...)
	if authHeader := r.Header.Get("Authorization"); authHeader != "" {
		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 || parts[0] != "Bearer" {
			return nil, nil, &certError{http.StatusUnauthorized, "UNAUTHORIZED", "Invalid authorization header"}
		}
		tokUser, tokScopes, err := a.userRepo.ValidateToken(r.Context(), parts[1])
		if err != nil {
			return nil, nil, &certError{http.StatusUnauthorized, "UNAUTHORIZED", "Invalid or expired token"}
		}
		if tokUser.ID != user.ID {
			return nil, nil, &certError{http.StatusUnauthorized, "UNAUTHORIZED", "The token does not belong to the client certificate principal"}
		}
		scopes = intersectScopes(scopes, tokScopes)
	}
	return user, scopes, nil
}

func (a *Authenticator) withCertPrincipal(w http.ResponseWriter, r *http.Request, requiredScopes []string, next http.Handler) {
	user, scopes, cerr := a.certPrincipal(r)
	if cerr != nil {
		writeAuthError(w, cerr.status, cerr.code, cerr.msg)
		return
	}
	if len(requiredScopes) > 0 && !hasScopes(scopes, requiredScopes) {
		writeAuthError(w, http.StatusForbidden, "FORBIDDEN", "Insufficient permissions")
		return
	}
	ctx := context.WithValue(r.Context(), actorKey, user.Username)
	ctx = context.WithValue(ctx, userKey, user)
	ctx = context.WithValue(ctx, scopesKey, scopes)
	next.ServeHTTP(w, r.WithContext(ctx))
}

// ClientCertificateGate refuses every request without a verified, mapped client certificate when client-certificate
// authentication is enabled (also on routes without an authentication middleware). It is a no-op otherwise.
func (a *Authenticator) ClientCertificateGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.clientCerts == nil {
			next.ServeHTTP(w, r)
			return
		}
		a.withCertPrincipal(w, r, nil, next)
	})
}

// intersectScopes keeps what both scope sets grant ("admin" counts as granting every scope).
func intersectScopes(a, b []string) []string {
	var out []string
	add := func(s string) {
		if !containsString(out, s) {
			out = append(out, s)
		}
	}
	for _, s := range a {
		if hasScopes(b, []string{s}) {
			add(s)
		}
	}
	for _, s := range b {
		if hasScopes(a, []string{s}) {
			add(s)
		}
	}
	return out
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func writeAuthError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error": {"code": %q, "message": %q}}`, code, msg)
}
