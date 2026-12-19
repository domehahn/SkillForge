package trust

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ProvenanceResult is what the server derived from a successfully verified provenance envelope.
type ProvenanceResult struct {
	KeyID            string
	SourceRepository string
	SourceCommit     string
	Builder          string
	BuiltAt          time.Time
	PredicateType    string
}

type inTotoStatement struct {
	Type    string `json:"_type"`
	Subject []struct {
		Name   string            `json:"name"`
		Digest map[string]string `json:"digest"`
	} `json:"subject"`
	PredicateType string `json:"predicateType"`
	Predicate     struct {
		BuildDefinition struct {
			ExternalParameters map[string]string `json:"externalParameters"`
		} `json:"buildDefinition"`
		RunDetails struct {
			Builder struct {
				ID string `json:"id"`
			} `json:"builder"`
			Metadata struct {
				FinishedOn time.Time `json:"finishedOn"`
			} `json:"metadata"`
		} `json:"runDetails"`
	} `json:"predicate"`
}

// VerifyProvenance verifies a DSSE in-toto provenance envelope for the artifact
// whose server-computed sha256 (lowercase hex, no prefix) is subjectDigest.
// The statement must name that exact digest as one of its subjects.
func VerifyProvenance(env *Envelope, keys []Key, subjectDigest string, now time.Time) (*ProvenanceResult, error) {
	if len(subjectDigest) != 64 {
		return nil, errors.New("subject digest must be a 64 character sha256 hex string")
	}
	payload, keyID, err := verifyEnvelope(env, PayloadTypeInToto, UsageProvenance, keys, now)
	if err != nil {
		return nil, err
	}
	var st inTotoStatement
	if err := json.Unmarshal(payload, &st); err != nil {
		return nil, fmt.Errorf("provenance statement is not valid JSON: %w", err)
	}
	if st.Type != "https://in-toto.io/Statement/v1" {
		return nil, fmt.Errorf("unsupported in-toto statement type %q", st.Type)
	}
	if st.PredicateType == "" {
		return nil, errors.New("provenance statement has no predicateType")
	}
	matched := false
	for _, s := range st.Subject {
		if d, ok := s.Digest["sha256"]; ok && strings.EqualFold(strings.TrimPrefix(d, "sha256:"), subjectDigest) {
			matched = true
			break
		}
	}
	if !matched {
		return nil, errors.New("provenance subject digest does not match the uploaded artifact")
	}
	return &ProvenanceResult{
		KeyID:            keyID,
		SourceRepository: st.Predicate.BuildDefinition.ExternalParameters["source_repository"],
		SourceCommit:     st.Predicate.BuildDefinition.ExternalParameters["source_commit"],
		Builder:          st.Predicate.RunDetails.Builder.ID,
		BuiltAt:          st.Predicate.RunDetails.Metadata.FinishedOn,
		PredicateType:    st.PredicateType,
	}, nil
}
