package tenantcall

import (
	"encoding/json"
	"net/http"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tenantauth"
)

type PendingError struct {
	Status  int
	Refusal apikey.Refusal
}

func (e *PendingError) Error() string { return e.Refusal.Error() }

func (e *PendingError) Unwrap() error { return &e.Refusal }

type KeyCallPayload struct {
	Name         string          `json:"name"`
	Arguments    json.RawMessage `json:"arguments"`
	ConnectionID string          `json:"connection_id"`
	ClientName   string          `json:"client_name,omitempty"`
}

func DecodeKeyCallResponse(status int, raw []byte) ([]byte, error) {
	if status >= http.StatusInternalServerError {
		var refusal apikey.Refusal
		if json.Unmarshal(raw, &refusal) == nil && (refusal.Code == "pending" || refusal.Code == "not_ready") {
			return nil, &PendingError{Status: status, Refusal: apikey.Refusal{Code: refusal.Code, Message: "The requested tenant data is not ready; retry this call"}}
		}
		return nil, tenantauth.ErrUnavailable
	}
	if status == http.StatusUnprocessableEntity {
		var request operatortool.RequestError
		if json.Unmarshal(raw, &request) == nil && request.Code != "" && request.Message != "" {
			return nil, &request
		}
	}
	if status != http.StatusOK {
		var refusal apikey.Refusal
		if json.Unmarshal(raw, &refusal) == nil && refusal.Code != "" {
			return nil, &refusal
		}
		return nil, &apikey.Refusal{Code: "tenant_unavailable", Message: "The target organization could not execute this call"}
	}
	return raw, nil
}

func BuildKeyCallPayload(call operatortool.Call, args map[string]json.RawMessage, keyID, keyName string, connection operatortool.Connection) (KeyCallPayload, []byte, error) {
	definition, found := operatortool.Lookup(call.Name)
	if !found {
		return KeyCallPayload{}, nil, operatortool.ErrUnknownTool
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(definition.InputSchema, &schema); err != nil {
		return KeyCallPayload{}, nil, err
	}
	if _, needsOrg := schema.Properties["organization_id"]; !needsOrg {
		delete(args, "organization_id")
	}
	arguments, err := json.Marshal(args)
	if err != nil {
		return KeyCallPayload{}, nil, err
	}
	clientName := ""
	if operatortool.IsThreadTool(call.Name) {
		clientName = connection.Client
		if clientName == "" {
			clientName = keyName
		}
	}
	return KeyCallPayload{
		Name:         call.Name,
		Arguments:    arguments,
		ConnectionID: keyID + ":" + connection.ID,
		ClientName:   clientName,
	}, arguments, nil
}

func ValidateWaitAccessClaims(delivered, refreshed cloudassert.Claims, args map[string]json.RawMessage) error {
	if refreshed.Key == nil || !apikey.HasScope([]string{string(refreshed.Key.Permission)}, apikey.ScopeRead) {
		return &apikey.Refusal{Code: "key_permission_denied", Message: "The key permission does not allow this call"}
	}
	if rawRunners, hasRunners := args["runner_ids"]; hasRunners && len(rawRunners) > 0 && string(rawRunners) != "null" {
		if !apikey.HasScope([]string{string(refreshed.Key.Permission)}, apikey.ScopeAdmin) {
			return &apikey.Refusal{Code: "key_permission_denied", Message: "The key permission does not allow this call"}
		}
		if refreshed.Key.Access != "all" || len(refreshed.Key.BlockedProjects) > 0 {
			return &apikey.Refusal{Code: "key_project_denied", Message: "The runner fleet is outside this key's access context"}
		}
		if refreshed.Role != "owner" && refreshed.Role != "admin" && refreshed.Role != "member" {
			return &apikey.Refusal{Code: "role_denied", Message: "The current organization role does not allow this call"}
		}
	}
	var projectID string
	if rawProject, ok := args["project_id"]; ok {
		if err := json.Unmarshal(rawProject, &projectID); err != nil {
			return operatortool.ErrInvalidArguments
		}
	}
	if projectID != "" && !refreshed.Key.Allows(projectID) {
		return &apikey.Refusal{Code: "key_project_denied", Message: "The project is outside this key's access context"}
	}
	if waitVisibilityNarrowed(delivered.Role, refreshed.Role) {
		return &apikey.Refusal{Code: "access_denied", Message: "The caller role visibility narrowed during the wait"}
	}
	return nil
}

func waitVisibilityNarrowed(deliveredRole, refreshedRole string) bool {
	if refreshedRole == "" {
		return deliveredRole != ""
	}
	if deliveredRole != "reporter" && refreshedRole == "reporter" {
		return true
	}
	return roleGrantsImplicitProjectAccess(deliveredRole) && !roleGrantsImplicitProjectAccess(refreshedRole)
}

func roleGrantsImplicitProjectAccess(role string) bool {
	return role == "owner" || role == "admin"
}
