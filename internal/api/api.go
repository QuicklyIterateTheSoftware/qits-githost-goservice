// Package api lists the REST route groups under /githost/api. Each group is
// its own package and registers its routes on the service's mux.
package api

import (
	"qits.wohlben.eu/qits-githost-goservice/internal/api/archives"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/backups"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/browse"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/catalog"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/gc"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/maintenance"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/records"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/refs"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
)

// Routes are every REST route group, in registration order.
var Routes = []server.Routes{
	browse.Register,
	refs.Register,
	records.Register,
	catalog.Register,
	backups.Register,
	archives.Register,
	gc.Register,
	maintenance.Register,
}
