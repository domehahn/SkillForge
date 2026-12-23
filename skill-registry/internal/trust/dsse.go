// Package trust implements the registry's server-side verification of signed
// provenance and security evidence. Nothing in this package trusts a status
// claimed by a client: a version only becomes "verified" or "passed" when an
// Ed25519 DSSE envelope verifies against a key that was registered by an
// administrator for the version's namespace, and the signed statement binds the
// digest the server computed itself.
package trust

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

const (
	// PayloadTypeInToto is the DSSE payload type of provenance statements as produced by skil.
	PayloadTypeInToto = "application/vnd.in-toto+json"
	// PayloadTypeEvidenceV1 is the DSSE payload type of skil security evidence v1.
	PayloadTypeEvidenceV1 = "application/vnd.skil.security-evidence.v1+json"

	UsageProvenance = "provenance"
	UsageEvidence   = "evidence"
	// UsageEvaluation keys are skeval evaluation verifiers: they sign Verified Evaluations (PayloadTypeVerifiedEvaluationV1) and nothing else.
	UsageEvaluation = "evaluation"

	KeyStatusActive  = "active"
	KeyStatusRetired = "retired"
	KeyStatusRevoked = "revoked"

	// MaxEnvelopeBytes bounds the size of an accepted envelope.
	MaxEnvelopeBytes = 256 * 1024
)

// Signature is one DSSE signature (skil serialises the key id as "keyid").
type Signature struct {
	KeyID string `json:"keyid"`
	Sig   string `json:"sig"`
}

// Envelope is a DSSE envelope.
type Envelope struct {
	PayloadType string      `json:"payloadType"`
	Payload     string      `json:"payload"`
	Signatures  []Signature `json:"signatures"`

	// Raw holds the exact bytes the envelope was parsed from. It is what the evidence
	// store keeps and serves back byte for byte; it is never serialised.
	Raw []byte `json:"-"`
}

// Key is a registered public key as seen by the verifier.
type Key struct {
	KeyID     string
	PublicKey ed25519.PublicKey
	Usage     string
	Status    string
	NotAfter  *time.Time
	// OverlapUntil lets a key that was retired by rotation keep verifying new
	// submissions until this instant (rollover window).
	OverlapUntil *time.Time
}

// KeyID returns the canonical identifier of an Ed25519 public key, identical to skil's.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ParsePublicKey decodes a base64 raw Ed25519 public key.
func ParsePublicKey(b64 string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, errors.New("public key is not valid base64")
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("public key must be %d bytes (raw Ed25519)", ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(raw), nil
}

// PAE is the DSSE v1 pre-authentication encoding.
func PAE(payloadType string, payload []byte) []byte {
	return []byte(fmt.Sprintf("DSSEv1 %d %s %d %s", len(payloadType), payloadType, len(payload), payload))
}

// usable reports whether the key may be used to verify a *new* submission at the given time.
func (k Key) usable(usage string, now time.Time) error {
	if k.Usage != usage {
		return fmt.Errorf("key %s is registered for %q, not %q", k.KeyID, k.Usage, usage)
	}
	switch {
	case k.Status == KeyStatusActive:
	case k.Status == KeyStatusRetired && k.OverlapUntil != nil && now.Before(*k.OverlapUntil):
		// rotation overlap window: the retired key is still accepted for new submissions
	default:
		return fmt.Errorf("key %s is %s", k.KeyID, k.Status)
	}
	if k.NotAfter != nil && !now.Before(*k.NotAfter) {
		return fmt.Errorf("key %s expired at %s", k.KeyID, k.NotAfter.UTC().Format(time.RFC3339))
	}
	return nil
}

// verifyEnvelope checks the envelope against the registered keys and returns the
// decoded payload together with the id of the key that produced a valid
// signature. Unknown, inactive, expired or wrong-usage keys never verify.
func verifyEnvelope(env *Envelope, wantType, usage string, keys []Key, now time.Time) ([]byte, string, error) {
	if env == nil {
		return nil, "", errors.New("envelope is required")
	}
	if env.PayloadType != wantType {
		return nil, "", fmt.Errorf("unsupported payload type %q (want %q)", env.PayloadType, wantType)
	}
	if len(env.Signatures) == 0 {
		return nil, "", errors.New("envelope carries no signatures")
	}
	payload, err := base64.StdEncoding.DecodeString(env.Payload)
	if err != nil {
		return nil, "", errors.New("envelope payload is not valid base64")
	}
	if len(payload) == 0 || len(payload) > MaxEnvelopeBytes {
		return nil, "", errors.New("envelope payload size is invalid")
	}
	pae := PAE(env.PayloadType, payload)
	lastErr := errors.New("no signature from a registered key")
	for _, sig := range env.Signatures {
		var key *Key
		for i := range keys {
			if keys[i].KeyID == sig.KeyID {
				key = &keys[i]
				break
			}
		}
		if key == nil {
			lastErr = fmt.Errorf("signing key %q is not registered for this namespace", sig.KeyID)
			continue
		}
		if err := key.usable(usage, now); err != nil {
			lastErr = err
			continue
		}
		if len(key.PublicKey) != ed25519.PublicKeySize || KeyID(key.PublicKey) != key.KeyID {
			lastErr = fmt.Errorf("registered key %s is corrupt", key.KeyID)
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(sig.Sig)
		if err != nil || len(raw) != ed25519.SignatureSize {
			lastErr = errors.New("signature value is not valid base64 Ed25519 data")
			continue
		}
		if !ed25519.Verify(key.PublicKey, pae, raw) {
			lastErr = fmt.Errorf("cryptographic signature verification failed for key %s", key.KeyID)
			continue
		}
		return payload, key.KeyID, nil
	}
	return nil, "", lastErr
}
