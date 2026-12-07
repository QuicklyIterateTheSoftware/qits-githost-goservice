package contracts

import (
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/loc"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-integrations-golib/entitydocs"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

// entityDocs are this service's entity docs in @contracts/<application>, as
// the Java githost publishes its own: the ER diagram of its database and the
// entity exposure map, from the migrations and the sqlc models. The markings
// follow the Java githost's EntityExposureTest.
var entityDocs = entitydocs.Options{
	Units: []entitydocs.Unit{{Name: "githost", Schema: "migrations"}},
	Tables: map[string]entitydocs.Marking{
		"project":         entitydocs.Projection("qits-projects:Project"),
		"repository_name": entitydocs.Projection("qits-projects:RepositoryName"),
		"repository_names_revision": entitydocs.Technical("Revision and lock row ordering qits-projects' " +
			"name-set writes so a stale or duplicated PUT changes nothing; sync bookkeeping, not product data"),
		"repository_loc":          entitydocs.Domain("getLoc", "listLoc").Through(loc.Summary{}),
		"repository_protection":   entitydocs.Domain("listRepositories"),
		"repository_backup_reset": entitydocs.Technical("Backup twin resets; the APIs that hand them out come with qits-3386's backup APIs"),
		"repository": entitydocs.Domain("listRepositoryRecords", "getRepositoryRecord",
			"listProjectRepositoryRecords", "resolveRepositoryRecordName").Through(repositories.Repository{}),
	},
}

// TestEntityDiagram keeps docs/database/githost.md current. The
// entity-diagram automation runs it with QITS_GOLDEN_UPDATE=true.
func TestEntityDiagram(t *testing.T) {
	o := entityDocs
	o.DSN = pgtest.DSN(t)
	entitydocs.CheckDiagrams(t, o)
}

// TestEntityExposure keeps docs/entities.json current and every table
// marked. The entity-exposure automation runs it with QITS_GOLDEN_UPDATE=true.
func TestEntityExposure(t *testing.T) {
	o := entityDocs
	o.DSN = pgtest.DSN(t)
	entitydocs.CheckExposure(t, o)
}
