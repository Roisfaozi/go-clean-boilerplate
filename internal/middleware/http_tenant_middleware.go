package middleware

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/delivery"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/organization/repository"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/organization/usecase"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/database"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/response"
	"github.com/sirupsen/logrus"
)

const (
	// OrgIDHeader is the header name for organization ID
	OrgIDHeader = "X-Organization-ID"
	// OrgSlugHeader is the header name for organization slug
	OrgSlugHeader = "X-Organization-Slug"
)

var (
	errConflictingOrganizationSource = errors.New("conflicting organization identifiers")
	errOrganizationNotFound          = errors.New("organization not found")
)

// TenantMiddleware validates organization membership and sets org context.
// Uses IOrganizationReader for cached membership validation.
type TenantMiddleware struct {
	OrgRepo repository.OrganizationRepository
	Reader  usecase.IOrganizationReader
	Log     *logrus.Logger
}

// NewTenantMiddleware creates a new TenantMiddleware instance
func NewTenantMiddleware(
	orgRepo repository.OrganizationRepository,
	reader usecase.IOrganizationReader,
	log *logrus.Logger,
) *TenantMiddleware {
	return &TenantMiddleware{
		OrgRepo: orgRepo,
		Reader:  reader,
		Log:     log,
	}
}

// InvalidateMembershipCache delegates cache invalidation to the reader
func (m *TenantMiddleware) InvalidateMembershipCache(ctx context.Context, orgID, userID string) error {
	return m.Reader.InvalidateMembershipCache(ctx, orgID, userID)
}

// isOrganizationResourcePath reports whether the URL path addresses an organization resource
// whose first segment after "organizations" is an organization identifier rather than another resource.
func isOrganizationResourcePath(urlPath string) bool {
	parts := strings.Split(strings.Trim(urlPath, "/"), "/")
	for i, part := range parts {
		if part == "organizations" && i+1 < len(parts) {
			next := parts[i+1]
			return next != "" && next != "me" && next != "invitations"
		}
	}
	return false
}

// extractPathOrganizationIdentifiers reads organization ID or slug only from explicit org path
// parameters or organization resource routes, avoiding blind fallback from non-org {id} params.
func extractPathOrganizationIdentifiers(r *http.Request) (orgID string, orgSlug string, err error) {
	explicitID := strings.TrimSpace(r.PathValue("organization_id"))
	altExplicitID := strings.TrimSpace(r.PathValue("orgId"))
	if explicitID != "" && altExplicitID != "" && explicitID != altExplicitID {
		return "", "", errConflictingOrganizationSource
	}
	if explicitID != "" {
		orgID = explicitID
	} else if altExplicitID != "" {
		orgID = altExplicitID
	}

	if !isOrganizationResourcePath(r.URL.Path) {
		return orgID, "", nil
	}

	if id := strings.TrimSpace(r.PathValue("id")); id != "" {
		if id == "slug" {
			if action := strings.TrimSpace(r.PathValue("action")); action != "" {
				orgSlug = action
			}
		} else if id != "me" && id != "invitations" {
			if orgID != "" && orgID != id {
				return "", "", errConflictingOrganizationSource
			}
			orgID = id
		}
	}

	if slug := strings.TrimSpace(r.PathValue("slug")); slug != "" {
		if orgSlug != "" && orgSlug != slug {
			return "", "", errConflictingOrganizationSource
		}
		orgSlug = slug
	}

	return orgID, orgSlug, nil
}

// resolveOrganizationID resolves organization ID across explicit sources (header, context, path, slug)
// and rejects conflicting values with errConflictingOrganizationSource.
func (m *TenantMiddleware) resolveOrganizationID(r *http.Request, allowUnresolvedSlug bool) (string, error) {
	ctxDeliveryOrgID, _ := delivery.GetContextString(r.Context(), delivery.OrganizationIDKey)
	ctxDeliveryOrgID = strings.TrimSpace(ctxDeliveryOrgID)
	ctxDBOrgID := strings.TrimSpace(database.GetOrganizationID(r.Context()))

	pathOrgID, pathOrgSlug, err := extractPathOrganizationIdentifiers(r)
	if err != nil {
		return "", err
	}

	candidates := make([]string, 0, len(r.Header.Values(OrgIDHeader))+3)
	for _, v := range r.Header.Values(OrgIDHeader) {
		candidates = append(candidates, strings.TrimSpace(v))
	}
	candidates = append(candidates, ctxDeliveryOrgID, ctxDBOrgID, pathOrgID)

	resolvedOrgID := ""
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if resolvedOrgID != "" && resolvedOrgID != candidate {
			return "", errConflictingOrganizationSource
		}
		resolvedOrgID = candidate
	}

	slugCandidates := make([]string, 0, len(r.Header.Values(OrgSlugHeader))+1)
	for _, v := range r.Header.Values(OrgSlugHeader) {
		slugCandidates = append(slugCandidates, strings.TrimSpace(v))
	}
	slugCandidates = append(slugCandidates, pathOrgSlug)

	resolvedSlug := ""
	for _, candidate := range slugCandidates {
		if candidate == "" {
			continue
		}
		if resolvedSlug != "" && resolvedSlug != candidate {
			return "", errConflictingOrganizationSource
		}
		resolvedSlug = candidate
	}

	if resolvedSlug != "" {
		org, err := m.OrgRepo.FindBySlug(r.Context(), resolvedSlug)
		if err != nil || org == nil {
			if resolvedOrgID != "" {
				return "", errConflictingOrganizationSource
			}
			if allowUnresolvedSlug {
				return "", nil
			}
			return "", errOrganizationNotFound
		}
		if resolvedOrgID != "" && resolvedOrgID != org.ID {
			return "", errConflictingOrganizationSource
		}
		resolvedOrgID = org.ID
	}

	return resolvedOrgID, nil
}

// HTTPRequireOrganization enforces organization presence and tenant isolation for net/http.
func (m *TenantMiddleware) HTTPRequireOrganization() delivery.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			userID, ok := delivery.GetContextString(r.Context(), delivery.UserIDKey)
			if !ok {
				response.WriteError(w, http.StatusUnauthorized, errors.New("user not authenticated"), "unauthorized")
				return
			}

			allowDeleted := database.CanAccessDeletedOrganizations(r.Context())
			orgID, err := m.resolveOrganizationID(r, false)
			if err != nil {
				switch {
				case errors.Is(err, errConflictingOrganizationSource):
					response.WriteError(w, http.StatusBadRequest, err, "conflicting organization identifier")
				case errors.Is(err, errOrganizationNotFound):
					response.WriteError(w, http.StatusNotFound, err, "organization not found")
				default:
					response.WriteError(w, http.StatusBadRequest, err, "invalid organization identifier")
				}
				return
			}

			if orgID == "" {
				response.WriteError(w, http.StatusBadRequest, errors.New("organization ID or slug is required"), "missing organization identifier")
				return
			}

			isMember, err := m.Reader.ValidateMembership(r.Context(), orgID, userID)
			if err != nil {
				if m.Log != nil {
					m.Log.WithError(err).Error("Failed to validate membership")
				}
				response.WriteError(w, http.StatusInternalServerError, err, "internal server error")
				return
			}

			if !isMember && !allowDeleted {
				response.WriteError(w, http.StatusForbidden, errors.New("user is not a member of this organization"), "access denied")
				return
			}

			ctx := database.SetOrganizationContext(r.Context(), orgID)
			ctx = delivery.SetContextValue(ctx, delivery.OrganizationIDKey, orgID)

			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// HTTPOptionalOrganization injects organization context if present without requiring it,
// while still rejecting conflicting organization identifiers with HTTP 400.
func (m *TenantMiddleware) HTTPOptionalOrganization() delivery.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			orgID, err := m.resolveOrganizationID(r, true)
			if err != nil {
				if errors.Is(err, errConflictingOrganizationSource) {
					response.WriteError(w, http.StatusBadRequest, err, "conflicting organization identifier")
					return
				}
				response.WriteError(w, http.StatusBadRequest, err, "invalid organization identifier")
				return
			}

			if orgID != "" {
				ctx := database.SetOrganizationContext(r.Context(), orgID)
				ctx = delivery.SetContextValue(ctx, delivery.OrganizationIDKey, orgID)
				r = r.WithContext(ctx)
			}

			next.ServeHTTP(w, r)
		})
	}
}
