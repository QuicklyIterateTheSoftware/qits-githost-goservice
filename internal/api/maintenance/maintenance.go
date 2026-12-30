// Package maintenance exposes the service's maintenance endpoints:
//
//	GET    /githost/api/maintenance/repack-pause           whether repacks are paused or running
//	POST   /githost/api/maintenance/repack-pause           acquire a short-lived repack-pause lease
//	DELETE /githost/api/maintenance/repack-pause/{leaseId} release an active repack-pause lease
package maintenance

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	maint "qits.wohlben.eu/qits-githost-goservice/internal/maintenance"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
)

const (
	maxBody         = 4 << 10
	maxReasonLength = 256
)

type api struct {
	d     *app.Deps
	pause *maint.PauseManager
}

// Register adds the maintenance routes. Only qits:system (always admitted by
// access.Require) and qits:admin may call them.
func Register(mux app.Mux, d *app.Deps) {
	pause := d.RepackPause
	if pause == nil {
		pause = &maint.PauseManager{Log: d.Log}
	}
	a := &api{d: d, pause: pause}
	admins := []string{access.AdminRole}
	apigen.RegisterMaintenanceResource(mux, a, d.Gate(map[apicall.Operation][]string{
		apigen.OpGetRepackPause:     admins,
		apigen.OpAcquireRepackPause: admins,
		apigen.OpReleaseRepackPause: admins,
	}), d.Failed)
}

func (a *api) status(ctx context.Context, _ apigen.GetRepackPauseCall) (none apigen.GetRepackPauseAnswer, _ error) {
	st, err := a.pause.Status(ctx)
	if err != nil {
		a.d.LogFailure(ctx, "repack pause: could not check the repack lock", err)
		return none, app.Refuse(http.StatusInternalServerError, "database", "The repack lock state could not be checked.")
	}
	out := apigen.RepackPauseStatus{
		Paused:       st.Paused,
		RepackActive: st.RepackActive,
	}
	if st.Lease != nil {
		l := toLease(*st.Lease)
		out.Lease = &l
	}
	return apigen.GetRepackPause200(out), nil
}

func (a *api) acquire(ctx context.Context, call apigen.AcquireRepackPauseCall) (none apigen.AcquireRepackPauseAnswer, _ error) {
	req, err := call.Body(maxBody)
	if err != nil {
		return none, app.BadRequest("the body must be a JSON object with optional ttlSeconds, waitSeconds, and reason")
	}

	ttl := maint.DefaultPauseTTL
	wait := maint.DefaultPauseWait
	var reason string
	if req != nil {
		if req.TTLSeconds != nil {
			s := *req.TTLSeconds
			if s < int64(maint.MinPauseTTL/time.Second) || s > int64(maint.MaxPauseTTL/time.Second) {
				return none, app.BadRequest(fmt.Sprintf("ttlSeconds must be between %d and %d",
					int64(maint.MinPauseTTL/time.Second), int64(maint.MaxPauseTTL/time.Second)))
			}
			ttl = time.Duration(s) * time.Second
		}
		if req.WaitSeconds != nil {
			s := *req.WaitSeconds
			if s < 0 || s > int64(maint.MaxPauseWait/time.Second) {
				return none, app.BadRequest(fmt.Sprintf("waitSeconds must be between 0 and %d",
					int64(maint.MaxPauseWait/time.Second)))
			}
			wait = time.Duration(s) * time.Second
		}
		reason = strings.TrimSpace(req.Reason)
		if len(reason) > maxReasonLength {
			return none, app.BadRequest(fmt.Sprintf("reason must be at most %d characters", maxReasonLength))
		}
	}

	lease, err := a.pause.Acquire(ctx, ttl, wait, reason)
	switch {
	case errors.Is(err, maint.ErrPauseHeld):
		return none, app.Refuse(http.StatusConflict, "repack-pause-held", err.Error())
	case errors.Is(err, maint.ErrRepackInProgress):
		return none, app.Refuse(http.StatusConflict, "repack-in-progress", "a background repack is currently running; retry shortly")
	case err != nil:
		a.d.LogFailure(ctx, "repack pause: could not acquire the repack lock", err)
		return none, app.Refuse(http.StatusInternalServerError, "database", "The repack lock could not be acquired.")
	}
	return apigen.AcquireRepackPause201(toLease(lease)), nil
}

func (a *api) release(_ context.Context, call apigen.ReleaseRepackPauseCall) (none apigen.ReleaseRepackPauseAnswer, _ error) {
	leaseID := strings.TrimSpace(call.LeaseID())
	if _, err := a.pause.Release(leaseID); errors.Is(err, maint.ErrLeaseNotFound) {
		return none, app.Refuse(http.StatusNotFound, "no-such-lease", "a different repack-pause lease is currently active")
	}
	return apigen.ReleaseRepackPause204(), nil
}

func toLease(l maint.PauseLease) apigen.RepackPauseLease {
	return apigen.RepackPauseLease{
		LeaseID:    l.LeaseID,
		AcquiredAt: l.AcquiredAt,
		ExpiresAt:  l.ExpiresAt,
		TTLSeconds: int64(l.TTL / time.Second),
		Reason:     l.Reason,
	}
}
