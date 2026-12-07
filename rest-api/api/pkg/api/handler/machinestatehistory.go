// Bridge patch (A2): read Core's machine state history over REST so release
// evidence no longer needs a direct gRPC client. Not upstream.

package handler

import (
	"net/http"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/NVIDIA/infra-controller/rest-api/api/pkg/api/handler/util/common"
	auth "github.com/NVIDIA/infra-controller/rest-api/auth/pkg/authorization"
	cutil "github.com/NVIDIA/infra-controller/rest-api/common/pkg/util"
	cdb "github.com/NVIDIA/infra-controller/rest-api/db/pkg/db"
	cdbm "github.com/NVIDIA/infra-controller/rest-api/db/pkg/db/model"
	corev1 "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// APIMachineStateEvent is one Core state transition, oldest first.
type APIMachineStateEvent struct {
	State        string    `json:"state"`
	StateVersion string    `json:"stateVersion"`
	Created      time.Time `json:"created"`
}

// GetMachineStateHistoryHandler serves GET /machine/{id}/state-history.
type GetMachineStateHistoryHandler struct {
	dbSession *cdb.Session
	scp       common.SiteTemporalClientPool
}

// NewGetMachineStateHistoryHandler returns the handler.
func NewGetMachineStateHistoryHandler(dbSession *cdb.Session, scp common.SiteTemporalClientPool) GetMachineStateHistoryHandler {
	return GetMachineStateHistoryHandler{dbSession: dbSession, scp: scp}
}

// Handle proxies Core FindMachineStateHistories (SiteAgent is allowed by Core RBAC).
// Core keeps only the last 250 transitions per machine.
func (h GetMachineStateHistoryHandler) Handle(c echo.Context) error {
	org, dbUser, ctx, logger, span := common.SetupHandler("Machine", "GetStateHistory", c)
	if span != nil {
		defer span.End()
	}
	if dbUser == nil {
		return cutil.NewAPIErrorResponse(c, http.StatusInternalServerError, "Failed to retrieve current user", nil)
	}
	if ok, _ := auth.ValidateOrgMembership(dbUser, org); !ok {
		return cutil.NewAPIErrorResponse(c, http.StatusForbidden, "Failed to validate membership for org", nil)
	}
	if !auth.ValidateUserRoles(dbUser, org, nil, auth.ProviderAdminRole) {
		return cutil.NewAPIErrorResponse(c, http.StatusForbidden, "User doesn't have Provider Admin role with org", nil)
	}

	var since time.Time
	if s := c.QueryParam("since"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return cutil.NewAPIErrorResponse(c, http.StatusBadRequest, "since must be RFC3339", nil)
		}
		since = t
	}

	machine, err := cdbm.NewMachineDAO(h.dbSession).GetByID(ctx, nil, c.Param("id"), nil, false)
	if err != nil {
		if err == cdb.ErrDoesNotExist {
			return cutil.NewAPIErrorResponse(c, http.StatusNotFound, "Could not find Machine specified in URL", nil)
		}
		return cutil.NewAPIErrorResponse(c, http.StatusInternalServerError, "Failed to retrieve Machine", nil)
	}
	provider, err := common.GetInfrastructureProviderForOrg(ctx, nil, h.dbSession, org)
	if err != nil || provider.ID != machine.InfrastructureProviderID {
		return cutil.NewAPIErrorResponse(c, http.StatusForbidden, "Machine is not owned by org's Infrastructure Provider", nil)
	}

	stc, err := h.scp.GetClientByID(machine.SiteID)
	if err != nil {
		return cutil.NewAPIErrorResponse(c, http.StatusInternalServerError, "Failed to retrieve client for Site", nil)
	}
	coreID := machine.ID
	if machine.ControllerMachineID != "" {
		coreID = machine.ControllerMachineID
	}
	req := &corev1.MachineStateHistoriesRequest{MachineIds: []*corev1.MachineId{{Id: coreID}}}
	var resp corev1.MachineStateHistories
	if apiErr := common.ExecuteCoreGRPC(ctx, stc, corev1.Forge_FindMachineStateHistories_FullMethodName, req, &resp, machine.SiteID.String()); apiErr != nil {
		logger.Warn().Str("Error", apiErr.Message).Msg("Core FindMachineStateHistories failed")
		return cutil.NewAPIErrorResponse(c, apiErr.Code, apiErr.Message, apiErr.Data)
	}

	events := []APIMachineStateEvent{}
	for _, e := range resp.GetHistories()[coreID].GetRecords() {
		t := e.GetTime().AsTime()
		if t.Before(since) {
			continue
		}
		events = append(events, APIMachineStateEvent{State: e.GetEvent(), StateVersion: e.GetVersion(), Created: t})
	}
	return c.JSON(http.StatusOK, events)
}
