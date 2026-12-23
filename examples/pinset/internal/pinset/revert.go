package pinset

// Wave 2 owner: astra6.3

import (
	"example.com/pinset/internal/domain"
	"example.com/pinset/internal/policy"
)

// revertBatch takes back the manifest renames and then the pins, last one first. promoteBatch has
// already stored the Reverting state.
//
// STUB: it changes nothing and leaves the session in doubt.
//
//goscope:transition Reverting -> RolledBack, InDoubt, Quarantined
func revertBatch(s domain.Session, refs Refs, log Log, files Files) (domain.Session, error) {
	if s.State != domain.StateReverting {
		return s, ErrState
	}
	return policy.Land(s, domain.StateInDoubt, s.Cause), nil
}
