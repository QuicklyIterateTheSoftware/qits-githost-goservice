// Package gc is the githost as the collector of release tags nothing keeps
// (qits-3386, epic qits-3368): qits-projects' POST /gc/tags, moved here.
//
//	POST /githost/api/gc/tags    judge every release tag; delete, unless a dry run, the ones nothing keeps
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

// Register adds the route. The roles are qits-projects' route's
// (qits:admin, qits:admin-agent, qits:system).
func Register(mux app.Mux, d *app.Deps) {
	a := &api{d: d, collector: &tagsgc.Collector{
		Rows: &repositories.Rows{DB: d.DB, PublicURL: d.Config.PublicURL}, Repos: d.Repos, Git: d.Forge,
		Backups: d.Backups, Announcer: d.Announcer, KeepNewest: d.Config.TagGC.KeepNewest, MinAge: d.Config.TagGC.MinAge,
		Log: d.Log,
	}}
	apigen.RegisterGcResource(mux, a, d.Gate(map[apicall.Operation][]string{apigen.OpCollectTags: {access.AdminRole, access.AdminAgentRole}}), d.Failed)
}

func (a *api) tags(ctx context.Context, call apigen.CollectTagsCall) (none apigen.CollectTagsAnswer, _ error) {
	const form = "The body is not a JSON object with dryRun and pins."
	req, err := call.Body(maxBody)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return none, app.Refuse(http.StatusRequestEntityTooLarge, "too-large", "The body is larger than 4 MiB.")
	case err != nil:
		return none, app.BadRequest(form)
	}
	var pins map[string]json.RawMessage
	if req.Pins != nil {
		if err := json.Unmarshal(req.Pins, &pins); err != nil {
			return none, app.BadRequest(form)
		}
	}
	pinned, detail := pinnedVersions(pins)
	if detail != "" {
		return none, app.Refuse(http.StatusBadRequest, "bad-pins", detail)
	}
	dryRun := req.DryRun == nil || *req.DryRun
	rep, err := a.collector.Collect(ctx, pinned, dryRun)
	if err != nil {
		a.d.LogFailure(ctx, "tag collection: the repositories could not be listed", err)
		return none, app.Refuse(http.StatusInternalServerError, "database", "The repositories could not be listed.")
	}
	return apigen.CollectTags200(rep), nil
}

// pinnedVersions are the release versions the pin sources name; the detail
// says which source is missing or not an object or array.
func pinnedVersions(pins map[string]json.RawMessage) (map[string]bool, string) {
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
	return tagsgc.PinnedVersions(sources), ""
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
