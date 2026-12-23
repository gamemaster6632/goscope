package pinset

// Wave 2 owner: astra6.3

import (
	"errors"

	"example.com/pinset/internal/domain"
)

// ErrNoRecovery is returned until recoverBatch is implemented.
var ErrNoRecovery = errors.New("recovery is not implemented yet")

// recoverBatch settles an interrupted session from the journal and what the ports observe. The
// stored state may lag behind the journal, and an intent may have had no effect.
//
// STUB: it changes nothing.
func recoverBatch(s domain.Session, refs Refs, log Log, files Files) (domain.Session, error) {
	switch s.State {
	case domain.StateApplying, domain.StateVerifying, domain.StateReverting, domain.StateInDoubt:
		return s, ErrNoRecovery
	case domain.StateIdle, domain.StatePlanned, domain.StateCommitted, domain.StateRolledBack, domain.StateQuarantined:
	}
	return s, ErrState
}
