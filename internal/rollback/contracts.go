package rollback

import (
	"github.com/moshe-233/DeployPulse/internal/domain"
	"time"
)

type Input struct {
	Deployment          domain.Deployment
	Service             domain.Service
	Event               domain.Event
	Now                 time.Time
	Cooldown            time.Duration
	FailureThreshold    int64
	StableImageVerified bool // Result of real SDK I/O before the short transaction.
}
type Decision struct {
	Disposition                               domain.Disposition
	DedupKey                                  string
	CountFailure, OpenCircuit, CreateRollback bool
	Reason                                    string
}

// Policy is pure: no database, Docker, Nginx or clock access. The store rechecks
// state, baseline, cooldown and threshold in its atomic commit; policy output is
// not authority to overwrite a changed row. Manual/auto rollback never recurse.
type Policy interface{ Evaluate(Input) (Decision, error) }
