// Package gc is the githost as the collector of release tags nothing keeps
// (qits-3386, epic qits-3368): qits-projects' POST /gc/tags, moved here.
//
//	POST /githost/api/gc/tags    judge every release tag; delete, unless a dry run, the ones nothing keeps
//
// Only tag refs are deleted, here and on the backup twins; the object store
// is never collected (owner rule). Until the cutover (qits-3388)
// qits-projects owns the repositories: while the follow runs
// (QITS_GITHOST_FOLLOW_ENABLED=true) only a dry run answers; a collection
// that would delete answers 409 and does nothing.
package gc

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/tagsgc"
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

// FollowsDetail is the 409's detail while the follow runs.
const FollowsDetail = "qits-projects still owns repositories; the githost follows it, so only a dry run may run"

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
		Paused: func() bool { return d.Config.Follow.Enabled }, Log: d.Log,
	}}
	mux.Handle("POST /githost/api/gc/tags", d.Auth.Require(access.AdminRole, access.AdminAgentRole)(http.HandlerFunc(a.tags)))
}

type errorBody struct {
	Error  string `json:"error"`
	Detail string `json:"detail,omitempty"`
}

func fail(w http.ResponseWriter, status int, code, detail string) {
	app.JSON(w, status, errorBody{code, detail})
}

// request is the body: dryRun is true unless the caller says false.
type request struct {
	DryRun *bool                      `json:"dryRun"`
	Pins   map[string]json.RawMessage `json:"pins"`
}

func (a *api) tags(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		fail(w, http.StatusRequestEntityTooLarge, "too-large", "The body is larger than 4 MiB.")
		return
	}
	if err != nil {
		fail(w, http.StatusBadRequest, "bad-request", "The body could not be read.")
		return
	}
	var req request
	if err := json.Unmarshal(raw, &req); err != nil {
		fail(w, http.StatusBadRequest, "bad-request", "The body is not a JSON object with dryRun and pins.")
		return
	}
	pinned, detail := pinnedVersions(req.Pins)
	if detail != "" {
		fail(w, http.StatusBadRequest, "bad-pins", detail)
		return
	}
	dryRun := req.DryRun == nil || *req.DryRun
	rep, err := a.collector.Collect(r.Context(), pinned, dryRun)
	if errors.Is(err, tagsgc.ErrPaused) {
		fail(w, http.StatusConflict, "githost-follows", FollowsDetail)
		return
	}
	if err != nil {
		a.d.Log.Error("tag collection: the repositories could not be listed", "err", err)
		fail(w, http.StatusInternalServerError, "database", "The repositories could not be listed.")
		return
	}
	app.JSON(w, http.StatusOK, rep)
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
