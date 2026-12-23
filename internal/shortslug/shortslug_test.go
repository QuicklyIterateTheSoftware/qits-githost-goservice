package shortslug

import (
	"maps"
	"slices"
	"testing"
)

// The estate: every repository the wrapper's .gitmodules names on
// 2026-12-07, the wrapper itself, the agent config repository and the
// release service the scheme was made for, with the slug Assign gives each.
var estate = map[string]string{
	"qits-agent-config":                 "qagec",
	"qits-agents-contract-javalib":      "qagel",
	"qits-agents-daemon":                "qaged",
	"qits-agents-roster-javalib":        "qagrl",
	"qits-agents-service":               "qages",
	"qits-artifacts-service":            "qarts",
	"qits-bootstrap-cli":                "qbooc",
	"qits-bootstrap-javalib":            "qbool",
	"qits-build-images-oci":             "qbuio",
	"qits-certificates-service":         "qcers",
	"qits-ci-daemon":                    "qcid",
	"qits-ci-service":                   "qcis",
	"qits-coding-agents":                "qcoda",
	"qits-containers-javalib":           "qconl",
	"qits-containers-service":           "qcons",
	"qits-database-oci":                 "qdato",
	"qits-deployments-service":          "qdeps",
	"qits-dns-service":                  "qdnss",
	"qits-docs-service":                 "qdocs",
	"qits-edge-service":                 "qedgs",
	"qits-egress-service":               "qegrs",
	"qits-events-service":               "qeves",
	"qits-eventstream-golib":            "qevel",
	"qits-eventstream-javalib":          "qevjl",
	"qits-gateway-service":              "qgats",
	"qits-githost-goservice":            "qgigs",
	"qits-githost-service":              "qgits",
	"qits-idp-frontend":                 "qidpf",
	"qits-idp-service":                  "qidps",
	"qits-integrations-angular-jslib":   "qintl",
	"qits-integrations-golib":           "qingl",
	"qits-integrations-quarkus-javalib": "qinql",
	"qits-landing-app":                  "qlana",
	"qits-maintenance-service":          "qmais",
	"qits-mirror-node-daemon":           "qmird",
	"qits-mirror-service":               "qmirs",
	"qits-network-access-service":       "qnets",
	"qits-observability-service":        "qobss",
	"qits-orchestrator-service":         "qorcs",
	"qits-platform-access-monorepo":     "qplam",
	"qits-projects-daemon":              "qprod",
	"qits-projects-service":             "qpros",
	"qits-public-service":               "qpubs",
	"qits-qits":                         "qqitq",
	"qits-registries-javalib":           "qregl",
	"qits-release-service":              "qrels",
	"qits-runner-javalib":               "qrunl",
	"qits-stt-service":                  "qstts",
	"qits-system-golib":                 "qsysl",
	"qits-system-runner-daemon":         "qsysd",
	"qits-system-service":               "qsyss",
	"qits-toggles-service":              "qtogs",
	"qits-ui-components-jslib":          "quicl",
	"qits-userflows-javalib":            "qusel",
	"qits-workspace-daemon":             "qword",
	"qits-workspace-editor-oci":         "qwoeo",
	"qits-workspace-oci":                "qworo",
	"qits-workspaces-goservice":         "qwogs",
	"qits-workspaces-service":           "qwors",
}

func TestTheEstateGetsDistinctValidSlugs(t *testing.T) {
	got := Assign("qits", slices.Collect(maps.Keys(estate)), nil)
	seen := map[string]string{}
	for name, want := range estate {
		slug := got[name]
		if slug != want {
			t.Errorf("%s: %q, want %q", name, slug, want)
		}
		if !Valid(slug) {
			t.Errorf("%s: %q is not a valid short slug", name, slug)
		}
		if other, ok := seen[slug]; ok {
			t.Errorf("%s and %s both get %q", name, other, slug)
		}
		seen[slug] = name
	}
}

func TestTheOwnersExample(t *testing.T) {
	if s, err := Propose("qits", "qits-release-service", nil); err != nil || s != "qrels" {
		t.Fatalf("%q %v", s, err)
	}
}

// A language prefix or a modifier breaks the tie, whichever name comes first.
func TestAMarkBreaksATie(t *testing.T) {
	for _, c := range []struct{ held, name, want string }{
		{"qgits", "qits-githost-goservice", "qgigs"},
		{"qworo", "qits-workspace-editor-oci", "qwoeo"},
		{"qagel", "qits-agents-roster-javalib", "qagrl"},
	} {
		if s, err := Propose("qits", c.name, map[string]bool{c.held: true}); err != nil || s != c.want {
			t.Errorf("%s with %s held: %q %v, want %q", c.name, c.held, s, err, c.want)
		}
	}
	// The plain name, taken second, still finds a slug: four letters.
	if s, _ := Propose("qits", "qits-githost-service", map[string]bool{"qgits": true}); s != "qgiths" {
		t.Errorf("the plain name with its slug held: %q", s)
	}
}

func TestParse(t *testing.T) {
	for _, c := range []struct {
		name, stem string
		role       byte
		marks      []string
	}{
		{"qits-ci-service", "ci", 's', nil},
		{"qits-githost-goservice", "githost", 's', []string{"go"}},
		{"qits-eventstream-javalib", "eventstream", 'l', []string{"java"}},
		{"qits-platform-access-monorepo", "platformaccess", 'm', []string{"access"}},
		{"qits-integrations-quarkus-javalib", "integrationsquarkus", 'l', []string{"quarkus", "java"}},
		{"qits-coding-agents", "coding", 'a', nil},
		{"qits-qits", "qits", 'q', nil},
		{"other-thing-service", "otherthing", 's', []string{"thing"}},
	} {
		n := Parse("qits", c.name)
		if n.Stem != c.stem || n.Role != c.role || !slices.Equal(n.Marks, c.marks) || n.Plain != (len(c.marks) == 0) {
			t.Errorf("%s: %+v", c.name, n)
		}
	}
}

// A short component still makes a slug of four letters; one of a single
// letter is padded.
func TestShortComponents(t *testing.T) {
	if s, _ := Propose("qits", "qits-ci-service", nil); s != "qcis" {
		t.Errorf("ci: %q", s)
	}
	if s, _ := Propose("qits", "qits-x-service", nil); s != "qxas" {
		t.Errorf("x: %q", s)
	}
}

func TestANameWithNoComponentTakesTheProjects(t *testing.T) {
	for _, c := range []struct{ project, name, want string }{
		{"names-proof", "names-proof-goservice", "nnams"},
		{"nodes", "nodes-goservice", "nnods"},
		{"nodes", "nodes-service", "nnods"},
		{"nodes", "service", "nnods"},
		{"nodes", "nodes-2-service", "nnods"},
		{"a", "a-service", "aaas"},
		{"names-proof", "names-proof-names-proof", "nnamp"},
	} {
		if s, err := Propose(c.project, c.name, nil); err != nil || s != c.want {
			t.Errorf("%s in %s: %q %v, want %q", c.name, c.project, s, err, c.want)
		}
	}
	got := Assign("nodes", []string{"nodes-goservice", "nodes-service"}, nil)
	if want := map[string]string{"nodes-service": "nnods", "nodes-goservice": "nnogs"}; !maps.Equal(got, want) {
		t.Errorf("assigned %v, want %v", got, want)
	}
}

func TestNothingToProposeFrom(t *testing.T) {
	for _, c := range [][2]string{{"", "qits-ci-service"}, {"qits", ""}, {"123", "qits-ci-service"}} {
		if _, err := Propose(c[0], c[1], nil); err != ErrNone {
			t.Errorf("%q %q: %v", c[0], c[1], err)
		}
	}
}

func TestValid(t *testing.T) {
	for s, want := range map[string]bool{"qrels": true, "qcis": true, "qgiths": true, "qci": false, "qgithss": false, "QRELS": false, "qr3ls": false, "q-rel": false, "": false} {
		if Valid(s) != want {
			t.Errorf("%q: %v", s, !want)
		}
	}
}
