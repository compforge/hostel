package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	apiview "github.com/qiankunli/hostel/internal/api/apiv1/view"
	bed "github.com/qiankunli/hostel/internal/bed/manager"
	"github.com/qiankunli/hostel/internal/bed/network"
	"github.com/qiankunli/hostel/internal/tracing"
)

// Network health is an observation. Reading it must not acquire an operation
// or refresh the Bed's retention clock.
func (s *Handler) networkHealth(c *gin.Context) {
	b, ok := s.mgr.Get(c.Param("bedId"))
	if !ok {
		respondError(c, http.StatusNotFound, apiview.ErrBedInvalid, "bed not found")
		return
	}
	c.JSON(http.StatusOK, b.Bed.Status().Network.Egress.EgressSummary)
}

func (s *Handler) networkPolicy(c *gin.Context) {
	b, ok := s.mgr.Get(c.Param("bedId"))
	if !ok {
		respondError(c, http.StatusNotFound, apiview.ErrBedInvalid, "bed not found")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), bed.DefaultOperationTimeout)
	defer cancel()
	finish, err := s.mgr.BeginOperation(b, bed.OpControl, bed.DefaultOperationTimeout)
	if err != nil {
		respondBedError(c, err)
		return
	}
	defer finish()
	var mutation network.PolicyMutation
	if c.Request.Method != http.MethodGet {
		raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
		if err != nil {
			var size *http.MaxBytesError
			status := http.StatusBadRequest
			if errors.As(err, &size) {
				status = http.StatusRequestEntityTooLarge
			}
			respondError(c, status, apiview.ErrInvalidRequest, "invalid network policy body")
			return
		}
		switch c.Request.Method {
		case http.MethodPost, http.MethodPut:
			mutation.Replace = &network.Policy{DefaultAction: "deny"}
			if strings.TrimSpace(string(raw)) != "" {
				err = json.Unmarshal(raw, mutation.Replace)
			}
		case http.MethodPatch:
			err = json.Unmarshal(raw, &mutation.Merge)
			if err == nil && len(mutation.Merge) == 0 {
				err = network.ErrInvalidPolicy
			}
		case http.MethodDelete:
			err = json.Unmarshal(raw, &mutation.Remove)
			if err == nil && len(mutation.Remove) == 0 {
				err = network.ErrInvalidPolicy
			}
		}
		if err != nil {
			respondError(c, http.StatusBadRequest, apiview.ErrInvalidRequest, "invalid network policy body")
			return
		}
	}
	status, err := s.mgr.NetworkPolicy(ctx, b, mutation)
	if err != nil {
		switch {
		case errors.Is(err, network.ErrUnavailable):
			respondFailure(c, http.StatusServiceUnavailable, apiview.ErrServiceUnavailable, "bed network policy is unavailable", err)
		case errors.Is(err, network.ErrInvalidPolicy):
			respondFailure(c, http.StatusBadRequest, apiview.ErrInvalidRequest, err.Error(), err)
		default:
			tracing.InfoContext(ctx, "network policy update failed", "bed", b.Name, "error", err)
			respondFailure(c, http.StatusInternalServerError, apiview.ErrRuntimeError, "network policy update failed", err)
		}
		return
	}
	if c.Request.Method != http.MethodGet {
		tracing.InfoContext(ctx, "network policy evaluated", "bed", b.Name, "state", status.State, "backend", status.Backend)
	}
	c.JSON(http.StatusOK, status)
}
