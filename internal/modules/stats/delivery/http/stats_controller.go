package http

import (
	"context"
	"net/http"
	"strconv"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/delivery"
	_ "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/stats/model"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/stats/usecase"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/database"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/exception"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/response"
)

type StatsController struct {
	useCase usecase.StatsUseCase
}

func NewStatsController(useCase usecase.StatsUseCase) *StatsController {
	return &StatsController{
		useCase: useCase,
	}
}

func requirePlatformStatsContext(r *http.Request) (context.Context, error) {
	if _, ok := delivery.GetContextString(r.Context(), delivery.UserIDKey); !ok {
		return nil, exception.ErrUnauthorized
	}
	// Reject org-scoped context (e.g. X-Organization-ID header or org-bound API key) so
	// Casbin cannot satisfy a platform endpoint through an organization-scoped role.
	if database.GetOrganizationID(r.Context()) != "" {
		return nil, exception.ErrForbidden
	}
	if orgID, ok := delivery.GetContextString(r.Context(), delivery.OrganizationIDKey); ok && orgID != "" {
		return nil, exception.ErrForbidden
	}
	return database.SetPlatformReadContext(r.Context(), true), nil
}

// HTTPSummary godoc
// @Summary      Get organization dashboard summary
// @Description  Returns tenant-scoped statistics for the validated active organization.
// @Tags         stats
// @Security     BearerAuth
// @Produce      json
// @Success      200  {object}  response.SwaggerSuccessResponseWrapper{data=model.DashboardSummary}
// @Failure      401  {object}  response.SwaggerErrorResponseWrapper "Unauthorized"
// @Failure      403  {object}  response.SwaggerErrorResponseWrapper "Forbidden"
// @Failure      500  {object}  response.SwaggerErrorResponseWrapper "Internal server error"
// @Router       /stats/summary [get]
func (h *StatsController) HTTPSummary(w http.ResponseWriter, r *http.Request) {
	res, err := h.useCase.GetDashboardSummary(r.Context())
	if err != nil {
		response.WriteHTTPError(w, err, "failed to get dashboard summary")
		return
	}
	response.WriteSuccess(w, http.StatusOK, res)
}

// HTTPActivity godoc
// @Summary      Get organization activity chart data
// @Description  Returns daily activity metrics for the validated active organization.
// @Tags         stats
// @Security     BearerAuth
// @Produce      json
// @Param        days query int false "Number of days to retrieve (default 7)"
// @Success      200  {object}  response.SwaggerSuccessResponseWrapper{data=model.DashboardActivity}
// @Failure      401  {object}  response.SwaggerErrorResponseWrapper "Unauthorized"
// @Failure      403  {object}  response.SwaggerErrorResponseWrapper "Forbidden"
// @Failure      500  {object}  response.SwaggerErrorResponseWrapper "Internal server error"
// @Router       /stats/activity [get]
func (h *StatsController) HTTPActivity(w http.ResponseWriter, r *http.Request) {
	daysStr := r.URL.Query().Get("days")
	if daysStr == "" {
		daysStr = "7"
	}
	days, _ := strconv.Atoi(daysStr)

	res, err := h.useCase.GetDashboardActivity(r.Context(), days)
	if err != nil {
		response.WriteHTTPError(w, err, "failed to get activity data")
		return
	}
	response.WriteSuccess(w, http.StatusOK, res)
}

// HTTPInsights godoc
// @Summary      Get organization insights
// @Description  Returns role activity insights for the validated active organization.
// @Tags         stats
// @Security     BearerAuth
// @Produce      json
// @Success      200  {object}  response.SwaggerSuccessResponseWrapper{data=model.SystemInsights}
// @Failure      401  {object}  response.SwaggerErrorResponseWrapper "Unauthorized"
// @Failure      403  {object}  response.SwaggerErrorResponseWrapper "Forbidden"
// @Failure      500  {object}  response.SwaggerErrorResponseWrapper "Internal server error"
// @Router       /stats/insights [get]
func (h *StatsController) HTTPInsights(w http.ResponseWriter, r *http.Request) {
	res, err := h.useCase.GetSystemInsights(r.Context())
	if err != nil {
		response.WriteHTTPError(w, err, "failed to get system insights")
		return
	}
	response.WriteSuccess(w, http.StatusOK, res)
}

// HTTPPlatformSummary godoc
// @Summary      Get platform-wide dashboard summary
// @Description  Returns global platform statistics (requires explicit platform admin permission).
// @Tags         stats
// @Security     BearerAuth
// @Produce      json
// @Success      200  {object}  response.SwaggerSuccessResponseWrapper{data=model.DashboardSummary}
// @Failure      401  {object}  response.SwaggerErrorResponseWrapper "Unauthorized"
// @Failure      403  {object}  response.SwaggerErrorResponseWrapper "Forbidden"
// @Failure      500  {object}  response.SwaggerErrorResponseWrapper "Internal server error"
// @Router       /stats/platform/summary [get]
func (h *StatsController) HTTPPlatformSummary(w http.ResponseWriter, r *http.Request) {
	ctx, err := requirePlatformStatsContext(r)
	if err != nil {
		response.WriteHTTPError(w, err, "platform stats authorization required")
		return
	}
	res, err := h.useCase.GetPlatformDashboardSummary(ctx)
	if err != nil {
		response.WriteHTTPError(w, err, "failed to get platform dashboard summary")
		return
	}
	response.WriteSuccess(w, http.StatusOK, res)
}

// HTTPPlatformActivity godoc
// @Summary      Get platform-wide activity chart data
// @Description  Returns global daily activity metrics (requires explicit platform admin permission).
// @Tags         stats
// @Security     BearerAuth
// @Produce      json
// @Param        days query int false "Number of days to retrieve (default 7)"
// @Success      200  {object}  response.SwaggerSuccessResponseWrapper{data=model.DashboardActivity}
// @Failure      401  {object}  response.SwaggerErrorResponseWrapper "Unauthorized"
// @Failure      403  {object}  response.SwaggerErrorResponseWrapper "Forbidden"
// @Failure      500  {object}  response.SwaggerErrorResponseWrapper "Internal server error"
// @Router       /stats/platform/activity [get]
func (h *StatsController) HTTPPlatformActivity(w http.ResponseWriter, r *http.Request) {
	ctx, err := requirePlatformStatsContext(r)
	if err != nil {
		response.WriteHTTPError(w, err, "platform stats authorization required")
		return
	}

	daysStr := r.URL.Query().Get("days")
	if daysStr == "" {
		daysStr = "7"
	}
	days, _ := strconv.Atoi(daysStr)

	res, err := h.useCase.GetPlatformDashboardActivity(ctx, days)
	if err != nil {
		response.WriteHTTPError(w, err, "failed to get platform activity data")
		return
	}
	response.WriteSuccess(w, http.StatusOK, res)
}

// HTTPPlatformInsights godoc
// @Summary      Get platform-wide insights
// @Description  Returns global role activity insights (requires explicit platform admin permission).
// @Tags         stats
// @Security     BearerAuth
// @Produce      json
// @Success      200  {object}  response.SwaggerSuccessResponseWrapper{data=model.SystemInsights}
// @Failure      401  {object}  response.SwaggerErrorResponseWrapper "Unauthorized"
// @Failure      403  {object}  response.SwaggerErrorResponseWrapper "Forbidden"
// @Failure      500  {object}  response.SwaggerErrorResponseWrapper "Internal server error"
// @Router       /stats/platform/insights [get]
func (h *StatsController) HTTPPlatformInsights(w http.ResponseWriter, r *http.Request) {
	ctx, err := requirePlatformStatsContext(r)
	if err != nil {
		response.WriteHTTPError(w, err, "platform stats authorization required")
		return
	}
	res, err := h.useCase.GetPlatformSystemInsights(ctx)
	if err != nil {
		response.WriteHTTPError(w, err, "failed to get platform system insights")
		return
	}
	response.WriteSuccess(w, http.StatusOK, res)
}
