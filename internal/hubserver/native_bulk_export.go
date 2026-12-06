package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/explain"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"

	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) exportNativeWorkItems(c echo.Context) error {
	params, err := nativeReadQuery(c)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	page, err := s.readBulkExport(c.Request().Context(), hubscope.NativeRequestScope(c), params)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, page)
}

func (s *Service) readBulkExport(ctx context.Context, scope hubscope.NativeScope, params url.Values) (operatortool.WorkBulkExportPage, error) {
	page := operatortool.WorkBulkExportPage{ProjectID: string(scope.Project), GeneratedAt: s.config.Clock(), Freshness: explain.SourceAvailable, Items: []operatortool.WorkBulkExportItem{}}
	single := url.Values{}
	for name, values := range params {
		single[name] = values
	}
	single.Del("state")
	single.Del("label")
	if err := hubapi.ValidateNativeQuery(single, "open", "archived"); err != nil {
		return page, err
	}
	if err := hubrecords.ValidateNativeIssueQuery(params); err != nil {
		return page, err
	}
	path := "/api/v2/organizations/" + url.PathEscape(string(scope.Organization)) + "/projects/" + url.PathEscape(string(scope.Project)) + "/work-items/export"
	limit, cursor, key, err := s.readNativePageLimit(ctx, scope, path, params, operatortool.WorkBulkExportMaxItems, operatortool.WorkBulkExportMaxItems)
	if err != nil {
		if rawCursor := params.Get("cursor"); rawCursor != "" {
			if commentCursor, direction, commentErr := s.readNativeCommentCursor(ctx, scope, params, operatortool.WorkBulkExportMaxItems, operatortool.WorkBulkExportMaxItems); commentErr == nil {
				return s.readBulkExportCommentContinuation(ctx, scope, page, commentCursor.WorkItemID, rawCursor, direction)
			}
		}
		return page, err
	}
	selection, err := boardRecordSelection(scope, params)
	if err != nil {
		return page, err
	}
	after := int64(0)
	if cursor.After != "" {
		after, err = strconv.ParseInt(cursor.After, 10, 64)
		if err != nil || after < 0 {
			return page, hubapi.NativePublicInvalid("Cursor is invalid")
		}
	}
	filter := corestore.WorkItemExportSelection{ProjectID: scope.Project, States: selection.States, Labels: selection.Labels, Archived: selection.Archived, Terminal: selection.Terminal, Reporter: selection.Reporter, PrincipalID: scope.Actor().PrincipalID}
	probeCursor := cursor
	probeCursor.After = strconv.FormatInt(math.MaxInt64, 10)
	probeNextCursor, err := encodeNativeCursor(probeCursor, key)
	if err != nil {
		return page, err
	}
	truncatedEnvelopeBytes, err := bulkExportPageEnvelopeBytes(page, probeNextCursor)
	if err != nil {
		return page, err
	}
	finalEnvelopeBytes, err := bulkExportPageEnvelopeBytes(page, "")
	if err != nil {
		return page, err
	}
	size := truncatedEnvelopeBytes
	for len(page.Items) < limit {
		filter.IncludeTotal = len(page.Items) == 0
		batchSize := min(corestore.MaxPageSize-1, limit-len(page.Items))
		batchLimit := batchSize + 1
		var rows []corestore.WorkItem
		err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
			if err := s.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
				return err
			}
			project, err := r.Project(ctx, scope.Project)
			if err != nil {
				return err
			}
			if project.DeletedAt != nil {
				return corestore.ErrNotFound
			}
			var total int64
			rows, total, err = r.ExportWorkItems(ctx, filter, after, batchLimit)
			if filter.IncludeTotal {
				page.Total = int(total)
			}
			return err
		})
		if err != nil {
			return page, err
		}
		if len(rows) == 0 {
			page.Truncated = false
			break
		}
		accepted := 0
		for _, row := range rows {
			if accepted == batchSize {
				break
			}
			item := string(row.NativeID)
			issue, err := s.readWorkItem(ctx, scope, item)
			if err != nil {
				return page, bulkExportItemFailure(item, "read issue", err)
			}
			itemEnvelope := truncatedEnvelopeBytes
			if len(page.Items) == 0 && len(rows) == 1 {
				itemEnvelope = finalEnvelopeBytes
				size = finalEnvelopeBytes
			}
			exported, step, err := s.readBulkExportItem(ctx, scope, issue, "", "", itemEnvelope)
			if err != nil {
				var tooLarge *operatortool.ResultTooLargeError
				if errors.As(err, &tooLarge) {
					if len(page.Items) > 0 {
						break
					}
					return page, bulkExportItemFailure(item, "encode item", err)
				}
				if step == "" {
					step = "read comments"
				}
				return page, bulkExportItemFailure(item, step, err)
			}
			raw, err := json.Marshal(exported)
			if err != nil {
				return page, bulkExportItemFailure(item, "encode item", err)
			}
			itemBytes := len(raw) + bulkExportItemFinalizeHeadroom
			if len(page.Items) > 0 {
				itemBytes++
			}
			if size+itemBytes > operatortool.WorkBulkExportMaxBytes {
				if len(page.Items) == 0 {
					return page, bulkExportItemFailure(item, "encode item", &operatortool.ResultTooLargeError{SizeBytes: size + itemBytes, LimitBytes: operatortool.WorkBulkExportMaxBytes})
				}
				break
			}
			size += itemBytes
			page.Items = append(page.Items, exported)
			after = row.Number
			cursor.After = strconv.FormatInt(after, 10)
			accepted++
		}
		page.Truncated = accepted < len(rows)
		if accepted < min(len(rows), batchSize) || !page.Truncated {
			break
		}
	}
	if err := s.finalizeBulkExportPage(ctx, scope, &page); err != nil {
		return page, err
	}
	if page.Truncated {
		page.NextCursor, err = encodeNativeCursor(cursor, key)
		if err != nil {
			return page, err
		}
	}
	return page, nil
}

func (s *Service) readBulkExportCommentContinuation(ctx context.Context, scope hubscope.NativeScope, page operatortool.WorkBulkExportPage, item, startCursor, direction string) (operatortool.WorkBulkExportPage, error) {
	if err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		return s.authorizeBulkExportItem(ctx, r, scope, tracker.NativeWorkItemID(item))
	}); err != nil {
		return page, err
	}
	issue, err := s.readWorkItem(ctx, scope, item)
	if err != nil {
		return page, bulkExportItemFailure(item, "read issue", err)
	}
	envelopeBytes, err := bulkExportPageEnvelopeBytes(page, "")
	if err != nil {
		return page, err
	}
	exported, step, err := s.readBulkExportItem(ctx, scope, issue, startCursor, direction, envelopeBytes)
	if err != nil {
		var tooLarge *operatortool.ResultTooLargeError
		if errors.As(err, &tooLarge) {
			return page, bulkExportItemFailure(item, "encode item", err)
		}
		if step == "" {
			step = "read comments"
		}
		return page, bulkExportItemFailure(item, step, err)
	}
	raw, err := json.Marshal(exported)
	if err != nil {
		return page, bulkExportItemFailure(item, "encode item", err)
	}
	if envelopeBytes+len(raw)+bulkExportItemFinalizeHeadroom > operatortool.WorkBulkExportMaxBytes {
		return page, bulkExportItemFailure(item, "encode item", &operatortool.ResultTooLargeError{SizeBytes: envelopeBytes + len(raw) + bulkExportItemFinalizeHeadroom, LimitBytes: operatortool.WorkBulkExportMaxBytes})
	}
	page.Items = append(page.Items, exported)
	page.Total = 1
	page.Truncated = false
	if err := s.finalizeBulkExportPage(ctx, scope, &page); err != nil {
		return page, err
	}
	return page, nil
}

func (s *Service) finalizeBulkExportPage(ctx context.Context, scope hubscope.NativeScope, page *operatortool.WorkBulkExportPage) error {
	return s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.authorizeBulkExportItem(ctx, r, scope, ""); err != nil {
			return err
		}
		for _, item := range page.Items {
			if err := s.authorizeBulkExportItem(ctx, r, scope, item.WorkItemID); err != nil {
				return err
			}
		}
		head, err := r.BoardSequence(ctx, scope.Project)
		if err != nil {
			return err
		}
		for index := range page.Items {
			page.Items[index].ChangeSequence = head.Sequence
			page.Items[index].OmittedFields = slices.DeleteFunc(page.Items[index].OmittedFields, func(field string) bool { return field == "change_sequence" })
		}
		return nil
	})
}

const bulkExportMaxCommentPages = 2
const bulkExportItemFinalizeHeadroom = 40

func bulkExportPageEnvelopeBytes(page operatortool.WorkBulkExportPage, nextCursor string) (int, error) {
	envelope := operatortool.WorkBulkExportPage{
		ProjectID:   page.ProjectID,
		GeneratedAt: page.GeneratedAt,
		Freshness:   page.Freshness,
		Items:       []operatortool.WorkBulkExportItem{},
		Total:       math.MaxInt64,
		Truncated:   nextCursor != "",
		NextCursor:  nextCursor,
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return 0, err
	}
	return len(raw) + 1, nil
}

func (s *Service) readBulkExportItem(ctx context.Context, scope hubscope.NativeScope, issue tracker.NativeIssue, startCursor, direction string, envelopeBytes int) (operatortool.WorkBulkExportItem, string, error) {
	exported := operatortool.WorkBulkExportItem{NativeIssue: s.nativeIssueResponse(issue), Comments: []tracker.NativeComment{}}
	raw, err := json.Marshal(exported)
	if err != nil {
		return exported, "encode item", err
	}
	itemOverhead := envelopeBytes + bulkExportItemFinalizeHeadroom
	size := len(raw) + itemOverhead
	cursor := startCursor
	for range bulkExportMaxCommentPages {
		params := url.Values{"limit": {strconv.Itoa(corestore.MaxPageSize)}}
		if direction != "" {
			params.Set("direction", direction)
		}
		if cursor != "" {
			params.Set("cursor", cursor)
		}
		commentPage, nextSize, step, err := s.readCommentRecordsPage(ctx, scope, string(issue.WorkItemID), params, commentPageOptions{
			maxBytes:        operatortool.WorkBulkExportMaxBytes,
			initialBytes:    size,
			stopOnOversized: true,
			authorize: func(ctx context.Context, r tenantstore.Reader) error {
				return s.authorizeBulkExportItem(ctx, r, scope, issue.WorkItemID)
			},
			oversized: func(total int) error {
				return &operatortool.ResultTooLargeError{SizeBytes: total, LimitBytes: operatortool.WorkBulkExportMaxBytes}
			},
		})
		if err != nil {
			var tooLarge *operatortool.ResultTooLargeError
			if len(exported.Comments) > 0 && errors.As(err, &tooLarge) {
				break
			}
			return exported, step, err
		}
		exported.Comments = append(exported.Comments, commentPage.Items...)
		size = nextSize
		cursor = commentPage.NextCursor
		if cursor == "" || len(commentPage.Items) < corestore.MaxPageSize {
			break
		}
	}
	if cursor != "" {
		exported.CommentsTruncated = true
		exported.CommentsNextCursor = cursor
		if size+len(cursor)+64 > operatortool.WorkBulkExportMaxBytes {
			for len(exported.Comments) > 1 {
				encoded, err := json.Marshal(exported)
				if err != nil {
					return exported, "encode item", err
				}
				if itemOverhead+len(encoded) <= operatortool.WorkBulkExportMaxBytes {
					break
				}
				exported.Comments = exported.Comments[:len(exported.Comments)-1]
				nextCursor, err := s.encodeBulkExportCommentCursor(ctx, scope, string(issue.WorkItemID), direction, exported.Comments[len(exported.Comments)-1].Sequence)
				if err != nil {
					return exported, "encode comments cursor", err
				}
				exported.CommentsNextCursor = nextCursor
			}
		}
	}
	if err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		return s.authorizeBulkExportItem(ctx, r, scope, issue.WorkItemID)
	}); err != nil {
		return exported, "authorize item", err
	}
	return exported, "", nil
}

func (s *Service) encodeBulkExportCommentCursor(ctx context.Context, scope hubscope.NativeScope, item, direction string, afterSequence int64) (string, error) {
	path := "/api/v2/organizations/" + url.PathEscape(string(scope.Organization)) + "/projects/" + url.PathEscape(string(scope.Project)) + "/work-items/" + url.PathEscape(item) + "/comments"
	params := url.Values{}
	if direction != "" {
		params.Set("direction", direction)
	}
	_, cursor, key, err := s.readNativePage(ctx, scope, path, params)
	if err != nil {
		return "", err
	}
	cursor.WorkItemID = item
	cursor.After = strconv.FormatInt(afterSequence, 10)
	return encodeNativeCursor(cursor, key)
}
func (s *Service) authorizeBulkExportItem(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, item tracker.NativeWorkItemID) error {
	if err := s.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
		return err
	}
	if scope.Credential.Hosted != nil {
		member, err := r.AuthorizeAccess(ctx, s.accessAuthority(scope, false), s.config.Clock())
		if err != nil {
			return err
		}
		if member.UserID != "" && hubapi.LesserHostedRole(member.Role, scope.Credential.HostedRole) != scope.Credential.HostedRole {
			return auth.ErrHostedIdentity
		}
	}
	project, err := r.Project(ctx, scope.Project)
	if err != nil {
		return err
	}
	if project.DeletedAt != nil {
		return corestore.ErrNotFound
	}
	if item == "" {
		return nil
	}
	row, err := r.WorkItem(ctx, scope.Project, item)
	if err != nil {
		return err
	}
	if !scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(row.ActorPrincipalID)}) {
		return corestore.ErrNotFound
	}
	return nil
}

func bulkExportItemFailure(id, step string, err error) error {
	return &operatortool.WorkBulkExportItemError{Code: "bulk_export_item_failed", Message: "Work item could not be exported: " + step, WorkItemID: id, Err: fmt.Errorf("%s: %w", step, err)}
}
