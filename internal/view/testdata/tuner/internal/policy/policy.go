package policy

import "example.com/tuner/internal/domain"

func Score(s domain.Snapshot) int {
	score := s.Score
	if s.NeedsPrimary {
		score -= 10
	}
	if s.NeedsSecondary {
		score -= 15
	}
	if score < 0 {
		return 0
	}
	return score
}

func BuildPlan(s domain.Snapshot) domain.Plan {
	return domain.Plan{
		ScoreBefore:    Score(s),
		NeedsPrimary:   s.NeedsPrimary,
		NeedsSecondary: s.NeedsSecondary,
		Primary:        domain.PrimaryPatch{Level: 1},
		Secondary:      domain.SecondaryPatch{Level: 2},
	}
}

func MarkAudited(s domain.Session, snap domain.Snapshot, plan domain.Plan) domain.Session {
	next := s
	next.State = domain.StateAudited
	next.Snapshot = snap
	next.Plan = plan
	return next
}

func MarkOptimized(s domain.Session, backupID string, verified domain.Snapshot) domain.Session {
	next := s
	next.State = domain.StateOptimized
	next.BackupID = backupID
	next.Snapshot = verified
	return next
}

func MarkRolledBack(s domain.Session, restored domain.Snapshot) domain.Session {
	next := s
	next.State = domain.StateRolledBack
	next.Snapshot = restored
	return next
}

func FormatConfig(level int) string {
	if level > 0 {
		return "mode=tuned\n"
	}
	return "mode=default\n"
}

func NewExportResult(path string, byteCount int) domain.ExportResult {
	return domain.ExportResult{Path: path, ByteCount: byteCount}
}
