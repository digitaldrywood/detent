package runnerstore

import (
	"context"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/activehours"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

type ObservedState struct {
	ConnectionStatus       string
	RoutingState           string
	OccupiedSlots          int
	ConfiguredSlots        int
	VerifiedRunningRelease string
}

func DiffObservedState(before, after ObservedState) []string {
	var changed []string
	if before.ConnectionStatus != after.ConnectionStatus {
		changed = append(changed, "connection_status")
	}
	if before.RoutingState != after.RoutingState {
		changed = append(changed, "routing_state")
	}
	if before.OccupiedSlots != after.OccupiedSlots {
		changed = append(changed, "occupied_slots")
	}
	if before.ConfiguredSlots != after.ConfiguredSlots {
		changed = append(changed, "configured_slots")
	}
	if before.VerifiedRunningRelease != after.VerifiedRunningRelease {
		changed = append(changed, "verified_running_release")
	}
	return changed
}

type ChangeSequence struct {
	Sequence    int64
	ReplayFloor int64
}

type ChangeDelta struct {
	Sequence      int64
	RunnerID      string
	State         ObservedState
	ChangedFields []string
	OccurredAt    time.Time
}

type RunnerDeliveryState struct {
	Head   ChangeSequence
	Access []viewstore.BoardDeliveryAccess
}

type WaitRunnerLease struct {
	LeaseID         string
	ProjectID       string
	CapacityProject string
	SessionID       string
	LandingCapacity int64
	ExpiresAt       time.Time
}

type WaitRunnerRecord struct {
	RunnerID            string
	MachineID           string
	State               string
	CapacityLimit       int64
	Availability        Availability
	LastHeartbeatAt     time.Time
	ExpiresAt           time.Time
	RemovedAt           *time.Time
	CredentialRevoked   bool
	CredentialCreatedAt time.Time
	CredentialExpiresAt *time.Time
	RunningVersion      string
	VerifiedRelease     bool
	Leases              []WaitRunnerLease
}

func (r WaitRunnerRecord) Observe(now time.Time) (ObservedState, time.Time) {
	var nextTransition time.Time
	trackNext := func(at time.Time) {
		if at.IsZero() || !at.After(now) {
			return
		}
		if nextTransition.IsZero() || at.Before(nextTransition) {
			nextTransition = at
		}
	}

	connectionStatus := "online"
	if r.CredentialRevoked || r.RemovedAt != nil {
		connectionStatus = "revoked"
	} else if !r.ExpiresAt.After(now) || now.Before(r.CredentialCreatedAt) || (r.CredentialExpiresAt != nil && !r.CredentialExpiresAt.After(now)) {
		connectionStatus = "expired"
	} else if now.Before(r.LastHeartbeatAt) || !now.Before(r.LastHeartbeatAt.Add(runnerauth.HeartbeatTimeout)) {
		connectionStatus = "offline"
	}

	if connectionStatus == "online" {
		trackNext(r.LastHeartbeatAt.Add(runnerauth.HeartbeatTimeout))
	}
	if connectionStatus == "online" || connectionStatus == "offline" {
		trackNext(r.ExpiresAt)
		if r.CredentialExpiresAt != nil {
			trackNext(*r.CredentialExpiresAt)
		}
	}

	routingState := r.State
	if routingState == "" {
		routingState = "active"
	}
	configuredSlots := int(r.CapacityLimit)
	if len(r.Availability.Windows) > 0 {
		avail := runnerauth.Availability{
			Timezone:     r.Availability.Timezone,
			Windows:      r.Availability.Windows,
			WindowSlots:  r.Availability.WindowSlots,
			HardDeadline: r.Availability.HardDeadline,
		}
		if status, err := avail.Evaluate(now); err == nil {
			if !status.Open {
				if routingState == "active" {
					routingState = "outside_hours"
				}
			} else {
				if capVal, capErr := avail.Capacity(now, configuredSlots); capErr == nil {
					configuredSlots = capVal
				}
			}
		}
		trackNext(r.NextAvailabilityTransition(now))
	}

	slots := make(map[string]struct{}, len(r.Leases))
	for _, lease := range r.Leases {
		if !lease.ExpiresAt.After(now) {
			continue
		}
		trackNext(lease.ExpiresAt)
		key := lease.LeaseID
		project := lease.CapacityProject
		if lease.LandingCapacity > 0 {
			project = lease.ProjectID
		}
		if group := landingCapacityKey(r.MachineID, project, lease.SessionID); group != "" {
			key = group
		}
		slots[key] = struct{}{}
	}

	verifiedRelease := ""
	if r.VerifiedRelease {
		verifiedRelease = r.RunningVersion
	}

	return ObservedState{
		ConnectionStatus:       connectionStatus,
		RoutingState:           routingState,
		OccupiedSlots:          len(slots),
		ConfiguredSlots:        configuredSlots,
		VerifiedRunningRelease: verifiedRelease,
	}, nextTransition
}

func (r WaitRunnerRecord) NextAvailabilityTransition(now time.Time) time.Time {
	if len(r.Availability.Windows) == 0 {
		return time.Time{}
	}
	if r.State != "" && r.State != "active" && len(r.Availability.WindowSlots) == 0 {
		return time.Time{}
	}
	var earliest time.Time
	track := func(at time.Time) {
		if at.IsZero() || !at.After(now) {
			return
		}
		if earliest.IsZero() || at.Before(earliest) {
			earliest = at
		}
	}
	avail := runnerauth.Availability{
		Timezone:     r.Availability.Timezone,
		Windows:      r.Availability.Windows,
		WindowSlots:  r.Availability.WindowSlots,
		HardDeadline: r.Availability.HardDeadline,
	}
	if status, err := avail.Evaluate(now); err == nil {
		if !status.Open {
			track(status.NextOpen)
		} else {
			track(status.NextClose)
		}
	}
	for _, window := range r.Availability.Windows {
		if _, ok := r.Availability.WindowSlots[window]; !ok {
			continue
		}
		if ws, err := activehours.Evaluate(activehours.Config{Timezone: r.Availability.Timezone, Windows: []string{window}}, now, time.Time{}); err == nil {
			if !ws.Open {
				track(ws.NextOpen)
			} else {
				track(ws.NextClose)
			}
		}
	}
	return earliest
}

func landingCapacityKey(machine, project, session string) string {
	parts := strings.Split(session, "/")
	if len(parts) != 3 || parts[0] != "landing" || parts[1] == "" || parts[2] == "" || project == "" {
		return ""
	}
	return machine + "/" + project + "/" + parts[1]
}

type RunnerChangeReader interface {
	RunnerChangeDeliveryState(ctx context.Context, subjects []viewstore.BoardDeliverySubject, now time.Time) (RunnerDeliveryState, error)
	RunnerChangeDeltas(ctx context.Context, after, head int64, runnerIDs []string, limit int) ([]ChangeDelta, error)
	RunnerWaitRecords(ctx context.Context, runnerIDs []string, now time.Time) ([]WaitRunnerRecord, error)
}
