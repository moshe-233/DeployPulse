package deploy

import (
	"errors"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"testing"
)

func TestTransitionGuardUsesOnlyTenLifecycleEdges(t *testing.T) {
	g := newTransitionGuard()
	for _, tc := range []struct {
		from, to domain.State
		ok       bool
	}{{domain.Pending, domain.Building, true}, {domain.Building, domain.Prechecking, true}, {domain.Prechecking, domain.Switching, true}, {domain.Switching, domain.Observing, true}, {domain.Observing, domain.Succeeded, true}, {domain.Observing, domain.Failed, true}, {domain.Succeeded, domain.Failed, false}, {domain.Pending, domain.Observing, false}} {
		err := g.Check("d1", tc.from, tc.to)
		if tc.ok && err != nil {
			t.Fatalf("%s->%s: %v", tc.from, tc.to, err)
		}
		if !tc.ok && !errors.Is(err, domain.ErrInvalidTransition) {
			t.Fatalf("%s->%s err=%v", tc.from, tc.to, err)
		}
	}
}
