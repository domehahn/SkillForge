package trust

import "fmt"

// Signature status values. "verified" is only ever produced by a successful
// server-side signature verification.
const (
	SigUnsigned = "unsigned"
	SigVerified = "verified"
	SigRejected = "rejected"
)

// Scan status values. "passed" is only ever produced by verified signed evidence.
const (
	ScanPending  = "pending"
	ScanPassed   = "passed"
	ScanFailed   = "failed"
	ScanRejected = "rejected"
)

var signatureTransitions = map[string]map[string]bool{
	SigUnsigned: {SigVerified: true},
	SigVerified: {SigRejected: true}, // signer key revoked
	SigRejected: {},                  // terminal
}

var scanTransitions = map[string]map[string]bool{
	ScanPending:  {ScanPassed: true, ScanFailed: true},
	ScanPassed:   {ScanPassed: true /* refresh with newer evidence */, ScanFailed: true, ScanRejected: true},
	ScanFailed:   {}, // terminal: a failed version is never re-labelled, publish a new version
	ScanRejected: {}, // terminal: signer of the evidence was revoked
}

var keyTransitions = map[string]map[string]bool{
	KeyStatusActive:  {KeyStatusRetired: true, KeyStatusRevoked: true},
	KeyStatusRetired: {KeyStatusRevoked: true},
	KeyStatusRevoked: {},
}

func check(table map[string]map[string]bool, what, from, to string) error {
	next, ok := table[from]
	if !ok {
		return fmt.Errorf("%s status %q is unknown", what, from)
	}
	if !next[to] {
		return fmt.Errorf("%s transition %q -> %q is not allowed", what, from, to)
	}
	return nil
}

// CheckSignatureTransition validates a signature_status change.
func CheckSignatureTransition(from, to string) error {
	return check(signatureTransitions, "signature", from, to)
}

// CheckScanTransition validates a scan_status change.
func CheckScanTransition(from, to string) error { return check(scanTransitions, "scan", from, to) }

// CheckKeyTransition validates a trusted-key status change.
func CheckKeyTransition(from, to string) error { return check(keyTransitions, "key", from, to) }

// ValidSignatureStatus reports whether s is a known signature state.
func ValidSignatureStatus(s string) bool { _, ok := signatureTransitions[s]; return ok }

// ValidScanStatus reports whether s is a known scan state.
func ValidScanStatus(s string) bool { _, ok := scanTransitions[s]; return ok }
