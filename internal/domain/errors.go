package domain

import "errors"

// Sentinels are stable categories; implementations wrap them with identifiers.
var (
	ErrInvalidTransition      = errors.New("invalid_transition")
	ErrConflict               = errors.New("conflict")
	ErrCircuitOpen            = errors.New("circuit_open")
	ErrNotFound               = errors.New("not_found")
	ErrInvalidInput           = errors.New("invalid_input")
	ErrNoRollbackTarget       = errors.New("no_rollback_target")
	ErrEvidenceUnavailable    = errors.New("evidence_unavailable")
	ErrReconciliationRequired = errors.New("reconciliation_required")
)
