package cloudentry

import (
	"container/list"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/cloudentry/attachmentsweep"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/operatortool"
)

var errAttachmentReadAudit = errors.New("attachment read audit unavailable")

func attachmentEvidenceRequest(c echo.Context) (*attachment.EvidenceRequest, bool, error) {
	encoded := c.Request().Header.Get("X-Detent-Evidence")
	if c.Param("attempt") == "" {
		if encoded != "" {
			return nil, false, attachment.ErrInvalid
		}
		return nil, false, nil
	}
	if len(encoded) > 4096 {
		return nil, false, attachment.ErrInvalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, false, err
	}
	var evidence attachment.EvidenceRequest
	if err := json.Unmarshal(raw, &evidence); err != nil {
		return nil, false, err
	}
	if evidence.AttemptID != c.Param("attempt") || evidence.IdempotencyKey == "" || evidence.IdempotencyKey != c.Request().Header.Get("Idempotency-Key") {
		return nil, false, attachment.ErrInvalid
	}
	return &evidence, true, nil
}

func (s *Service) registerAttachmentRoutes(e *echo.Echo) {
	e.GET("/organizations/:organization/api/v2/logo-image", s.readOrganizationLogoImage)
	for _, base := range []string{"/organizations/:organization/api/v2/attachments", "/api/v2/organizations/:organization/attachments"} {
		e.GET(base+"/:attachment", s.readAttachment)
	}
	for _, base := range []string{"/organizations/:organization/api/v2/projects/:project/attachments", "/api/v2/organizations/:organization/projects/:project/attachments"} {
		s.registerArchiveRoutes(e, base)
		e.POST(base, s.uploadAttachment)
		e.POST(strings.TrimSuffix(base, "/attachments")+"/attempts/:attempt/evidence", s.uploadAttachment)
		e.GET(base+"/:attachment", s.readAttachment)
		e.GET(base+"/:attachment/metadata", s.readAttachmentMetadata)
		e.DELETE(base+"/:attachment", s.deleteAttachment)
		e.POST(base+"/:attachment/reference", s.referenceAttachment)
	}
}

func attachmentError(c echo.Context, status int, code, message string) error {
	return c.JSON(status, map[string]string{"code": code, "message": message})
}

func attachmentNotFound(c echo.Context) error {
	return attachmentError(c, http.StatusNotFound, "not_found", "Resource was not found")
}

func (s *Service) attachmentCall(c echo.Context, organization Organization, method, suffix string, payload any) (int, []byte, error) {
	if c.Param("project") != "" && !safeID(c.Param("project")) {
		return http.StatusNotFound, nil, nil
	}
	path := "/api/v2/organizations/" + organization.ID + "/projects/" + c.Param("project") + "/attachment-metadata" + suffix
	if c.Param("project") == "" {
		if method != http.MethodGet {
			return http.StatusNotFound, nil, nil
		}
		path = "/api/v2/organizations/" + organization.ID + "/attachment-metadata" + suffix
		if suffix == "/current-logo" {
			path = "/api/v2/organizations/" + organization.ID + "/logo-metadata"
		}
	}
	if c.Param("attempt") != "" && method == http.MethodPost {
		if !safeID(c.Param("attempt")) {
			return http.StatusNotFound, nil, nil
		}
		path = "/api/v2/organizations/" + organization.ID + "/projects/" + c.Param("project") + "/attempts/" + c.Param("attempt") + "/evidence" + suffix
	}
	var body []byte
	var err error
	if payload != nil {
		body, err = json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
	}
	claims, err := s.claims(organization, cloudassert.KindMachine, method, path, body)
	if err != nil {
		return 0, nil, err
	}
	var bearer, csrf, keyHash string
	if header := c.Request().Header.Get(echo.HeaderAuthorization); header != "" {
		var ok bool
		bearer, ok = strings.CutPrefix(header, "Bearer ")
		if !ok || bearer == "" {
			return http.StatusNotFound, nil, nil
		}
		keyHash, err = keyBearer(c)
		if err != nil {
			return http.StatusUnauthorized, nil, nil
		}
	} else if connection, ok := c.Request().Context().Value(accessKeyContext{}).(accessKeyConnection); ok {
		keyHash = connection.hash
	} else {
		status, _, err := s.browserClaims(c, organization, &claims)
		if err != nil {
			return status, nil, nil
		}
		if method != http.MethodGet {
			csrf = c.Request().Header.Get("X-CSRF-Token")
			if csrf == "" || subtle.ConstantTimeCompare([]byte(csrf), []byte(claims.CSRF)) != 1 {
				return http.StatusForbidden, nil, nil
			}
		}
	}
	if keyHash != "" {
		key, keyErr := s.activeAccessKey(c.Request().Context(), keyHash)
		if keyErr != nil && entryAuthStatus(keyErr, http.StatusUnauthorized) == http.StatusServiceUnavailable {
			return 0, nil, keyErr
		}
		if keyErr != nil && !errors.Is(keyErr, sql.ErrNoRows) {
			var refusal *apikey.Refusal
			if errors.As(keyErr, &refusal) {
				raw, err := json.Marshal(refusal)
				return http.StatusForbidden, raw, err
			}
			return 0, nil, keyErr
		}
		if keyErr == nil {
			claims, err = s.keyClaims(c.Request().Context(), key, organization, method, path, body)
			if err != nil && entryAuthStatus(err, http.StatusForbidden) == http.StatusServiceUnavailable {
				return 0, nil, err
			}
			if err != nil {
				var refusal *apikey.Refusal
				if errors.As(err, &refusal) {
					raw, err := json.Marshal(refusal)
					return http.StatusForbidden, raw, err
				}
				return 0, nil, err
			}
			if err := s.recordKeyUse(c.Request().Context(), key.ID, organization.ID); err != nil {
				return 0, nil, err
			}
			bearer = ""
		}
	}
	return s.signedCallCSRF(c.Request().Context(), organization, claims, body, bearer, csrf)
}

func attachmentCallError(c echo.Context, status int, body []byte, err error, hide bool) error {
	if err != nil {
		return attachmentError(c, http.StatusBadGateway, "tenant_unavailable", "The organization is temporarily unavailable")
	}
	if hide || len(body) == 0 {
		return attachmentNotFound(c)
	}
	return c.JSONBlob(status, body)
}

func (s *Service) uploadAttachment(c echo.Context) error {
	evidence, _, err := attachmentEvidenceRequest(c)
	if err != nil {
		return attachmentError(c, http.StatusBadRequest, "invalid_attachment", "Invalid attempt evidence authority")
	}
	var resource *attachment.Upload
	if audit, ok := mutation.FromContext(c.Request().Context()); ok && audit.Source == "mcp" {
		defer func() {
			audit.RetryIdentity, audit.InputHash = "", ""
			if resource != nil {
				audit.ResourceID = resource.ID
			}
			outcome := "failed"
			if c.Response().Status == http.StatusCreated {
				outcome = "succeeded"
			}
			encoded, err := json.Marshal(struct {
				mutation.Metadata
				Outcome string `json:"outcome"`
			}{audit, outcome})
			if err == nil {
				s.config.Logger.InfoContext(c.Request().Context(), "operator mutation", "audit", string(encoded))
			}
		}()
	}
	if s.attachments == nil {
		return attachmentError(c, http.StatusServiceUnavailable, "attachments_not_configured", "Attachments not configured")
	}
	organization, err := s.readyOrganization(c.Request().Context(), c.Param("organization"))
	if err != nil {
		return attachmentNotFound(c)
	}
	status, raw, err := s.attachmentCall(c, organization, http.MethodPost, "/check", map[string]any{"size": 0, "evidence": evidence})
	if err != nil || status != http.StatusOK {
		return attachmentCallError(c, status, raw, err, false)
	}
	var authorized struct {
		Principal string `json:"principal_id"`
	}
	if err := json.Unmarshal(raw, &authorized); err != nil || authorized.Principal == "" {
		return attachmentError(c, http.StatusBadGateway, "tenant_unavailable", "Attachment authorization failed")
	}
	request := c.Request()
	request.Body = http.MaxBytesReader(c.Response(), request.Body, attachment.MaxBytes+(1<<20))
	var reader io.Reader = request.Body
	scratch := s.config.StateDir
	for _, variable := range []string{"TMPDIR", "TMP", "TEMP"} {
		if provided := os.Getenv(variable); provided != "" {
			scratch = provided
			break
		}
	}
	name, media := request.Header.Get("X-Attachment-Name"), request.Header.Get(echo.HeaderContentType)
	if strings.HasPrefix(media, "multipart/form-data") {
		parts, err := request.MultipartReader()
		if err != nil {
			return attachmentError(c, http.StatusBadRequest, "invalid_attachment", "A file is required")
		}
		part, err := parts.NextPart()
		if err != nil || part.FormName() != "file" {
			return attachmentError(c, http.StatusBadRequest, "invalid_attachment", "One file part is required")
		}
		reader, name, media = part, part.FileName(), part.Header.Get(echo.HeaderContentType)
		upload, err := attachment.Prepare(reader, name, media, scratch)
		if err != nil {
			return attachmentUploadError(c, err)
		}
		resource = upload
		defer s.closeAttachmentUpload(upload)
		if _, err := parts.NextPart(); !errors.Is(err, io.EOF) {
			return attachmentError(c, http.StatusBadRequest, "invalid_attachment", "An upload carries one file part")
		}
		return s.storeAttachment(c, organization, authorized.Principal, upload)
	}
	upload, err := attachment.Prepare(reader, name, media, scratch)
	if err != nil {
		return attachmentUploadError(c, err)
	}
	resource = upload
	defer s.closeAttachmentUpload(upload)
	return s.storeAttachment(c, organization, authorized.Principal, upload)
}

func attachmentUploadError(c echo.Context, err error) error {
	var capError *http.MaxBytesError
	if errors.Is(err, attachment.ErrTooLarge) || errors.As(err, &capError) {
		return attachmentError(c, http.StatusRequestEntityTooLarge, "payload_too_large", "A file must be at most 20 MiB")
	}
	if errors.Is(err, attachment.ErrInvalid) {
		return attachmentError(c, http.StatusBadRequest, "invalid_attachment", "The attachment type, content, name or dimensions are invalid")
	}
	return attachmentError(c, http.StatusServiceUnavailable, "attachment_unavailable", "Attachment could not be prepared")
}

func (s *Service) closeAttachmentUpload(upload *attachment.Upload) {
	if err := upload.Close(); err != nil {
		s.config.Logger.Warn("attachment scratch cleanup failed", "attachment", upload.ID)
	}
}

func (s *Service) storeAttachment(c echo.Context, organization Organization, principal string, upload *attachment.Upload) error {
	evidence, _, err := attachmentEvidenceRequest(c)
	if err != nil {
		return attachmentError(c, http.StatusBadRequest, "invalid_attachment", "Invalid attempt evidence authority")
	}
	unlock := s.attachmentLocks.lockNamespace(organization.ID, attachmentNamespaceAttachments, false)
	defer unlock()
	current, err := s.readyOrganizationFresh(c.Request().Context(), organization.ID)
	if err != nil || current.Generation != organization.Generation {
		return attachmentNotFound(c)
	}
	requestID := c.Request().Header.Get("Idempotency-Key")
	if requestID != "" {
		status, raw, err := s.attachmentCall(c, organization, http.MethodPost, "/check", map[string]any{"upload": attachment.UploadRequest{Metadata: upload.Metadata, RequestID: requestID, Evidence: evidence}})
		if err != nil || status != http.StatusOK {
			return attachmentCallError(c, status, raw, err, false)
		}
		if json.Unmarshal(raw, &upload.Metadata) != nil || upload.Validate() != nil {
			return attachmentError(c, http.StatusBadGateway, "tenant_unavailable", "Attachment receipt is invalid")
		}
		status, raw, err = s.attachmentCall(c, organization, http.MethodGet, "/"+upload.ID, nil)
		if err == nil && status == http.StatusOK {
			return attachmentUploadResponse(c, organization.ID, http.StatusCreated, raw)
		}
		if err != nil || status != http.StatusNotFound {
			return attachmentCallError(c, status, raw, err, false)
		}
	}
	status, raw, err := s.attachmentCall(c, organization, http.MethodPost, "/check", map[string]any{"size": upload.Size, "evidence": evidence})
	if err != nil || status != http.StatusOK {
		return attachmentCallError(c, status, raw, err, false)
	}
	key, err := attachment.Key(organization.ID, upload.ID)
	if err != nil {
		return attachmentNotFound(c)
	}
	ctx := c.Request().Context()
	if err := s.auth.audit(ctx, principal, organization.ID, "attachment_uploaded"); err != nil {
		return attachmentError(c, http.StatusServiceUnavailable, "audit_unavailable", "Attachment audit is unavailable")
	}
	if err := s.attachments.Put(ctx, key, upload.File, upload.Size, upload.ContentType, upload.SHA256); err != nil && (requestID == "" || !s.attachmentUploadStored(ctx, key, upload.Metadata)) {
		return attachmentError(c, http.StatusBadGateway, "attachment_storage_unavailable", "Attachment storage is unavailable")
	}
	status, raw, err = s.attachmentCall(c, organization, http.MethodPost, "", attachment.UploadRequest{Metadata: upload.Metadata, RequestID: requestID, Evidence: evidence})
	if err == nil && status == http.StatusCreated {
		return attachmentUploadResponse(c, organization.ID, status, raw)
	}
	if err != nil || status >= http.StatusInternalServerError {
		readStatus, recorded, readErr := s.attachmentCall(c, organization, http.MethodGet, "/"+upload.ID, nil)
		if readErr == nil && readStatus == http.StatusOK {
			return attachmentUploadResponse(c, organization.ID, http.StatusCreated, recorded)
		}
		if readErr != nil || readStatus != http.StatusNotFound {
			return attachmentCallError(c, status, raw, err, false)
		}
	}
	if requestID != "" {
		return attachmentCallError(c, status, raw, err, false)
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := s.auth.audit(cleanup, principal, organization.ID, "attachment_deleted"); err != nil {
		return attachmentError(c, http.StatusServiceUnavailable, "audit_unavailable", "Attachment audit is unavailable")
	}
	if err := s.attachments.Delete(cleanup, key); err != nil {
		return attachmentError(c, http.StatusBadGateway, "attachment_storage_unavailable", "Attachment cleanup failed")
	}
	return attachmentCallError(c, status, raw, err, false)
}

func (s *Service) attachmentUploadStored(ctx context.Context, key string, record attachment.Metadata) bool {
	body, err := s.attachments.Open(ctx, key)
	if err != nil {
		return false
	}
	defer s.closeAttachmentBody(body, record.ID)
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(body, record.Size+1))
	return err == nil && size == record.Size && hex.EncodeToString(hash.Sum(nil)) == record.SHA256
}

func (s *Service) attachmentMetadata(c echo.Context) (Organization, attachment.Metadata, int, []byte, error) {
	organization, err := s.readyOrganization(c.Request().Context(), c.Param("organization"))
	if err != nil {
		return Organization{}, attachment.Metadata{}, http.StatusNotFound, nil, nil
	}
	if _, err := attachment.Key(organization.ID, c.Param("attachment")); err != nil {
		return Organization{}, attachment.Metadata{}, http.StatusNotFound, nil, nil
	}
	status, raw, err := s.attachmentCall(c, organization, http.MethodGet, "/"+c.Param("attachment"), nil)
	if err != nil || status != http.StatusOK {
		return organization, attachment.Metadata{}, status, raw, err
	}
	var record attachment.Metadata
	if err := json.Unmarshal(raw, &record); err != nil || record.ID != c.Param("attachment") || record.ProjectID != c.Param("project") || record.DeletedAt != nil || record.Validate() != nil || record.AuthorizedPrincipal == "" {
		return organization, record, http.StatusNotFound, nil, nil
	}
	return organization, record, status, raw, nil
}

func (s *Service) readAttachmentMetadata(c echo.Context) error {
	if s.attachments == nil {
		return attachmentNotFound(c)
	}
	_, record, status, raw, err := s.attachmentMetadata(c)
	if err != nil || status != http.StatusOK {
		return attachmentCallError(c, status, raw, err, true)
	}
	if err := s.auth.audit(c.Request().Context(), record.AuthorizedPrincipal, c.Param("organization"), "attachment_read"); err != nil {
		return attachmentError(c, http.StatusServiceUnavailable, "audit_unavailable", "Attachment audit is unavailable")
	}
	record.AuthorizedPrincipal = ""
	c.Response().Header().Set("Cache-Control", "private, no-store")
	return c.JSON(http.StatusOK, record)
}

func (s *Service) readAttachment(c echo.Context) error {
	if c.QueryParams().Has("offset") || c.QueryParams().Has("length") {
		input := map[string]any{"project_id": c.Param("project"), "attachment_id": c.Param("attachment")}
		for _, field := range []string{"offset", "length"} {
			if values, present := c.QueryParams()[field]; present {
				if len(values) != 1 {
					return attachmentError(c, http.StatusBadRequest, "invalid_request", "Invalid attachment read bounds")
				}
				input[field] = json.Number(values[0])
			}
		}
		raw, err := json.Marshal(input)
		if err != nil {
			return attachmentError(c, http.StatusBadRequest, "invalid_request", "Invalid attachment read bounds")
		}
		bounds, err := operatortool.DecodeAttachmentOperation(operatortool.ReadAttachment, raw)
		if err != nil {
			return attachmentError(c, http.StatusBadRequest, "invalid_request", "Invalid attachment read bounds")
		}
		return s.readAttachmentContent(c, bounds)
	}
	if s.attachments == nil {
		return attachmentNotFound(c)
	}
	organization, record, status, raw, err := s.attachmentMetadata(c)
	if err != nil || status != http.StatusOK {
		return attachmentCallError(c, status, raw, err, true)
	}
	return s.streamAttachment(c, organization, record)
}

func (s *Service) readOrganizationLogoImage(c echo.Context) error {
	if s.attachments == nil {
		return attachmentNotFound(c)
	}
	organization, err := s.readyOrganization(c.Request().Context(), c.Param("organization"))
	if err != nil {
		return attachmentNotFound(c)
	}
	status, raw, err := s.attachmentCall(c, organization, http.MethodGet, "/current-logo", nil)
	if err != nil || status != http.StatusOK {
		return attachmentCallError(c, status, raw, err, true)
	}
	var record attachment.Metadata
	if json.Unmarshal(raw, &record) != nil || record.ProjectID != "" || record.DeletedAt != nil || record.Validate() != nil || record.AuthorizedPrincipal == "" {
		return attachmentNotFound(c)
	}
	return s.streamAttachment(c, organization, record)
}

func (s *Service) streamAttachment(c echo.Context, organization Organization, record attachment.Metadata) error {
	body, err := s.openAttachment(c.Request().Context(), organization, record)
	if errors.Is(err, errAttachmentReadAudit) {
		return attachmentError(c, http.StatusServiceUnavailable, "audit_unavailable", "Attachment audit is unavailable")
	}
	if err != nil {
		return attachmentNotFound(c)
	}
	defer s.closeAttachmentBody(body, record.ID)
	header := c.Response().Header()
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	header.Set("Cache-Control", "private, max-age=300")
	if c.Path() == "/organizations/:organization/api/v2/logo-image" {
		header.Set("Cache-Control", "private, no-store")
	}
	header.Set("Cross-Origin-Resource-Policy", "same-origin")
	disposition := "attachment"
	if strings.HasPrefix(record.ContentType, "image/") {
		disposition = "inline"
	}
	header.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": record.Name}))
	return c.Stream(http.StatusOK, record.ContentType, io.LimitReader(body, record.Size))
}

func (s *Service) openAttachment(ctx context.Context, organization Organization, record attachment.Metadata) (io.ReadCloser, error) {
	key, err := attachment.Key(organization.ID, record.ID)
	if err != nil {
		return nil, err
	}
	if err := s.auth.audit(ctx, record.AuthorizedPrincipal, organization.ID, "attachment_read"); err != nil {
		return nil, errors.Join(errAttachmentReadAudit, err)
	}
	return s.attachments.Open(ctx, key)
}

func (s *Service) closeAttachmentBody(body io.ReadCloser, id string) {
	if err := body.Close(); err != nil {
		s.config.Logger.Warn("attachment read close failed", "attachment", id)
	}
}

func (s *Service) deleteAttachment(c echo.Context) error {
	unlock := s.attachmentLocks.lockNamespace(c.Param("organization"), attachmentNamespaceAttachments, false)
	defer unlock()
	if s.attachments == nil {
		return attachmentNotFound(c)
	}
	organization, record, status, raw, err := s.attachmentMetadata(c)
	if err != nil || status != http.StatusOK {
		return attachmentCallError(c, status, raw, err, true)
	}
	status, raw, err = s.attachmentCall(c, organization, http.MethodDelete, "/"+record.ID, nil)
	if err != nil || status != http.StatusNoContent {
		return attachmentCallError(c, status, raw, err, false)
	}
	if err := s.removeAttachment(c.Request().Context(), organization, attachment.AttachmentDeletionReceipt{ID: record.ID}, record.AuthorizedPrincipal); err != nil {
		return attachmentError(c, http.StatusBadGateway, "attachment_storage_unavailable", "Attachment deletion is pending")
	}
	return c.NoContent(http.StatusNoContent)
}

func (s *Service) referenceAttachment(c echo.Context) error {
	organization, _, status, raw, err := s.attachmentMetadata(c)
	if err != nil || status != http.StatusOK {
		return attachmentCallError(c, status, raw, err, true)
	}
	var input struct {
		WorkItemID string `json:"work_item_id"`
		CommentID  string `json:"comment_id"`
	}
	c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, 4096)
	if err := c.Bind(&input); err != nil {
		return attachmentError(c, http.StatusBadRequest, "invalid_request", "A work item reference is required")
	}
	status, raw, err = s.attachmentCall(c, organization, http.MethodPost, "/"+c.Param("attachment")+"/reference", input)
	if err != nil || status != http.StatusNoContent {
		return attachmentCallError(c, status, raw, err, false)
	}
	return c.NoContent(status)
}

func (s *Service) removeAttachment(ctx context.Context, organization Organization, record attachment.AttachmentDeletionReceipt, principal string) error {
	storage := s.attachments
	key, err := attachment.Key(organization.ID, record.ID)
	if err != nil {
		return err
	}
	if target := record.Archive; target != nil {
		if !target.Valid(organization.ID) {
			return attachment.ErrInvalid
		}
		key = target.Key
		storage, err = s.archiveStorageForBinding(ctx, organization.ID, target.BindingID, target.CustomerOwned)
		if err != nil {
			return err
		}
	}
	if storage == nil {
		return errors.New("attachment deletion storage unavailable")
	}
	if err := s.auth.audit(ctx, principal, organization.ID, "attachment_deleted"); err != nil {
		return err
	}
	if err := storage.Delete(ctx, key); err != nil {
		return err
	}
	status, err := s.serviceRequest(ctx, organization, "/internal/v1/attachments/deleted", record, nil)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent {
		return errors.New("attachment deletion metadata was refused")
	}
	return nil
}

const supersededDiffFleetBudget = 500
const supersededDiffOrgLimit = 50
const supersededDiffMaxOrgsPerTick = 50

const (
	attachmentSweepDefaultMaxOrgs   = 16
	attachmentSweepDefaultWorkLimit = 100
)

func (s *Service) attachmentSweepBudgets() (maxOrgs, workBudget int) {
	maxOrgs = s.config.attachmentSweepMaxOrgs
	if maxOrgs <= 0 {
		maxOrgs = attachmentSweepDefaultMaxOrgs
	}
	workBudget = s.config.attachmentSweepWorkBudget
	if workBudget <= 0 {
		workBudget = attachmentSweepDefaultWorkLimit
	}
	return maxOrgs, workBudget
}

const attachmentSweepContinuationLimit = 64

type attachmentSweepState struct {
	organizationID string
	resumeExpired  bool
	namespaceIndex int
	afterKey       string
}

type attachmentSweepContinuations struct {
	order   list.List
	entries map[string]*list.Element
}

func (c *attachmentSweepContinuations) take(organizationID string) attachmentSweepState {
	if c.entries == nil {
		return attachmentSweepState{}
	}
	elem, ok := c.entries[organizationID]
	if !ok {
		return attachmentSweepState{}
	}
	c.order.Remove(elem)
	delete(c.entries, organizationID)
	state, ok := elem.Value.(attachmentSweepState)
	if !ok {
		return attachmentSweepState{}
	}
	return state
}

func (c *attachmentSweepContinuations) popFront() (attachmentSweepState, bool) {
	front := c.order.Front()
	if front == nil {
		return attachmentSweepState{}, false
	}
	c.order.Remove(front)
	state, ok := front.Value.(attachmentSweepState)
	if !ok {
		return attachmentSweepState{}, false
	}
	delete(c.entries, state.organizationID)
	return state, true
}

func (c *attachmentSweepContinuations) pushFront(state attachmentSweepState) {
	if state.organizationID == "" {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]*list.Element)
	}
	if elem, ok := c.entries[state.organizationID]; ok {
		elem.Value = state
		c.order.MoveToFront(elem)
		return
	}
	c.entries[state.organizationID] = c.order.PushFront(state)
}

func (c *attachmentSweepContinuations) pushBack(state attachmentSweepState) {
	if state.organizationID == "" {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]*list.Element)
	}
	if elem, ok := c.entries[state.organizationID]; ok {
		elem.Value = state
		c.order.MoveToBack(elem)
		return
	}
	c.entries[state.organizationID] = c.order.PushBack(state)
}

func (c *attachmentSweepContinuations) peek(organizationID string) (attachmentSweepState, bool) {
	if c.entries == nil {
		return attachmentSweepState{}, false
	}
	elem, ok := c.entries[organizationID]
	if !ok {
		return attachmentSweepState{}, false
	}
	state, ok := elem.Value.(attachmentSweepState)
	return state, ok
}

func (c *attachmentSweepContinuations) clear() {
	c.order.Init()
	clear(c.entries)
}

func (c *attachmentSweepContinuations) len() int {
	return len(c.entries)
}

var attachmentOrphanNamespaces = []struct{ prefix, endpoint string }{
	{"attachments/", "/internal/v1/attachments/exists"},
	{"attempt-diffs/", "/internal/v1/diff-bodies/exists"},
	{"blobs/sha256/", "/internal/v1/attachments/exists"},
}

func (s *Service) sweepAttachments(ctx context.Context) {
	if s.attachments == nil && s.config.ArchiveCredentials == nil {
		return
	}
	if s.attachmentSweepCursor == "" && !s.attachmentSweepRoundReachedEnd && s.attachmentSweepContinuations.len() == 0 && s.config.Now().Before(s.attachmentSweepAt) {
		return
	}
	maxOrgs, workBudget := s.attachmentSweepBudgets()
	s.pruneSupersededDiffs(ctx, maxOrgs)
	remaining := workBudget
	orgsVisited := 0
	for remaining > 0 && orgsVisited < maxOrgs && s.attachmentSweepContinuations.len() > 0 && (s.attachmentSweepRoundReachedEnd || s.attachmentSweepContinuations.len() >= attachmentSweepContinuationLimit) {
		if ctx.Err() != nil {
			return
		}
		state, ok := s.attachmentSweepContinuations.popFront()
		if !ok {
			break
		}
		organization, err := s.readyOrganization(ctx, state.organizationID)
		if err != nil {
			if ctx.Err() != nil || !errors.Is(err, ErrOrganizationNotFound) {
				s.attachmentSweepContinuations.pushFront(state)
				if ctx.Err() == nil {
					s.config.Logger.Warn("attachment retention registry unavailable")
				}
				return
			}
			orgsVisited++
			remaining--
			continue
		}
		orgsVisited++
		used, nextState, done, err := s.sweepOrganizationAttachmentsBudgeted(ctx, organization, remaining, state)
		remaining -= max(1, used)
		if err != nil {
			if ctx.Err() != nil {
				s.attachmentSweepContinuations.pushFront(state)
				return
			}
			s.config.Logger.Warn("attachment retention failed", "organization", organization.ID)
			continue
		}
		if !done {
			s.attachmentSweepContinuations.pushBack(nextState)
			break
		}
	}
	if !s.attachmentSweepRoundReachedEnd && ctx.Err() == nil && remaining > 0 && orgsVisited < maxOrgs && s.attachmentSweepContinuations.len() < attachmentSweepContinuationLimit {
		pageLimit := maxOrgs - orgsVisited
		page, err := s.readyOrganizationsPage(ctx, s.attachmentSweepCursor, pageLimit+1)
		if err != nil {
			s.config.Logger.Warn("attachment retention registry unavailable")
			return
		}
		hasMore := len(page) > pageLimit
		if hasMore {
			page = page[:pageLimit]
		}
		completedPage := true
		for _, organization := range page {
			if ctx.Err() != nil || remaining <= 0 || s.attachmentSweepContinuations.len() >= attachmentSweepContinuationLimit {
				completedPage = false
				break
			}
			state := s.attachmentSweepContinuations.take(organization.ID)
			used, nextState, done, err := s.sweepOrganizationAttachmentsBudgeted(ctx, organization, remaining, state)
			remaining -= max(1, used)
			if err != nil {
				if ctx.Err() != nil {
					if state.organizationID != "" {
						s.attachmentSweepContinuations.pushFront(state)
					}
					completedPage = false
					break
				}
				s.config.Logger.Warn("attachment retention failed", "organization", organization.ID)
				s.attachmentSweepCursor = organization.ID
				continue
			}
			s.attachmentSweepCursor = organization.ID
			if !done {
				s.attachmentSweepContinuations.pushBack(nextState)
				completedPage = false
				break
			}
		}
		if completedPage && !hasMore {
			s.attachmentSweepRoundReachedEnd = true
		}
	}
	if s.attachmentSweepRoundReachedEnd && s.attachmentSweepContinuations.len() == 0 {
		s.attachmentSweepCursor = ""
		s.attachmentSweepRoundReachedEnd = false
		s.attachmentSweepAt = s.config.Now().Add(time.Hour)
	}
}

func (s *Service) pruneSupersededDiffs(ctx context.Context, maxOrgs int) {
	limitOrgs := min(supersededDiffMaxOrgsPerTick, maxOrgs)
	if limitOrgs <= 0 {
		limitOrgs = supersededDiffMaxOrgsPerTick
	}
	page, err := s.registry.ReadyOrganizationsPage(ctx, s.diffSweepCursor, limitOrgs+1)
	if err != nil {
		return
	}
	hasMore := len(page) > limitOrgs
	if hasMore {
		page = page[:limitOrgs]
	}
	remaining := supersededDiffFleetBudget
	completedAll := true
	for _, organization := range page {
		if ctx.Err() != nil || remaining <= 0 {
			completedAll = false
			break
		}
		s.diffSweepCursor = organization.ID
		limit := min(supersededDiffOrgLimit, remaining)
		pruned, err := s.pruneOrganizationSupersededDiffs(ctx, organization, limit)
		if err != nil {
			s.config.Logger.Warn("superseded diff retention failed", "organization", organization.ID)
			remaining -= limit
			continue
		}
		remaining -= max(1, pruned)
	}
	if completedAll && !hasMore {
		s.diffSweepCursor = ""
	}
}

func (s *Service) pruneOrganizationSupersededDiffs(ctx context.Context, organization Organization, limit int) (int, error) {
	status, raw, err := s.serviceCall(ctx, organization, "/internal/v1/diff-bodies/prune", map[string]int{"limit": limit}, nil)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return 0, errors.New("superseded diff retention unavailable")
	}
	var result struct {
		Pruned int `json:"pruned"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return 0, err
	}
	return result.Pruned, nil
}

func (s *Service) sweepOrganizationAttachments(ctx context.Context, organization Organization) error {
	_, workBudget := s.attachmentSweepBudgets()
	var state attachmentSweepState
	for {
		_, next, done, err := s.sweepOrganizationAttachmentsBudgeted(ctx, organization, workBudget, state)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		state = next
	}
}

func (s *Service) sweepOrganizationAttachmentsBudgeted(ctx context.Context, organization Organization, workBudget int, state attachmentSweepState) (int, attachmentSweepState, bool, error) {
	used := 0
	var deletionErr error
	if state.organizationID != organization.ID || state.resumeExpired {
		status, raw, err := s.serviceCall(ctx, organization, "/internal/v1/attachments/expired", attachment.DeletionScan{Archives: true}, nil)
		used = 1
		if err != nil {
			return used, attachmentSweepState{}, false, err
		}
		if status != http.StatusOK {
			return used, attachmentSweepState{}, false, errors.New("attachment retention metadata unavailable")
		}
		var records []attachment.AttachmentDeletionReceipt
		if err := json.Unmarshal(raw, &records); err != nil {
			return used, attachmentSweepState{}, false, err
		}
		for i, record := range records {
			if used >= workBudget {
				return used, attachmentSweepState{organizationID: organization.ID, resumeExpired: true}, false, deletionErr
			}
			unlock := s.attachmentLocks.lockNamespace(organization.ID, attachmentDeletionNamespace(record), true)
			err := s.removeAttachment(ctx, organization, record, "entry")
			unlock()
			used++
			deletionErr = errors.Join(deletionErr, err)
			if used >= workBudget && i+1 < len(records) {
				return used, attachmentSweepState{organizationID: organization.ID, resumeExpired: true}, false, deletionErr
			}
		}
		if s.attachments == nil {
			return used, attachmentSweepState{}, true, deletionErr
		}
		state = attachmentSweepState{organizationID: organization.ID}
	}
	if s.attachments == nil {
		return used, attachmentSweepState{}, true, deletionErr
	}
	afterKey := state.afterKey
	for i := state.namespaceIndex; i < len(attachmentOrphanNamespaces); i++ {
		if used >= workBudget {
			return used, attachmentSweepState{organizationID: organization.ID, namespaceIndex: i, afterKey: afterKey}, false, deletionErr
		}
		objects := attachmentOrphanNamespaces[i]
		result, err := s.sweepAttachmentOrphans(ctx, organization, objects.prefix, objects.endpoint, afterKey, workBudget-used)
		used += max(1, result.Used)
		if err != nil {
			return used, attachmentSweepState{}, false, errors.Join(deletionErr, err)
		}
		if !result.Done {
			return used, attachmentSweepState{organizationID: organization.ID, namespaceIndex: i, afterKey: result.NextAfter}, false, deletionErr
		}
		afterKey = ""
	}
	return used, attachmentSweepState{}, true, deletionErr
}

func (s *Service) sweepAttachmentOrphans(ctx context.Context, organization Organization, namespace, endpoint, afterKey string, budget int) (attachmentsweep.Result, error) {
	sweep := attachmentsweep.Sweep{
		Storage: s.attachments, Now: s.config.Now,
		Lookup: func(input attachment.ObjectLookup) (int, []byte, error) {
			return s.serviceCall(ctx, organization, endpoint, input, nil)
		},
		Lock:  func() func() { return s.attachmentLocks.lockNamespace(organization.ID, namespace, true) },
		Audit: func() error { return s.auth.audit(ctx, "entry", organization.ID, "attachment_deleted") },
	}
	return sweep.RunBudgeted(ctx, organization.ID, namespace, afterKey, budget)
}

func attachmentUploadResponse(c echo.Context, organization string, status int, raw []byte) error {
	var record attachment.Metadata
	if err := json.Unmarshal(raw, &record); err != nil || record.Validate() != nil {
		return attachmentError(c, http.StatusBadGateway, "tenant_unavailable", "Attachment metadata is invalid")
	}
	record.Reference = record.Markdown(organization)
	record.AuthorizedPrincipal = ""
	return c.JSON(status, record)
}
