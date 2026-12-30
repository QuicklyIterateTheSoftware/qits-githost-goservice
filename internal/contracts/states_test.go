package contracts_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/loc"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// The provider states, ported from the Java githost's contracts/ProviderStates:
// the same names, the same files, the same fixed commit identity, so the
// answers are the ones the consumers recorded against.

const (
	repoName      = "contract-service"
	sideBranch    = "maintenance/contract"
	foldBranch    = "feature/contract"
	releaseTag    = "2026.101.120000"
	deployments   = ".config/qits/deployments.yml"
	configuration = ".config/qits/configuration.yml"
	configDir     = ".config/qits"
	triggerPath   = ".config/qits/ci-event-upstream.yml"
	trigger       = "event: BuildSuccessful\nwhen:\n  - repoId: { exact: contract-upstream }\n    branch: { exact: main }\nsteps:\n  - image: qits/build-images/java-base:latest\n    script: ./bump.sh\n"
	imagePath     = "docs/screenshot.png"
	imageBase64   = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR42mPQqr8CAAJUAX5kvxnrAAAAAElFTkSuQmCC"
	absentSHA     = "0123456789abcdef0123456789abcdef01234567"
	submoduleSHA  = "89abcdef0123456789abcdef0123456789abcdef"
	submoduleName = "qits-ci-service"
	submodulePath = "components/qits-ci/" + submoduleName
	gitmodules    = "[submodule \"" + submoduleName + "\"]\n\tpath = " + submodulePath + "\n\turl = ../" + submoduleName + ".git\n"
)

var contentFiles = map[string]string{
	".config/qits/release.yml":     "archetype: java-service\n",
	".config/qits/deployments.yml": "services: {}\n",
	"pom.xml":                      "<project>\n  <version>1.0.0</version>\n</project>\n",
	"package.json":                 "{\n  \"name\": \"contract\",\n  \"version\": \"1.0.0\"\n}\n",
	"README.md":                    "# Contract repository\n",
}

var locFiles = map[string]string{
	"src/main/java/App.java":     "class App {\n  void run() {}\n}\n",
	"src/test/java/AppTest.java": "class AppTest {\n}\n",
	"web/app.ts":                 "export const a = 1;\nexport const b = 2;\nexport const c = 3;\nexport {};\n",
	"web/app.spec.ts":            "it('runs', () => {});\n",
	"README.md":                  "# Contract repository\n",
	"package.json":               "{\n  \"name\": \"contract\"\n}\n",
	"package-lock.json":          "{\n  \"lockfileVersion\": 3\n}\n",
	".gitattributes":             "web/api/** linguist-generated=true\n",
	"web/api/client.gen.ts":      "export const generated = 1;\n",
}

type params = map[string]any

type states struct {
	t   *testing.T
	env *testkit.Env
	// restore makes readable again what unreadable damaged.
	restore []func()
	// slug names the projects that a state gives none; "" is slug-<id>.
	slug string
}

func uuid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// The lines-of-code states' repository ids freeze to 00000000-0000-4000-8000-000000000002 and up
// (their params in golden-masters/index.json), the ids qits-projects' "a project with 3
// repositories" freezes its repositories to: a consumer shows both answers side by side and
// matches them by id, so the two recordings name the same repositories.
func (s *states) handlers() map[string]func() params {
	all := s.byID()
	maps.Copy(all, s.byName(all))
	return all
}

// The names of "a project with a wrapper repository", which the states asked for by name share:
// a consumer that shows two of them side by side matches them by project and name.
const (
	projectSlug   = "contract"
	oldRepository = "contract-old-service"
)

// byName are the states of the readable ids (qits-4945): a consumer asks for the project by its
// slug and for the repository by its name. Each sets up a state of byID, so both answers name
// the same things; its params add projectSlug and repoName. An operation has a state of its own
// for this, because a consumer finds a recording by state and operation.
func (s *states) byName(all map[string]func() params) map[string]func() params {
	out := map[string]func() params{
		// Its name alone does not say which repository is meant: its project's slug does.
		"two projects with a repository of the same name": func() params {
			a, b := sorted(uuid(), uuid())
			s.create(a)
			s.create(b)
			project, other := sorted(uuid(), uuid())
			s.rowOf(a, project, projectSlug, repoName)
			s.rowOf(b, other, "contract-other", repoName)
			return params{"repositoryId": a, "otherRepositoryId": b, "projectSlug": projectSlug, "otherProjectSlug": "contract-other", "repoName": repoName}
		},
	}
	for name, of := range map[string]string{
		"a project with a wrapper repository, asked for by its slug":             "a project with a wrapper repository",
		"a project with repository rows, asked for by its slug":                  "a project with repository rows",
		"a project with a frontend repository, asked for by its slug":            "a project with a frontend repository",
		"a project whose components back up to twins, asked for by its slug":     "a project whose components back up to twins",
		"a repository with a backup twin, asked for by its project's slug":       "a repository with a backup twin",
		"a wrapper repository moving a submodule, asked for by its name":         "a wrapper repository moving a submodule",
		"a repository with files on main, asked for by its name":                 "a repository with files on main",
		"a repository with an image on main, asked for by its name":              "a repository with an image on main",
		"a repository with a side branch, asked for by its name":                 "a repository with a side branch",
		"a repository with a branch off main, asked for by its name":             "a repository with a branch off main",
		"a repository with a branch to fold, asked for by its name":              "a repository with a branch to fold",
		"a repository with a branch to give up, asked for by its name":           "a repository with a branch to give up",
		"a repository with the release tag, asked for by its name":               "a repository with the release tag",
		"a repository whose main contains a commit, asked for by its name":       "a repository whose main contains a commit",
		"a repository with a pact file history, asked for by its name":           "a repository with a pact file history",
		"a repository with counted lines, asked for by its name":                 "a repository with counted lines",
		"a wrapper repository with a submodule, asked for by its project's slug": "a wrapper repository with a submodule",
	} {
		out[name] = func() params {
			s.slug = projectSlug
			defer func() { s.slug = "" }()
			p := all[of]()
			if p["projectId"] == nil && of != "a repository with counted lines" { // it has no name yet
				s.name(uuid(), p["repositoryId"].(string))
			}
			p["projectSlug"] = projectSlug
			switch of {
			case "a project with a wrapper repository":
				p["repoName"], p["undeclaredRepoName"] = submoduleName, oldRepository
			case "a project with a frontend repository", "a project whose components back up to twins":
			default:
				p["repoName"] = repoName
			}
			return p
		}
	}
	// The lines-of-code states with nameless repositories, with their names.
	for name, of := range map[string]struct {
		state string
		named map[string]string // the param with the id, the name
	}{
		"a named repository not counted yet":            {"a repository not counted yet", map[string]string{"repositoryId": submoduleName}},
		"a named repository with no commit":             {"a repository with no commit", map[string]string{"repositoryId": submoduleName}},
		"a named repository counted at an older commit": {"a repository counted at an older commit", map[string]string{"repositoryId": submoduleName}},
		"two named repositories, one counted":           {"two repositories, one counted", map[string]string{"countedRepositoryId": submoduleName, "pendingRepositoryId": oldRepository}},
		"two named repositories, one counted and one unreadable": {"two repositories, one counted and one unreadable",
			map[string]string{"countedRepositoryId": submoduleName, "unreadableRepositoryId": oldRepository}},
	} {
		out[name] = func() params {
			p, project := all[of.state](), uuid()
			for param, name := range of.named {
				s.rowOf(p[param].(string), project, projectSlug, name)
			}
			p["projectSlug"] = projectSlug
			return p
		}
	}
	return out
}

// rowOf writes the row of a service named name.
func (s *states) rowOf(id, project, slug, name string) {
	if _, err := s.rows().Upsert(context.Background(), id, repositories.Input{ProjectID: project, ProjectSlug: slug,
		Name: ptr(name), MainBranch: ptr("main"), Archetype: ptr("SERVICE"), Names: []string{name}, NamesRevision: 1}); err != nil {
		s.t.Fatal(err)
	}
}

func (s *states) slugOf(project string) string {
	if s.slug != "" {
		return s.slug
	}
	return "slug-" + project
}

// byID are the states a consumer asks by id in, and those of neither.
func (s *states) byID() map[string]func() params {
	return map[string]func() params{
		"no repack pause is active": func() params {
			return params{}
		},
		"repacks are paused": func() params {
			lease, err := s.env.Deps.RepackPause.Acquire(context.Background(), 10*time.Minute, 0, "backup")
			if err != nil {
				s.t.Fatal(err)
			}
			return params{"leaseId": lease.LeaseID}
		},
		"a repository with counted lines": func() params {
			id := uuid()
			s.count(id, s.seed(id))
			s.row(id, uuid(), true)
			return params{"repositoryId": id, "projectSlug": projectSlug}
		},
		"a repository not counted yet": func() params {
			id := uuid()
			s.seed(id)
			return params{"repositoryId": id}
		},
		"a repository with no commit": func() params {
			id := uuid()
			s.create(id)
			return params{"repositoryId": id}
		},
		"no repository with the given id": func() params {
			return params{"repositoryId": uuid(), "rev": "main", "path": ".config/qits/release.yml"}
		},
		// The project has a repository of another name. A new installation makes a repository
		// when the lookup by its name answers no-such-repository (qits-4955).
		"no repository with the given name": func() params {
			id, project := uuid(), uuid()
			s.create(id)
			s.rowOf(id, project, projectSlug, repoName)
			return params{"projectId": project, "projectSlug": projectSlug, "repoName": "contract-absent-service"}
		},
		"no project with the given id": func() params {
			return params{"projectId": uuid()}
		},
		"two repositories, one counted": func() params {
			a, b := sorted(uuid(), uuid())
			s.count(a, s.seed(a))
			s.seed(b)
			return params{"countedRepositoryId": a, "pendingRepositoryId": b}
		},
		// The unreadable one has a commit nobody counted, so it has no stored count.
		"two repositories, one counted and one unreadable": func() params {
			a, b := sorted(uuid(), uuid())
			s.count(a, s.seed(a))
			s.seed(b)
			s.unreadable(b)
			return params{"countedRepositoryId": a, "unreadableRepositoryId": b}
		},
		"a repository counted at an older commit": func() params {
			id := uuid()
			first := s.seed(id)
			s.count(id, first)
			repo := testkit.Repo(s.t, s.env.Deps.Repos, id)
			next := testkit.Commit(s.t, repo, first, testkit.Text(map[string]string{"web/more.ts": "export const d = 4;\n"}), nil,
				"feat(contract-1): one more line nobody counted yet\n")
			testkit.SetRef(s.t, repo, "refs/heads/main", next)
			return params{"repositoryId": id}
		},
		"a repository exists": func() params {
			id := uuid()
			s.create(id)
			return params{"repositoryId": id}
		},
		"two repositories": func() params {
			a, b := sorted(uuid(), uuid())
			s.create(a)
			s.create(b)
			return params{"firstRepositoryId": a, "secondRepositoryId": b}
		},
		// The ids freeze as those of "two repositories", so a consumer can swap the two answers.
		"two repositories, one unreadable": func() params {
			a, b := sorted(uuid(), uuid())
			s.create(a)
			s.create(b)
			s.unreadable(a)
			return params{"unreadableRepositoryId": a, "readableRepositoryId": b}
		},
		"a repository with files on main": func() params {
			n := s.named(contentFiles, true)
			return n.with(params{"rev": "main", "sha": n.commit, "path": ".config/qits/release.yml", "directory": ".config/qits"})
		},
		"a repository missing the requested path": func() params {
			n := s.named(contentFiles, true)
			return n.with(params{"rev": "main", "path": ".config/qits/absent.yml", "directory": ".config/absent"})
		},
		"a repository missing the requested commit": func() params {
			n := s.named(contentFiles, true)
			return n.with(params{"sha": absentSHA, "path": ".config/qits/release.yml"})
		},
		"a wrapper repository with a submodule": func() params {
			id, project := uuid(), uuid()
			s.create(id)
			repo := testkit.Repo(s.t, s.env.Deps.Repos, id)
			c := testkit.Commit(s.t, repo, "", testkit.Text(map[string]string{
				".gitmodules": gitmodules,
			}), map[string]string{submodulePath: submoduleSHA}, "feat(contract-1): pin the submodule\n")
			testkit.SetRef(s.t, repo, "refs/heads/main", c)
			s.name(project, id)
			return params{"repositoryId": id, "projectId": project, "repoName": repoName, "rev": "main",
				"directory": "components/qits-ci", "submodule": "qits-ci-service"}
		},
		"a repository whose main contains a commit": func() params {
			n := s.named(contentFiles, true)
			repo := testkit.Repo(s.t, s.env.Deps.Repos, n.id)
			next := testkit.Commit(s.t, repo, n.commit, testkit.Text(map[string]string{"README.md": "# Contract repository\n\nOne more line.\n"}), nil,
				"docs(contract-1): one more line\n")
			testkit.SetRef(s.t, repo, "refs/heads/main", next)
			return n.with(params{"commit": n.commit, "in": "main"})
		},
		// A writer read main at sha, and main moved on since: a commit expecting
		// sha answers 409 ref-moved (qits-3585).
		"a repository whose main moved on": func() params {
			n := s.named(contentFiles, true)
			repo := testkit.Repo(s.t, s.env.Deps.Repos, n.id)
			next := testkit.Commit(s.t, repo, n.commit, testkit.Text(map[string]string{"README.md": "# Contract repository\n\nAnother writer's line.\n"}), nil,
				"docs(contract-1): another writer's line\n")
			testkit.SetRef(s.t, repo, "refs/heads/main", next)
			return n.with(params{"sha": n.commit})
		},
		"a repository with a side branch": func() params {
			n := s.named(contentFiles, true)
			testkit.SetRef(s.t, testkit.Repo(s.t, s.env.Deps.Repos, n.id), "refs/heads/"+sideBranch, n.commit)
			return n.with(params{"branch": sideBranch})
		},
		// The caller read the branch at sha, and gives it up with keep=true (qits-5025).
		"a repository with a branch to give up": func() params {
			n := s.named(contentFiles, true)
			testkit.SetRef(s.t, testkit.Repo(s.t, s.env.Deps.Repos, n.id), "refs/heads/"+sideBranch, n.commit)
			return n.with(params{"branch": sideBranch, "sha": n.commit})
		},
		"a repository without the given branch": func() params {
			return s.named(contentFiles, true).with(params{"branch": sideBranch})
		},
		// The fold states hand over targetSha, where the target stands: a
		// merge sends it as expectedTargetSha (qits-3586).
		"a repository with a branch to fold": func() params {
			n := s.named(contentFiles, true)
			main := s.diverge(n,
				map[string]string{"pom.xml": "<project>\n  <version>1.0.1</version>\n</project>\n"},
				map[string]string{"pom.xml": "<project>\n  <version>1.1.0</version>\n</project>\n", "src/Feature.java": "class Feature {}\n"})
			return n.with(params{"target": "refs/heads/main", "source": foldBranch, "targetSha": main})
		},
		// A folder read the target at targetSha, and it moved on since: a
		// merge expecting targetSha answers 409 ref-moved (qits-3586).
		"a repository whose fold target moved on": func() params {
			n := s.named(contentFiles, true)
			main := s.diverge(n,
				map[string]string{"pom.xml": "<project>\n  <version>1.0.1</version>\n</project>\n"},
				map[string]string{"pom.xml": "<project>\n  <version>1.1.0</version>\n</project>\n", "src/Feature.java": "class Feature {}\n"})
			repo := testkit.Repo(s.t, s.env.Deps.Repos, n.id)
			next := testkit.Commit(s.t, repo, main, testkit.Text(map[string]string{"README.md": "# Contract repository\n\nAnother writer's line.\n"}), nil,
				"docs(contract-1): another writer's line\n")
			testkit.SetRef(s.t, repo, "refs/heads/main", next)
			return n.with(params{"target": "refs/heads/main", "source": foldBranch, "targetSha": main})
		},
		"a repository with a branch that conflicts with main": func() params {
			n := s.named(contentFiles, true)
			main := s.diverge(n,
				map[string]string{"README.md": "# The repository main describes\n"},
				map[string]string{"README.md": "# The repository the branch describes\n"})
			return n.with(params{"target": "refs/heads/main", "source": foldBranch, "targetSha": main})
		},
		"a repository without the branch to fold": func() params {
			n := s.named(contentFiles, true)
			return n.with(params{"target": "refs/heads/main", "source": foldBranch, "targetSha": n.commit})
		},
		"a repository with the release tag": func() params {
			n := s.named(contentFiles, true)
			testkit.SetRef(s.t, testkit.Repo(s.t, s.env.Deps.Repos, n.id), "refs/tags/"+releaseTag, n.commit)
			return n.with(params{"sha": n.commit})
		},
		"a repository declaring its deployments": func() params {
			return s.named(contentFiles, true).with(params{"rev": "main", "path": deployments})
		},
		"a repository declaring no deployments": func() params {
			files := maps.Clone(contentFiles)
			delete(files, deployments)
			return s.named(files, true).with(params{"rev": "main", "path": deployments})
		},
		"an unnamed repository declaring its deployments": func() params {
			return s.named(contentFiles, false).with(params{"rev": "main", "path": deployments})
		},
		"a repository declaring its configuration": func() params {
			files := maps.Clone(contentFiles)
			files[configuration] = "keys: {}\n"
			return s.named(files, true).with(params{"rev": "main", "path": configuration})
		},
		"a repository declaring no configuration": func() params {
			return s.named(contentFiles, true).with(params{"rev": "main", "path": configuration})
		},
		"a repository declaring an event trigger": func() params {
			files := maps.Clone(contentFiles)
			files[triggerPath] = trigger
			n := s.named(files, true)
			return n.with(params{"rev": "main", "sha": n.commit, "directory": configDir, "path": triggerPath, "body": trigger})
		},
		"a repository without a config directory": func() params {
			files := map[string]string{}
			for k, v := range contentFiles {
				if len(k) < len(configDir)+1 || k[:len(configDir)+1] != configDir+"/" {
					files[k] = v
				}
			}
			n := s.named(files, true)
			return n.with(params{"rev": "main", "sha": n.commit, "directory": configDir})
		},
		"a project with repository rows": func() params {
			project, first, second := uuid(), uuid(), uuid()
			if first > second {
				first, second = second, first
			}
			s.row(first, project, true)
			s.row(second, project, false)
			if err := s.rows().SetShortSlug(context.Background(), first, "ccons"); err != nil {
				s.t.Fatal(err)
			}
			return params{"projectId": project, "projectSlug": "contract", "repoName": repoName,
				"repositoryId": first, "secondRepositoryId": second}
		},
		// The backups (qits-3653): the wrapper declares two components, each
		// with a backup twin. qits-ci-service's last backup succeeded;
		// qits-release-service's failed after an earlier success, and the
		// twin misses the three commits main has since. The wrapper has no
		// twin and no backup.
		"a project whose components back up to twins": func() params {
			project, wrapperID, ciID, releaseID := uuid(), uuid(), uuid(), uuid()
			ci := s.seeded(ciID, "# CI\n")
			pushed := s.seeded(releaseID, "# Release\n")
			release := pushed
			repo := testkit.Repo(s.t, s.env.Deps.Repos, releaseID)
			for i := range 3 {
				release = testkit.Commit(s.t, repo, release, testkit.Text(map[string]string{"CHANGES.md": strings.Repeat("- change\n", i+1)}), nil,
					fmt.Sprintf("feat(contract-%d): change\n", i+1))
			}
			testkit.SetRef(s.t, repo, "refs/heads/main", release)
			const releasePath = "components/qits-release/qits-release-service"
			modules := gitmodules + "[submodule \"qits-release-service\"]\n\tpath = " + releasePath + "\n\turl = ../qits-release-service.git\n"
			s.create(wrapperID)
			w := testkit.Repo(s.t, s.env.Deps.Repos, wrapperID)
			wc := testkit.Commit(s.t, w, "", testkit.Text(map[string]string{".gitmodules": modules}),
				map[string]string{submodulePath: ci, releasePath: release}, "feat(contract-1): pin the components\n")
			testkit.SetRef(s.t, w, "refs/heads/main", wc)
			for _, r := range []struct{ id, name, archetype, component string }{
				{wrapperID, "contract-qits", "PROJECT", ""},
				{ciID, submoduleName, "SERVICE", "qits-ci"},
				{releaseID, "qits-release-service", "SERVICE", "qits-release"},
			} {
				in := repositories.Input{ProjectID: project, ProjectSlug: "contract", Name: ptr(r.name), MainBranch: ptr("main"),
					Archetype: ptr(r.archetype), Names: []string{r.name}, NamesRevision: 1}
				if r.component != "" {
					in.Component = ptr(r.component)
					in.BackupURL = ptr("https://forge.example.test/contract/" + r.name + ".git")
				}
				if _, err := s.rows().Upsert(context.Background(), r.id, in); err != nil {
					s.t.Fatal(err)
				}
			}
			s.backedUp(ciID, ci, "", 0)
			s.backedUp(releaseID, pushed, "UNREACHABLE", 3)
			return params{"projectId": project, "projectSlug": "contract", "wrapperRepositoryId": wrapperID,
				"repositoryId": ciID, "failedRepositoryId": releaseID}
		},
		// The githost as the writer of repository rows (qits-3385): project
		// contract's wrapper declares qits-ci-service; one row the wrapper
		// does not declare, and one bare with no row yet.
		"a project with a wrapper repository": func() params {
			project, wrapperID, ciID, oldID, adoptID := uuid(), uuid(), uuid(), uuid(), uuid()
			s.create(ciID)
			ci := testkit.Repo(s.t, s.env.Deps.Repos, ciID)
			c := testkit.Commit(s.t, ci, "", testkit.Text(map[string]string{"README.md": "# CI\n",
				".config/qits/repository.yml": "repository:\n  archetype: SERVICE\n"}), nil, "feat(contract-1): seed\n")
			testkit.SetRef(s.t, ci, "refs/heads/main", c)
			s.create(wrapperID)
			w := testkit.Repo(s.t, s.env.Deps.Repos, wrapperID)
			wc := testkit.Commit(s.t, w, "", testkit.Text(map[string]string{".gitmodules": gitmodules}), map[string]string{submodulePath: c},
				"feat(contract-1): pin the submodule\n")
			testkit.SetRef(s.t, w, "refs/heads/main", wc)
			s.create(oldID)
			s.create(adoptID)
			for _, r := range []struct{ id, name, archetype, component string }{
				{wrapperID, "contract-qits", "PROJECT", ""},
				{ciID, submoduleName, "SERVICE", "qits-ci"},
				{oldID, "contract-old-service", "SERVICE", "contract-old"},
			} {
				in := repositories.Input{ProjectID: project, ProjectSlug: "contract", Name: ptr(r.name), MainBranch: ptr("main"),
					Archetype: ptr(r.archetype), Names: []string{r.name}, NamesRevision: 1}
				if r.component != "" {
					in.Component = ptr(r.component)
				}
				if _, err := s.rows().Upsert(context.Background(), r.id, in); err != nil {
					s.t.Fatal(err)
				}
			}
			return params{"projectId": project, "projectSlug": "contract", "wrapperRepositoryId": wrapperID,
				"repositoryId": ciID, "undeclaredRepositoryId": oldID, "adoptRepositoryId": adoptID}
		},
		// Exists for qits-3753: the landing app's docs reader hands
		// @routes/contract-frontend off to the project's contract-frontend
		// repository, which the project's repository records must list.
		"a project with a frontend repository": func() params {
			project, wrapperID, frontendID := uuid(), uuid(), uuid()
			s.create(frontendID)
			fe := testkit.Repo(s.t, s.env.Deps.Repos, frontendID)
			c := testkit.Commit(s.t, fe, "", testkit.Text(map[string]string{"README.md": "# Frontend\n",
				".config/qits/repository.yml": "repository:\n  archetype: FRONTEND\n"}), nil, "feat(contract-1): seed\n")
			testkit.SetRef(s.t, fe, "refs/heads/main", c)
			const frontendPath = "components/contract/contract-frontend"
			modules := "[submodule \"contract-frontend\"]\n\tpath = " + frontendPath + "\n\turl = ../contract-frontend.git\n"
			s.create(wrapperID)
			w := testkit.Repo(s.t, s.env.Deps.Repos, wrapperID)
			wc := testkit.Commit(s.t, w, "", testkit.Text(map[string]string{".gitmodules": modules}), map[string]string{frontendPath: c},
				"feat(contract-1): pin the frontend\n")
			testkit.SetRef(s.t, w, "refs/heads/main", wc)
			for _, r := range []struct{ id, name, archetype, component string }{
				{wrapperID, "contract-qits", "PROJECT", ""},
				{frontendID, "contract-frontend", "FRONTEND", "contract"},
			} {
				in := repositories.Input{ProjectID: project, ProjectSlug: "contract", Name: ptr(r.name), MainBranch: ptr("main"),
					Archetype: ptr(r.archetype), Names: []string{r.name}, NamesRevision: 1}
				if r.component != "" {
					in.Component = ptr(r.component)
				}
				if _, err := s.rows().Upsert(context.Background(), r.id, in); err != nil {
					s.t.Fatal(err)
				}
			}
			return params{"projectId": project, "projectSlug": "contract", "wrapperRepositoryId": wrapperID, "repositoryId": frontendID}
		},
		// A project this host holds nothing of yet (qits-3387): its wrapper
		// is the first repository it gets.
		"a new project": func() params {
			return params{"projectId": uuid(), "projectSlug": "contract"}
		},
		// A person deletes a branch (qits-3387): a declared repository with
		// a side branch, and a qits-workspaces that holds no workspace on
		// it. Without one (the other states) the delete is refused.
		"a repository with a branch a person may delete": func() params {
			project, id := uuid(), uuid()
			s.create(id)
			r := testkit.Repo(s.t, s.env.Deps.Repos, id)
			c := testkit.Commit(s.t, r, "", testkit.Text(map[string]string{"README.md": "# Contract repository\n"}), nil, "feat(contract-1): seed\n")
			testkit.SetRef(s.t, r, "refs/heads/main", c)
			testkit.SetRef(s.t, r, "refs/heads/"+foldBranch, c)
			if _, err := s.rows().Upsert(context.Background(), id, repositories.Input{ProjectID: project, ProjectSlug: "contract",
				Name: ptr(repoName), MainBranch: ptr("main"), Archetype: ptr("SERVICE"), Names: []string{repoName}, NamesRevision: 1}); err != nil {
				s.t.Fatal(err)
			}
			s.env.Deps.Workspaces = noWorkspaces{}
			return params{"projectId": project, "repositoryId": id, "branch": foldBranch}
		},
		// The githost as the keeper of backup twins (qits-3386): a
		// repository whose twin url this host does not reach in the tests
		// (https), so the sync status says so without a network call.
		"a repository with a backup twin": func() params {
			project, id := uuid(), uuid()
			s.create(id)
			r := testkit.Repo(s.t, s.env.Deps.Repos, id)
			c := testkit.Commit(s.t, r, "", testkit.Text(map[string]string{"README.md": "# Contract repository\n"}), nil, "feat(contract-1): seed\n")
			testkit.SetRef(s.t, r, "refs/heads/main", c)
			if _, err := s.rows().Upsert(context.Background(), id, repositories.Input{ProjectID: project, ProjectSlug: "contract",
				Name: ptr(repoName), MainBranch: ptr("main"), Archetype: ptr("SERVICE"), Names: []string{repoName}, NamesRevision: 1,
				BackupURL: ptr("https://forge.example.test/contract/" + repoName + ".git")}); err != nil {
				s.t.Fatal(err)
			}
			return params{"projectId": project, "repositoryId": id}
		},
		// A twin on a stand-in forge whose main shares no history with
		// ours: what a reset is for. The forge is a local git http-backend
		// (testkit.StartForge) and the credential the one a sign-in stores.
		"a repository whose backup twin has other history": func() params {
			project, id := uuid(), uuid()
			forge := testkit.StartForge(s.t, "bot", "contract-forge-secret")
			twin := forge.Create(s.t, "contract/"+repoName+".git")
			other := forge.Repo(s.t, "contract/"+repoName+".git")
			testkit.SetRef(s.t, other, "refs/heads/main", testkit.Commit(s.t, other, "", testkit.Text(map[string]string{"README.md": "# Someone else\n"}),
				nil, "feat(contract-1): another history\n"))
			line := strings.Replace(forge.URL, "http://", "http://bot:contract-forge-secret@", 1) + "\n"
			if err := os.WriteFile(s.env.Deps.Config.CredentialsFile(), []byte(line), 0o600); err != nil {
				s.t.Fatal(err)
			}
			s.create(id)
			r := testkit.Repo(s.t, s.env.Deps.Repos, id)
			testkit.SetRef(s.t, r, "refs/heads/main", testkit.Commit(s.t, r, "", testkit.Text(map[string]string{"README.md": "# Contract repository\n"}),
				nil, "feat(contract-1): seed\n"))
			if _, err := s.rows().Upsert(context.Background(), id, repositories.Input{ProjectID: project, ProjectSlug: "contract",
				Name: ptr(repoName), MainBranch: ptr("main"), Archetype: ptr("SERVICE"), Names: []string{repoName}, NamesRevision: 1,
				BackupURL: &twin}); err != nil {
				s.t.Fatal(err)
			}
			return params{"projectId": project, "repositoryId": id}
		},
		// Where a project's wrapper is backed up (qits-5776): asked what would
		// be copied, given its address, asked where it is, and its copies ended.
		"a project whose wrapper can get a copy": func() params { return s.copyable(false) },
		"a project whose wrapper gets its copy":  func() params { return s.copyable(false) },
		"a project whose wrapper has a copy":     func() params { return s.copyable(true) },
		"a project whose wrapper loses its copy": func() params { return s.copyable(true) },
		// One repository archived in the catalog and one active: asked for
		// what it already is, each answers 200 unchanged without calling peer
		// services.
		"an archived repository and an active one": func() params {
			project := uuid()
			ids := map[string]string{}
			for _, r := range []struct {
				key, name string
				archived  bool
			}{
				{"archivedRepositoryId", "archived_contract-archived", true},
				{"activeRepositoryId", "contract-active", false},
			} {
				id := uuid()
				s.create(id)
				repo := testkit.Repo(s.t, s.env.Deps.Repos, id)
				testkit.SetRef(s.t, repo, "refs/heads/main", testkit.Commit(s.t, repo, "", testkit.Text(map[string]string{".config/qits/repository.yml": "repository:\n  archetype: SERVICE\n"}),
					nil, "feat(contract-1): seed\n"))
				if _, err := s.rows().Upsert(context.Background(), id, repositories.Input{ProjectID: project, ProjectSlug: "contract",
					Name: ptr(r.name), MainBranch: ptr("main"), Archetype: ptr("SERVICE"), Archived: r.archived, Names: []string{r.name}, NamesRevision: 1}); err != nil {
					s.t.Fatal(err)
				}
				ids[r.key] = id
			}
			return params{"projectId": project, "archivedRepositoryId": ids["archivedRepositoryId"], "activeRepositoryId": ids["activeRepositoryId"]}
		},
		// Seven release tags on main and one other tag: the oldest two are
		// the ones nothing keeps (the newest five stay).
		"a repository with release tags": func() params {
			project, id := uuid(), uuid()
			s.create(id)
			r := testkit.Repo(s.t, s.env.Deps.Repos, id)
			c := ""
			for i := 1; i <= 7; i++ {
				c = testkit.Commit(s.t, r, c, testkit.Text(map[string]string{"README.md": fmt.Sprintf("# Release %d\n", i)}), nil,
					fmt.Sprintf("feat(contract-1): release %d\n", i))
				testkit.SetRef(s.t, r, fmt.Sprintf("refs/tags/2026.10%d.120000", i), c)
			}
			testkit.SetRef(s.t, r, "refs/tags/v1.0.0", c)
			testkit.SetRef(s.t, r, "refs/heads/main", c)
			if _, err := s.rows().Upsert(context.Background(), id, repositories.Input{ProjectID: project, ProjectSlug: "contract",
				Name: ptr(repoName), MainBranch: ptr("main"), Archetype: ptr("SERVICE"), Names: []string{repoName}, NamesRevision: 1}); err != nil {
				s.t.Fatal(err)
			}
			return params{"projectId": project, "repositoryId": id}
		},
		// The baselines to keep (qits-5380): seven release tags on main and an
		// open branch, each with one reference. Releases 6 and 7 name the same
		// baseline, and nothing keeps releases 1 and 2.
		"a repository with test baselines": func() params {
			project, id := uuid(), uuid()
			s.create(id)
			r := testkit.Repo(s.t, s.env.Deps.Repos, id)
			commit := func(parent, baseline string) string {
				return testkit.Commit(s.t, r, parent, testkit.Text(map[string]string{
					".baselines/src/app/__screenshots__/page.png.ref": "sha256:" + strings.Repeat(baseline, 32) + " 10039\n",
				}), nil, "feat(contract-1): baseline "+baseline+"\n")
			}
			c := ""
			for i, baseline := range []string{"01", "02", "03", "04", "05", "06", "06"} {
				c = commit(c, baseline)
				testkit.SetRef(s.t, r, fmt.Sprintf("refs/tags/2026.10%d.120000", i+1), c)
			}
			testkit.SetRef(s.t, r, "refs/heads/main", c)
			testkit.SetRef(s.t, r, "refs/heads/external/contract-2", commit(c, "0b"))
			if _, err := s.rows().Upsert(context.Background(), id, repositories.Input{ProjectID: project, ProjectSlug: "contract",
				Name: ptr(repoName), MainBranch: ptr("main"), Archetype: ptr("SERVICE"), Names: []string{repoName}, NamesRevision: 1}); err != nil {
				s.t.Fatal(err)
			}
			return params{"projectId": project, "repositoryId": id}
		},
		"a repository row exists": func() params {
			project, id := uuid(), uuid()
			s.row(id, project, true)
			return params{"projectId": project, "repositoryId": id}
		},
		// The history reads (qits-3387): a branch two commits ahead of main
		// and one behind, the second commit in no accepted form.
		// A consumer's pact file that gained one operation per commit
		// (qits-3721): findIntroductions names the commit of each.
		"a repository with a pact file history": func() params {
			id := uuid()
			s.create(id)
			repo := testkit.Repo(s.t, s.env.Deps.Repos, id)
			root := testkit.Commit(s.t, repo, "", testkit.Text(map[string]string{"README.md": "# Contract app\n"}), nil, "feat(contract-1): seed\n")
			first := testkit.Commit(s.t, repo, root, testkit.Text(map[string]string{pactPath: pactFile("listThings")}), nil,
				"feat(contract-2): list the things\n")
			second := testkit.Commit(s.t, repo, first, testkit.Text(map[string]string{pactPath: pactFile("listThings", "getThing")}), nil,
				"feat(contract-3): show one thing\n")
			testkit.SetRef(s.t, repo, "refs/heads/main", second)
			return params{"repositoryId": id, "rev": "main", "path": pactPath}
		},
		"a repository with a branch off main": func() params {
			n := s.named(contentFiles, true)
			repo := testkit.Repo(s.t, s.env.Deps.Repos, n.id)
			main := testkit.Commit(s.t, repo, n.commit, testkit.Text(map[string]string{"README.md": "# Contract repository\n\nOn main.\n"}), nil,
				"fix(contract-1): main\n")
			first := testkit.Commit(s.t, repo, n.commit, testkit.Text(map[string]string{
				"pom.xml": "<project>\n  <version>1.1.0</version>\n</project>\n", "src/Feature.java": "class Feature {}\n",
			}), nil, "feat(contract-1): branch\n")
			second := testkit.Commit(s.t, repo, first, testkit.Text(map[string]string{"docs/notes.md": "# Notes\n"}), nil, "tidy up the notes\n")
			testkit.SetRef(s.t, repo, "refs/heads/main", main)
			testkit.SetRef(s.t, repo, "refs/heads/"+foldBranch, second)
			return n.with(params{"branch": foldBranch, "commit": first, "path": "pom.xml"})
		},
		// The readable ids: a repository by its name, a project by its slug.
		"a repository asked for by its name": func() params {
			n := s.named(contentFiles, false)
			s.row(n.id, n.project, true)
			return params{"repository": repoName, "project": "contract"}
		},
		// A wrapper whose commit moves a submodule from one release to the
		// next; the submodule is a repository of the same project.
		"a wrapper repository moving a submodule": func() params {
			project, wrapperID, subID := uuid(), uuid(), uuid()
			s.create(subID)
			sub := testkit.Repo(s.t, s.env.Deps.Repos, subID)
			s1 := testkit.Commit(s.t, sub, "", testkit.Text(map[string]string{"README.md": "# CI\n"}), nil, "feat(contract-1): one\n")
			s2 := testkit.Commit(s.t, sub, s1, testkit.Text(map[string]string{"README.md": "# CI\n\nTwo.\n", "src/Two.java": "class Two {}\n"}), nil,
				"feat(contract-2): two\n")
			testkit.SetRef(s.t, sub, "refs/heads/main", s2)
			if _, _, err := s.env.Deps.Names.Apply(context.Background(), subID, project, s.slugOf(project), []string{submoduleName}, 1); err != nil {
				s.t.Fatal(err)
			}
			s.create(wrapperID)
			wrapper := testkit.Repo(s.t, s.env.Deps.Repos, wrapperID)
			w1 := testkit.Commit(s.t, wrapper, "", testkit.Text(map[string]string{".gitmodules": gitmodules}), map[string]string{submodulePath: s1},
				"feat(contract-1): pin the submodule\n")
			w2 := testkit.Commit(s.t, wrapper, w1, nil, map[string]string{submodulePath: s2}, "feat(contract-2): move the submodule\n")
			testkit.SetRef(s.t, wrapper, "refs/heads/main", w2)
			s.name(project, wrapperID)
			return named{wrapperID, project, w2}.with(params{"commit": w2, "parent": w1, "path": submodulePath,
				"file": "README.md", "submoduleRepositoryId": subID})
		},
		"a repository with an image on main": func() params {
			files := testkit.Text(contentFiles)
			png, _ := base64.StdEncoding.DecodeString(imageBase64)
			files[imagePath] = png
			id, project := uuid(), uuid()
			s.create(id)
			repo := testkit.Repo(s.t, s.env.Deps.Repos, id)
			c := testkit.Commit(s.t, repo, "", files, nil, "docs(contract-1): add the screenshot\n")
			testkit.SetRef(s.t, repo, "refs/heads/main", c)
			s.name(project, id)
			return named{id, project, c}.with(params{"rev": "main", "sha": c, "path": imagePath, "body": imageBase64})
		},
	}
}

func sorted(a, b string) (string, string) {
	if a > b {
		return b, a
	}
	return a, b
}

type named struct{ id, project, commit string }

func (n named) with(more params) params {
	out := params{"repositoryId": n.id, "projectId": n.project, "repoName": repoName}
	maps.Copy(out, more)
	return out
}

func (s *states) create(id string) {
	if _, err := s.env.Deps.Repos.Create(context.Background(), id, "main"); err != nil {
		s.t.Fatal(err)
	}
}

// unreadable damages the directory of repository id until the next reset.
func (s *states) unreadable(id string) {
	s.restore = append(s.restore, testkit.Unreadable(s.t, s.env.Deps.Repos, id))
}

func (s *states) name(project, id string) {
	if _, _, err := s.env.Deps.Names.Apply(context.Background(), id, project, s.slugOf(project), []string{repoName}, 1); err != nil {
		s.t.Fatal(err)
	}
}

func (s *states) rows() *repositories.Rows {
	return &repositories.Rows{DB: s.env.Deps.DB, PublicURL: s.env.Deps.Config.PublicURL}
}

// row writes a repository row of the contract project: named, a service
// with a backup behind it, or neither.
func (s *states) row(id, project string, named bool) {
	in := repositories.Input{ProjectID: project, ProjectSlug: "contract", Archetype: ptr("LIBRARY")}
	if named {
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		in = repositories.Input{
			ProjectID: project, ProjectSlug: "contract", Name: ptr(repoName), MainBranch: ptr("main"),
			Archetype: ptr("SERVICE"), Component: ptr("contract"), Names: []string{repoName}, NamesRevision: 1,
			LastBackup: &repositories.BackupInput{Outcome: "SUCCEEDED", At: &at},
		}
	}
	if _, err := s.rows().Upsert(context.Background(), id, in); err != nil {
		s.t.Fatal(err)
	}
}

func ptr(v string) *string { return &v }

// pactPath is the pact file of "a repository with a pact file history".
const pactPath = "pacts/contract-app_contract-service.json"

// pactFile is a pact v4 file with one interaction per operationId, where the
// platform's pact tooling records it.
func pactFile(ops ...string) string {
	var is []string
	for _, op := range ops {
		is = append(is, fmt.Sprintf(`{"description":"calls %s","comments":{"references":{"qits-call":{"app":"contract-service","operationId":%q}}}}`, op, op))
	}
	return `{"consumer":{"name":"contract-app"},"provider":{"name":"contract-service"},"interactions":[` + strings.Join(is, ",") +
		`],"metadata":{"pactSpecification":{"version":"4.0"}}}` + "\n"
}

// seeded makes the bare id with one commit on main, and answers it.
func (s *states) seeded(id, readme string) string {
	s.create(id)
	repo := testkit.Repo(s.t, s.env.Deps.Repos, id)
	c := testkit.Commit(s.t, repo, "", testkit.Text(map[string]string{"README.md": readme}), nil, "feat(contract-1): seed\n")
	testkit.SetRef(s.t, repo, "refs/heads/main", c)
	return c
}

// copyable is project contract, whose wrapper declares qits-ci-service and
// qits-release-service. The forge has an empty repository for the wrapper and
// for the first; that of the second holds another history. With addressed the
// wrapper and the first are backed up there, as ada decided.
func (s *states) copyable(addressed bool) params {
	ctx := context.Background()
	project, wrapperID, ciID, releaseID := uuid(), uuid(), uuid(), uuid()
	outside := testkit.StartForge(s.t, "bot", "contract-forge-secret")
	s.restore = append(s.restore, s.env.BackUpTo(s.t, outside, projectSlug, nil))
	ci, release := s.seeded(ciID, "# CI\n"), s.seeded(releaseID, "# Release\n")
	const releaseName = "qits-release-service"
	const releasePath = "components/qits-release/" + releaseName
	s.create(wrapperID)
	w := testkit.Repo(s.t, s.env.Deps.Repos, wrapperID)
	testkit.SetRef(s.t, w, "refs/heads/main", testkit.Commit(s.t, w, "", testkit.Text(map[string]string{
		".gitmodules":          gitmodules + "[submodule \"" + releaseName + "\"]\n\tpath = " + releasePath + "\n\turl = ../" + releaseName + ".git\n",
		forge.EgressConfigPath: testkit.EgressFile(projectSlug),
	}), map[string]string{submodulePath: ci, releasePath: release}, "feat(contract-1): pin the components\n"))
	const wrapperName = "contract-contract"
	for _, r := range []struct{ id, name, archetype, component string }{
		{wrapperID, wrapperName, "PROJECT", ""}, {ciID, submoduleName, "SERVICE", "qits-ci"}, {releaseID, releaseName, "SERVICE", "qits-release"},
	} {
		in := repositories.Input{ProjectID: project, ProjectSlug: projectSlug, Name: ptr(r.name), MainBranch: ptr("main"),
			Archetype: ptr(r.archetype), Names: []string{r.name}, NamesRevision: 1}
		if r.component != "" {
			in.Component = ptr(r.component)
		}
		if addressed && r.id == ciID {
			in.BackupURL = ptr(testkit.ForgeAddress + "/" + projectSlug + "/" + r.name + ".git")
		}
		if _, err := s.rows().Upsert(ctx, r.id, in); err != nil {
			s.t.Fatal(err)
		}
		outside.Create(s.t, projectSlug+"/"+r.name+".git")
	}
	other := outside.Repo(s.t, projectSlug+"/"+releaseName+".git")
	testkit.SetRef(s.t, other, "refs/heads/main", testkit.Commit(s.t, other, "", testkit.Text(map[string]string{"README.md": "# Someone else\n"}),
		nil, "feat(contract-1): another history\n"))
	if addressed {
		d := repositories.Decision{By: "ada", At: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Reason: "a copy outside of the platform"}
		if err := s.rows().SetWrapperAddress(ctx, project, wrapperID, testkit.ForgeAddress+"/"+projectSlug+"/"+wrapperName+".git", nil, d); err != nil {
			s.t.Fatal(err)
		}
	}
	return params{"projectId": project, "projectSlug": projectSlug, "wrapperRepoName": wrapperName, "repoName": submoduleName, "refusedRepoName": releaseName}
}

// backedUp records row id's backups: one pushed main at sha on 2026-01-01;
// unless failed is "", one an hour later failed so, unsynced commits behind.
func (s *states) backedUp(id, sha, failed string, unsynced int32) {
	ctx, q := context.Background(), store.New(s.env.Deps.DB)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := q.RecordBackupSuccess(ctx, store.RecordBackupSuccessParams{ID: id,
		LastBackupAt: pgtype.Timestamptz{Time: at, Valid: true}, LastBackupSha: pgtype.Text{String: sha, Valid: true}}); err != nil {
		s.t.Fatal(err)
	}
	if failed == "" {
		return
	}
	if _, err := q.RecordBackupFailure(ctx, store.RecordBackupFailureParams{ID: id,
		LastBackupAt:       pgtype.Timestamptz{Time: at.Add(time.Hour), Valid: true},
		LastBackupOutcome:  pgtype.Text{String: failed, Valid: true},
		LastBackupDetail:   pgtype.Text{String: "git push failed: Could not resolve host: forge.example.test", Valid: true},
		LastBackupUnsynced: pgtype.Int4{Int32: unsynced, Valid: true}}); err != nil {
		s.t.Fatal(err)
	}
}

func (s *states) named(files map[string]string, register bool) named {
	id, project := uuid(), uuid()
	s.create(id)
	repo := testkit.Repo(s.t, s.env.Deps.Repos, id)
	c := testkit.Commit(s.t, repo, "", testkit.Text(files), nil, "feat(contract-1): seed the contract repository\n")
	testkit.SetRef(s.t, repo, "refs/heads/main", c)
	if register {
		s.name(project, id)
	}
	return named{id, project, c}
}

// diverge moves main and the fold branch apart from n's commit; it answers
// main's new tip.
func (s *states) diverge(n named, onMain, onBranch map[string]string) string {
	repo := testkit.Repo(s.t, s.env.Deps.Repos, n.id)
	main := testkit.Commit(s.t, repo, n.commit, testkit.Text(onMain), nil, "fix(contract-1): main\n")
	branch := testkit.Commit(s.t, repo, n.commit, testkit.Text(onBranch), nil, "feat(contract-1): branch\n")
	testkit.SetRef(s.t, repo, "refs/heads/main", main)
	testkit.SetRef(s.t, repo, "refs/heads/"+foldBranch, branch)
	return main
}

func (s *states) seed(id string) string {
	s.create(id)
	repo := testkit.Repo(s.t, s.env.Deps.Repos, id)
	c := testkit.Commit(s.t, repo, "", testkit.Text(locFiles), nil, "feat(contract-1): seed the contract repository\n")
	testkit.SetRef(s.t, repo, "refs/heads/main", c)
	return c
}

func (s *states) count(id, commit string) {
	payload, err := loc.Count(context.Background(), testkit.Repo(s.t, s.env.Deps.Repos, id), commit)
	if err != nil {
		s.t.Fatal(err)
	}
	(&loc.Store{Deps: s.env.Deps}).SaveQuietly(context.Background(), id, commit, payload)
}

// noWorkspaces is a qits-workspaces that holds no workspace.
type noWorkspaces struct{}

func (noWorkspaces) HasChildren(context.Context, string, string) (bool, error) { return false, nil }
func (noWorkspaces) Cleanable(context.Context, string, string) (bool, error)   { return true, nil }

// reset empties the host, so each interaction sees only its own state.
func (s *states) reset() {
	ctx := context.Background()
	s.env.Deps.Workspaces = nil
	if s.env.Deps.RepackPause != nil {
		s.env.Deps.RepackPause.Close()
	}
	for _, restore := range s.restore {
		restore() // an unreadable repository cannot be deleted
	}
	s.restore = nil
	ids, _, err := s.env.Deps.Repos.List()
	if err != nil {
		s.t.Fatal(err)
	}
	for _, id := range ids {
		if _, err := s.env.Deps.Repos.Delete(id); err != nil {
			s.t.Fatal(err)
		}
	}
	for _, table := range []string{"repository_name", "repository_names_revision", "project", "repository_protection", "repository_loc", "repository_backup_reset", "repository_backup_address", "repository"} {
		if _, err := s.env.Deps.DB.Exec(ctx, "delete from "+table); err != nil {
			s.t.Fatal(err)
		}
	}
}
