package api

import "github.com/barad-io/barad/wire"

// Group is where a session files on a list: what needs you comes first.
type Group int

const (
	NeedsYou Group = iota // a reply you have not read, a failure
	Running
	Resting
)

// Standing is a session's state: one short phrase, and the group it files under.
type Standing struct {
	Word  string // error, sign-in, running, waking, unread, idle, saving, asleep or archived
	Group Group
}

// StandingOf derives a session's standing. read is the newest finished turn
// you have seen; held is whether a message of yours waits for it.
func StandingOf(s wire.Session, read string, held bool) Standing {
	held = held || s.PendingTurn
	saving := s.MachineStatus == wire.MachineStatusDehydrating
	asleep := s.MachineStatus == wire.MachineStatusDehydrated || saving
	archived := !s.ArchivedAt.IsZero() || s.MachineStatus == wire.MachineStatusArchived || s.MachineStatus == wire.MachineStatusArchiving
	switch {
	case archived:
		return Standing{"archived", Resting}
	case s.MachineStatus == wire.MachineStatusBroken:
		return Standing{"error", NeedsYou}
	case s.CurrentTurnID != "" || s.HasBackgroundTasks():
		return Standing{"running", Running}
	case s.AuthRequired():
		return Standing{"sign-in", NeedsYou}
	case s.MachineStatus == wire.MachineStatusHydrating:
		return Standing{"waking", Running}
	case s.MachineStatus == wire.MachineStatusDehydrated && s.PendingTurn:
		return Standing{"asleep", Resting}
	case held && asleep:
		return Standing{"waking", Running}
	case held:
		return Standing{"running", Running}
	case s.LatestTerminalTurnID != "" && s.LatestTerminalTurnStatus == wire.TurnStatusFailed:
		return Standing{"error", NeedsYou}
	case Unread(s, read):
		return Standing{"unread", NeedsYou}
	case saving:
		return Standing{"saving", Resting}
	case asleep:
		return Standing{"asleep", Resting}
	}
	return Standing{"idle", Resting}
}

// Unread reports whether a session finished a turn you have not seen.
func Unread(s wire.Session, read string) bool {
	return s.LatestTerminalTurnID != "" && s.LatestTerminalTurnID != read
}
