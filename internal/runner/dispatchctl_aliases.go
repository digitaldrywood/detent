package runner

import (
	"github.com/digitaldrywood/detent/internal/runner/dispatchctl"
)

type (
	DispatchPacer                 = dispatchctl.DispatchPacer
	StartupDispatchPacerConfig    = dispatchctl.StartupDispatchPacerConfig
	StartupDispatchPacer          = dispatchctl.StartupDispatchPacer
	Route                         = dispatchctl.Route
	RouteSelection                = dispatchctl.RouteSelection
	Router                        = dispatchctl.Router
	admissionWorkspaceLeakTracker = dispatchctl.AdmissionWorkspaceLeakTracker
	startupObservation            = dispatchctl.StartupObservation
	startupCensus                 = dispatchctl.StartupCensus
)

const (
	RoleCode          = dispatchctl.RoleCode
	RolePlan          = dispatchctl.RolePlan
	RoleRework        = dispatchctl.RoleRework
	RoleMerge         = dispatchctl.RoleMerge
	RoleRoutine       = dispatchctl.RoleRoutine
	RoleReview        = dispatchctl.RoleReview
	RoleValidator     = dispatchctl.RoleValidator
	RoleSecurityAudit = dispatchctl.RoleSecurityAudit
)

var (
	ErrMissingAgentRoutes   = dispatchctl.ErrMissingAgentRoutes
	ErrNoMatchingRoute      = dispatchctl.ErrNoMatchingRoute
	NewStartupDispatchPacer = dispatchctl.NewStartupDispatchPacer
	NewRouter               = dispatchctl.NewRouter
	SpriteSocketPresent     = dispatchctl.SpriteSocketPresent
	HoldSpriteTask          = dispatchctl.HoldSpriteTask
	spriteSocketPresent     = dispatchctl.SpriteSocketPresent
	holdSpriteTask          = dispatchctl.HoldSpriteTask
	normalizeRole           = dispatchctl.NormalizeRole
	issueFieldValue         = dispatchctl.IssueFieldValue
	removePathWithRetry     = dispatchctl.RemovePathWithRetry
	waitForPathRemovalRetry = dispatchctl.WaitForPathRemovalRetry
)
