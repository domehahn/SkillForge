package registry

import (
	"context"
	"fmt"

	"github.com/skillforge/skill-registry/internal/metadata"
)

// AuditSoDDenied is the audit action recorded whenever a promotion decision is refused for separation of duties
// (the publisher of a version tried to promote, tag, approve, activate or unyank it) or for a missing promoter role.
const AuditSoDDenied = "sod.denied"

// RefuseSelfPromotion enforces separation of duties: the identity that published a version (createdBy) can never take a
// promotion decision on it, whatever other roles it holds (administrators included). A refusal is audited (success=false)
// and returned as ErrSelfPromotion; nil means actor is a different principal.
func (r *Registry) RefuseSelfPromotion(ctx context.Context, decision, kind, namespace, name, version, createdBy, actor string) error {
	if actor == "" || actor != createdBy {
		return nil
	}
	_ = r.repo.LogAudit(ctx, &metadata.AuditLog{
		Action: AuditSoDDenied, Namespace: namespace, Name: name, Version: version, Actor: actor, Success: false,
		Message: fmt.Sprintf("%s %s refused: the publisher of a version cannot take promotion decisions on it", decision, kind),
	})
	return fmt.Errorf("%w: %s published this version", ErrSelfPromotion, actor)
}

// AuditPromotionRoleDenied records a promotion decision refused because the caller lacks the promoter role.
func (r *Registry) AuditPromotionRoleDenied(ctx context.Context, decision, namespace, path, actor string) {
	_ = r.repo.LogAudit(ctx, &metadata.AuditLog{
		Action: AuditSoDDenied, Namespace: namespace, Actor: actor, Success: false,
		Message: fmt.Sprintf("%s refused: promoter role required (%s)", decision, path),
	})
}
