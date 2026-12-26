package tagsgc

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

func old(name, commit string) HostTag {
	return HostTag{Name: name, Object: "o-" + name, Commit: commit, Created: now.Add(-48 * time.Hour)}
}

func facts() Facts {
	return Facts{Pinned: map[string]bool{}, InFlight: map[string]bool{}, Gitlinks: map[string]bool{}, Now: now, MinAge: 24 * time.Hour, KeepNewest: 2}
}

func TestIsCalVerAndOrder(t *testing.T) {
	for name, want := range map[string]bool{"2026.1201.120000": true, "2026.919.40352": true, "2026.1201.1": true,
		"v1.2.3": false, "2026.12.1": false, "2026.12011.1": false, "2026.1201.1234567": false, "2026.1201.1\n": false, "": false} {
		if IsCalVer(name) != want {
			t.Errorf("%q", name)
		}
	}
	// Numeric, not textual: 919 is before 1201.
	if !less("2026.919.40352", "2026.1201.1") || less("2026.1201.1", "2026.919.40352") || less("a", "a") {
		t.Fatal("order")
	}
	if segment("2026", 2) != -1 || segment("x.y.z", 0) != -1 {
		t.Fatal("segment")
	}
}

// Each class of tag that is kept, and that only the rest go, oldest first.
func TestJudgeHostKeepsEachProtectedClass(t *testing.T) {
	f := facts()
	f.Pinned["2026.101.1"] = true
	f.Gitlinks["c-gitlink"] = true
	f.InFlight["2026.103.1"] = true
	tags := []HostTag{
		old("2026.101.1", "c1"),        // pinned
		old("2026.102.1", "c-gitlink"), // a kept tree pins its commit
		old("2026.103.1", "c3"),        // in flight
		{Name: "2026.104.1", Commit: "c4", Created: now.Add(-time.Hour)}, // young
		{Name: "2026.104.2", Commit: "c5"},                               // unknown age: young
		old("2026.100.2", "c6"),                                          // goes
		old("2026.100.1", "c7"),                                          // goes
		old("2026.200.1", "c8"),                                          // newest
		old("2026.199.1", "c9"),                                          // second newest
		old("v1.0.0", "c10"),                                             // not a release tag: never judged
		{Name: "2026.105.1"},                                             // no commit, unknown age
	}
	v := JudgeHost(tags, f)
	want := map[string]string{"2026.200.1": Newest, "2026.199.1": Newest, "2026.101.1": PinnedVersion, "2026.102.1": Gitlink,
		"2026.103.1": InFlight, "2026.104.1": Young, "2026.104.2": Young, "2026.105.1": Young}
	if !reflect.DeepEqual(v.Kept, want) || !reflect.DeepEqual(v.Deleted, []string{"2026.100.1", "2026.100.2"}) {
		t.Fatalf("%v %v", v.Kept, v.Deleted)
	}
	// The newest outrank every other reason.
	f.Pinned["2026.200.1"] = true
	if JudgeHost(tags, f).Kept["2026.200.1"] != Newest {
		t.Fatal("rank")
	}
}

func TestJudgeTwin(t *testing.T) {
	f := facts()
	f.Pinned["2026.101.1"] = true
	f.Gitlinks["peeled"] = true
	f.Gitlinks["object"] = true
	f.InFlight["2026.104.1"] = true
	twin := []TwinTag{
		{Name: "2026.101.1", Object: "a", Commit: "a"},
		{Name: "2026.102.1", Object: "b", Commit: "peeled"},
		{Name: "2026.103.1", Object: "object", Commit: "x"},
		{Name: "2026.104.1", Object: "d", Commit: "d"},
		{Name: "2026.105.1", Object: "e", Commit: "e"}, // twin only, nothing keeps it: goes, whatever its age
		{Name: "2026.106.1", Object: "f", Commit: "f"}, // on the host, kept there: stays
		{Name: "2026.107.1", Object: "g", Commit: "g"}, // on the host, gone from it: goes
		{Name: "release-1", Object: "h", Commit: "h"},  // not a release tag
	}
	v := JudgeTwin(twin, map[string]bool{"2026.106.1": true, "2026.107.1": true}, map[string]bool{"2026.107.1": true}, f)
	if !reflect.DeepEqual(v.Kept, map[string]string{"2026.101.1": PinnedVersion, "2026.102.1": Gitlink, "2026.103.1": Gitlink, "2026.104.1": InFlight}) ||
		!reflect.DeepEqual(v.Deleted, map[string]string{"2026.105.1": "e", "2026.107.1": "g"}) {
		t.Fatalf("%v %v", v.Kept, v.Deleted)
	}
}

// A kept tag's tree keeps what it pins, transitively, across repositories;
// a gitlink that cannot be read sweeps nothing.
func TestMakePlanFollowsGitlinksAcrossRepositories(t *testing.T) {
	f := facts()
	f.KeepNewest = 1
	// The wrapper's main pins lib's L2; lib's tag at L2 pins core's C1.
	reads := []Read{
		{ID: "w", Name: "wrapper", MainGitlinks: map[string]bool{"L2": true}},
		{ID: "lib", Name: "lib", Tags: []HostTag{old("2026.101.2", "L2"), old("2026.101.3", "L3"), old("2026.101.1", "L1")}},
		{ID: "core", Name: "core", Tags: []HostTag{old("2026.109.9", "C9"), old("2026.102.1", "C1"), old("2026.102.0", "C0")}},
	}
	trees := map[string]map[string]bool{"lib L2": {"C1": true}}
	asked := 0
	p := MakePlan(reads, f, func(id, commit string) (map[string]bool, error) {
		asked++
		return trees[id+" "+commit], nil
	})
	if !p.Sweep || p.Verdicts["lib"].Kept["2026.101.2"] != Gitlink || p.Verdicts["core"].Kept["2026.102.1"] != Gitlink ||
		!reflect.DeepEqual(p.Verdicts["core"].Deleted, []string{"2026.102.0"}) || !reflect.DeepEqual(p.Verdicts["lib"].Deleted, []string{"2026.101.1"}) {
		t.Fatalf("%+v", p.Verdicts)
	}
	if asked == 0 {
		t.Fatal("no tree read")
	}
	p = MakePlan(reads, f, func(string, string) (map[string]bool, error) { return nil, errors.New("bad\nobject") })
	if p.Sweep || !strings.Contains(p.Error, "nothing was swept anywhere") || !strings.Contains(p.Error, "bad / object") {
		t.Fatalf("%+v", p)
	}
	base := f
	base.Gitlinks = map[string]bool{"C0": true}
	if p := MakePlan(reads, base, func(string, string) (map[string]bool, error) { return nil, nil }); p.Verdicts["core"].Kept["2026.102.0"] != Gitlink {
		t.Fatal("base gitlinks")
	}
}

func TestPinnedVersions(t *testing.T) {
	pins := map[string]any{
		"deployments":       []any{map[string]any{"app": "qits-ci", "version": " 2026.1201.1 "}},
		"ciDaemon":          map[string]any{"image": "qits/ci:2026.1201.2", "version": "2026.1201.3"},
		"dependencies":      []any{"2026.1201.4", 7.0, true, nil},
		"workspaceLaunches": []any{},
		"projectLaunches":   map[string]any{"nested": []any{[]any{"2026.1201.5"}}},
	}
	want := map[string]bool{"2026.1201.1": true, "2026.1201.3": true, "2026.1201.4": true, "2026.1201.5": true}
	if got := PinnedVersions(pins); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

// A pin on a consumer's pacts keeps the release's tag and not its baselines,
// unless another pin names the same version (qits-5380).
func TestBaselineVersionsLeaveOutPacts(t *testing.T) {
	pin := func(name, version string) any { return map[string]any{"name": name, "version": version} }
	pins := map[string]any{
		"deployments": []any{map[string]any{"applicationName": "qits-landing", "shas": []any{"2026.1201.1"}}},
		"dependencies": map[string]any{"pins": []any{
			pin("eu.wohlben.qits:qits-landing-app-pacts-qits-idp-service", "2026.1201.1"),
			pin("eu.wohlben.qits:qits-landing-app-pacts-qits-idp-service", "2026.1201.2"),
			pin("eu.wohlben.qits:qits-pact-consumer", "2026.1201.3"),
			pin("qits.wohlben.eu/qits-githost-goservice-golden-masters", "v0.20261201.4"),
			map[string]any{"name": nil, "version": "2026.1201.5"},
		}},
	}
	all := map[string]bool{"2026.1201.1": true, "2026.1201.2": true, "2026.1201.3": true, "2026.1201.4": true, "2026.1201.5": true}
	if got := PinnedVersions(pins); !reflect.DeepEqual(got, all) {
		t.Error("tags", got)
	}
	delete(all, "2026.1201.2")
	if got := BaselineVersions(pins); !reflect.DeepEqual(got, all) {
		t.Error("baselines", got)
	}
}

// A go.mod spells a release v0.YYYYMMDD.HHMMSS; its tag is YYYY.MMDD.HHMMSS (qits-4788).
func TestAPinInGoSpellingKeepsItsReleaseTag(t *testing.T) {
	pinned := PinnedVersions(map[string]any{"dependencies": map[string]any{"pins": []any{
		map[string]any{"ecosystem": "go", "version": "v0.20261212.95021"},
		map[string]any{"ecosystem": "go", "version": "v0.20270105.81632"},
		map[string]any{"ecosystem": "go", "version": "v0.0.0"},
		map[string]any{"ecosystem": "go", "version": "v0.0.0-20261212095021-5e52122d30ab"},
		map[string]any{"ecosystem": "go", "version": "v1.20261212.95021"},
	}}})
	if want := map[string]bool{"2026.1212.95021": true, "2027.105.81632": true}; !reflect.DeepEqual(pinned, want) {
		t.Fatal(pinned)
	}
	now := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	old := now.AddDate(0, 0, -20)
	v := JudgeHost([]HostTag{{Name: "2026.1212.95021", Created: old}, {Name: "2027.105.81632", Created: old}, {Name: "2027.105.81633", Created: old}},
		Facts{Pinned: pinned, Now: now, MinAge: time.Hour})
	if v.Kept["2026.1212.95021"] != PinnedVersion || v.Kept["2027.105.81632"] != PinnedVersion || !reflect.DeepEqual(v.Deleted, []string{"2027.105.81633"}) {
		t.Fatalf("%+v", v)
	}
}

func TestOneLine(t *testing.T) {
	if oneLine(" ") != "no detail" || oneLine("a\n  b ") != "a / b" || len([]rune(oneLine(strings.Repeat("é", 600)))) != 501 {
		t.Fatal("oneLine")
	}
}

func TestConfirmedDeletions(t *testing.T) {
	out := "To https://forge/x.git\n-\t:refs/tags/2026.1.1\t[deleted]\n!\t:refs/tags/2026.1.2\t[rejected] (stale info)\n-\t:refs/heads/x\t[deleted]\nDone\n"
	if got := confirmedDeletions(out); !reflect.DeepEqual(got, map[string]bool{"2026.1.1": true}) {
		t.Fatal(got)
	}
}

// AnyAge: a young tag, or one of unknown age, is judged as an old one, and
// what its tree pins is not followed.
func TestAnyAgeKeepsNothingYoung(t *testing.T) {
	f := facts()
	f.KeepNewest, f.AnyAge = 0, true
	f.Pinned["2026.101.1"] = true
	young := HostTag{Name: "2026.104.1", Commit: "c4", Created: now.Add(-time.Hour)}
	reads := []Read{
		{ID: "a", Tags: []HostTag{old("2026.101.1", "c1"), young, {Name: "2026.105.1", Commit: "c5"}}},
		{ID: "b", Tags: []HostTag{old("2026.102.1", "pinned by the young")}},
	}
	links := func(_, commit string) (map[string]bool, error) {
		if commit == "c4" {
			return map[string]bool{"pinned by the young": true}, nil
		}
		return nil, nil
	}
	p := MakePlan(reads, f, links)
	if !p.Sweep || !reflect.DeepEqual(p.Verdicts["a"].Kept, map[string]string{"2026.101.1": PinnedVersion}) || len(p.Verdicts["b"].Kept) != 0 {
		t.Fatalf("%+v", p)
	}
	f.AnyAge = false
	if p := MakePlan(reads, f, links); p.Verdicts["a"].Kept["2026.104.1"] != Young || p.Verdicts["a"].Kept["2026.105.1"] != Young || p.Verdicts["b"].Kept["2026.102.1"] != Gitlink {
		t.Fatalf("%+v", p)
	}
}

func TestTreeEntry(t *testing.T) {
	sha := strings.Repeat("\x01", 20)
	tree := "100644 .baselines.md\x00" + sha + "40000 .baselines\x00" + strings.Repeat("\xab", 20) + "40000 a\x00" + sha
	if mode, got, err := treeEntry([]byte(tree), ".baselines"); mode != "40000" || got != strings.Repeat("ab", 20) || err != nil {
		t.Fatal(mode, got, err)
	}
	if mode, _, err := treeEntry([]byte(tree), "b"); mode != "" || err != nil {
		t.Fatal(mode, err)
	}
	for _, bad := range []string{"40000 b", "40000b\x00" + sha, "40000 b\x00" + sha[1:]} {
		if _, _, err := treeEntry([]byte(bad), ".baselines"); err == nil {
			t.Errorf("%q", bad)
		}
	}
}
