// Package gc is the githost as the collector of release tags nothing keeps
// (qits-3386, epic qits-3368): qits-projects' POST /gc/tags, moved here.
//
//	POST /githost/api/gc/tags             judge every release tag; delete, unless a dry run, the ones nothing keeps
//	POST /githost/api/gc/baseline-pins    the test baselines the kept releases and the branches name (qits-5380)
//
// Only tag refs are deleted, here and on the backup twins; the object store
// is never collected (owner rule).
package gc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/tagsgc"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
)

// maxBody caps a request body: the pin sources' answers.
const maxBody = 4 << 20

// PinSources are the answers a collection must be handed, each the whole
// answer of its source (qits-projects' GcController.PIN_SOURCES).
var PinSources = []string{"deployments", "dependencies", "workspaceLaunches", "projectLaunches"}

// RetiredPinSources were pin sources once and are no longer required: qits-ci
// and its daemon are retired (qits-3382, qits-3878). An absent one is empty;
// one an older caller still sends must be an object or an array, and the
// versions in it are still pinned.
var RetiredPinSources = []string{"ciDaemon"}

type api struct {
	d         *app.Deps
	collector *tagsgc.Collector
}

// Register adds the routes. The roles are those of qits-projects' route
// (qits:admin, qits:admin-agent, qits:system).
func Register(mux app.Mux, d *app.Deps) {
	a := &api{d: d, collector: &tagsgc.Collector{
		Rows: &repositories.Rows{DB: d.DB, PublicURL: d.Config.PublicURL}, Repos: d.Repos, Git: d.Forge,
		Backups: d.Backups, Announcer: d.Announcer, KeepNewest: d.Config.TagGC.KeepNewest, MinAge: d.Config.TagGC.MinAge,
		Log: d.Log,
	}}
	collectors := []string{access.AdminRole, access.AdminAgentRole}
	apigen.RegisterGcResource(mux, a, d.Gate(map[apicall.Operation][]string{apigen.OpCollectTags: collectors, apigen.OpListBaselinePins: collectors}), d.Failed)
}

func (a *api) tags(ctx context.Context, call apigen.CollectTagsCall) (none apigen.CollectTagsAnswer, _ error) {
	req, err := call.Body(maxBody)
	pinned, err := asked(req.Pins, err, "The body is not a JSON object with dryRun and pins.", tagsgc.PinnedVersions)
	if err != nil {
		return none, err
	}
	dryRun := req.DryRun == nil || *req.DryRun
	rep, err := a.collector.Collect(ctx, pinned, dryRun)
	if err != nil {
		a.d.LogFailure(ctx, "tag collection: the repositories could not be listed", err)
		return none, app.Refuse(http.StatusInternalServerError, "database", "The repositories could not be listed.")
	}
	return apigen.CollectTags200(rep), nil
}

func (a *api) baselines(ctx context.Context, call apigen.ListBaselinePinsCall) (none apigen.ListBaselinePinsAnswer, _ error) {
	req, err := call.Body(maxBody)
	pinned, err := asked(req.Pins, err, "The body is not a JSON object with pins.", tagsgc.BaselineVersions)
	if err != nil {
		return none, err
	}
	pins, err := a.collector.Baselines(ctx, pinned)
	var unread *tagsgc.UnreadError
	switch {
	case errors.As(err, &unread):
		a.d.LogFailure(ctx, "baseline pins: not every reference could be read", err)
		return none, app.Refuse(http.StatusInternalServerError, "baselines-unreadable", unread.Detail())
	case err != nil:
		a.d.LogFailure(ctx, "baseline pins: the repositories could not be listed", err)
		return none, app.Refuse(http.StatusInternalServerError, "database", "The repositories could not be listed.")
	}
	return apigen.ListBaselinePins200(pins), nil
}

// asked are the release versions a body's pins name, or its refusal. err is
// that of reading the body, form what the body should have been, versions how
// the pins are read.
func asked(raw json.RawMessage, err error, form string, versions func(any) map[string]bool) (map[string]bool, error) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return nil, app.Refuse(http.StatusRequestEntityTooLarge, "too-large", "The body is larger than 4 MiB.")
	case err != nil:
		return nil, app.BadRequest(form)
	}
	var pins map[string]json.RawMessage
	if raw != nil {
		if err := json.Unmarshal(raw, &pins); err != nil {
			return nil, app.BadRequest(form)
		}
	}
	sources, detail := pinSources(pins)
	if detail != "" {
		return nil, app.Refuse(http.StatusBadRequest, "bad-pins", detail)
	}
	return versions(sources), nil
}

// pinSources are the answers of the pin sources; the detail says which source is missing or not an object or array.
func pinSources(pins map[string]json.RawMessage) (map[string]any, string) {
	if pins == nil {
		return nil, "pins is required: an object embedding the pin sources [" + strings.Join(PinSources, ", ") + "]"
	}
	sources := map[string]any{}
	for _, name := range PinSources {
		v, ok := answer(pins[name])
		if !ok {
			return nil, "pins." + name + " is required and must be the source's answer, an object or an array; nothing was judged"
		}
		sources[name] = v
	}
	for _, name := range RetiredPinSources {
		raw, sent := pins[name]
		if !sent || string(raw) == "null" {
			continue
		}
		v, ok := answer(raw)
		if !ok {
			return nil, "pins." + name + " is no longer required, but when sent must be an object or an array; nothing was judged"
		}
		sources[name] = v
	}
	return sources, ""
}

// answer is a source's answer when it is an object or an array.
func answer(raw json.RawMessage) (any, bool) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false
	}
	switch v.(type) {
	case map[string]any, []any:
		return v, true
	}
	return nil, false
}
