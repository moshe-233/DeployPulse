package deploy

import (
	"fmt"
	"github.com/moshe-233/DeployPulse/internal/domain"
)

type transitionGuard struct{}

func newTransitionGuard() TransitionGuard { return transitionGuard{} }
func (transitionGuard) Check(id string, from, to domain.State) error {
	ok := false
	switch from {
	case domain.Pending:
		ok = to == domain.Building || to == domain.Failed
	case domain.Building:
		ok = to == domain.Prechecking || to == domain.Failed
	case domain.Prechecking:
		ok = to == domain.Switching || to == domain.Failed
	case domain.Switching:
		ok = to == domain.Observing || to == domain.Failed
	case domain.Observing:
		ok = to == domain.Succeeded || to == domain.Failed
	}
	if !ok {
		return fmt.Errorf("deployment %q %s -> %s: %w", id, from, to, domain.ErrInvalidTransition)
	}
	return nil
}
