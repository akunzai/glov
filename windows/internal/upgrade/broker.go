package upgrade

import "fmt"

// BrokerUpdate describes whether an upgrade needs an elevated
// `glov host install-broker`.
type BrokerUpdate string

const (
	// BrokerUpdateNone means the running glov-broker needs no update.
	BrokerUpdateNone BrokerUpdate = ""
	// BrokerUpdateOptional means a newer non-breaking broker revision exists,
	// while the running broker remains compatible with the upgraded glovd.
	BrokerUpdateOptional BrokerUpdate = "optional"
	// BrokerUpdateRequired means glov-broker is missing, unreachable, or
	// speaks a protocol older than the release requires.
	BrokerUpdateRequired BrokerUpdate = "required"
)

// BrokerInfo is the protocol and revision metadata reported by a running
// or packaged glov-broker.
type BrokerInfo struct {
	Protocol    int    `json:"protocol"`
	MinProtocol int    `json:"min_protocol,omitzero"`
	Revision    int    `json:"revision,omitzero"`
	Version     string `json:"version,omitempty"`
}

// BrokerStatus is the result of comparing the running glov-broker against a
// release's packaged glov-broker.
type BrokerStatus struct {
	Update BrokerUpdate
	Reason string
}

// CompareBroker decides whether upgrading to target requires or optionally
// benefits from running an elevated `glov host install-broker`.
//
// A nil running pointer means glov-broker is not running. A legacy broker
// (v0.3.0 / v0.4.0) that omits Revision (0) is treated as baseline revision 1,
// so upgrading to a release with Revision 1 and a compatible protocol needs no
// elevation.
func CompareBroker(running *BrokerInfo, target BrokerInfo) BrokerStatus {
	if running == nil {
		return BrokerStatus{Update: BrokerUpdateRequired, Reason: "glov-broker is not running"}
	}
	minProto := max(target.MinProtocol, 1)
	if running.Protocol < minProto {
		return BrokerStatus{
			Update: BrokerUpdateRequired,
			Reason: fmt.Sprintf("installed glov-broker speaks protocol %d, but this release requires protocol %d", running.Protocol, minProto),
		}
	}
	if running.Revision == 0 {
		if target.Revision > 1 {
			return BrokerStatus{
				Update: BrokerUpdateOptional,
				Reason: fmt.Sprintf("glov-broker revision %d is available; the running broker (protocol %d) still works", target.Revision, running.Protocol),
			}
		}
		return BrokerStatus{}
	}
	if running.Revision < target.Revision {
		return BrokerStatus{
			Update: BrokerUpdateOptional,
			Reason: fmt.Sprintf("glov-broker revision %d -> %d is available; the running broker (protocol %d) still works", running.Revision, target.Revision, running.Protocol),
		}
	}
	return BrokerStatus{}
}

// FormatBrokerNotice formats the human-readable broker follow-up line for
// glov host upgrade, returning "" when no broker update is needed.
func FormatBrokerNotice(c Check, glovExe string, noInstall bool) string {
	switch c.BrokerUpdate {
	case BrokerUpdateRequired:
		if noInstall {
			return fmt.Sprintf("and, because %s, from an elevated PowerShell:\n  & '%s' host install-broker\n", c.BrokerUpdateReason, glovExe)
		}
		return fmt.Sprintf("glov-broker update required (%s); run from an elevated PowerShell:\n  & '%s' host install-broker\n", c.BrokerUpdateReason, glovExe)
	case BrokerUpdateOptional:
		if noInstall {
			return fmt.Sprintf("optional: %s; when convenient, update it from an elevated PowerShell:\n  & '%s' host install-broker\n", c.BrokerUpdateReason, glovExe)
		}
		return fmt.Sprintf("optional glov-broker update (%s); when convenient, run from an elevated PowerShell:\n  & '%s' host install-broker\n", c.BrokerUpdateReason, glovExe)
	default:
		return ""
	}
}
