// Package tagsgc decommissions release tags nothing keeps (qits-3386;
// qits-projects' TagKeepRule and TagCollector): on this host and on each
// repository's backup twin. It deletes tag refs only; it never collects
// the object store (owner rule), so every commit a deleted tag named stays.
package tagsgc

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// calver is a release tag's name: YYYY.MMDD.HHMMSS, as the platform stamps
// releases. Only these are judged; every other tag is kept.
var calver = regexp.MustCompile(`^\d{4}\.\d{3,4}\.\d{1,6}$`)

// goRelease is a release as a go.mod names it: v0.YYYYMMDD.HHMMSS for the tag YYYY.MMDD.HHMMSS.
var goRelease = regexp.MustCompile(`^v0\.(\d{4})(\d{4})\.(\d{1,6})$`)

// releaseOf is the release tag a pinned version names, in the tag's own spelling or in Go's; "" when
// it names none. MMDD is a number in a tag: v0.20270105.81632 is 2027.105.81632.
func releaseOf(version string) string {
	if IsCalVer(version) {
		return version
	}
	if m := goRelease.FindStringSubmatch(version); m != nil {
		if tag := m[1] + "." + strings.TrimPrefix(m[2], "0") + "." + m[3]; IsCalVer(tag) {
			return tag
		}
	}
	return ""
}

// IsCalVer reports a release tag's name.
func IsCalVer(name string) bool { return calver.MatchString(name) }

// The reasons a release tag is kept, in the order they are asked.
const (
	Newest        = "NEWEST"
	PinnedVersion = "PINNED_VERSION"
	Gitlink       = "GITLINK"
	InFlight      = "IN_FLIGHT"
	Young         = "YOUNG"
)

// less orders release tags by their three numbers.
func less(a, b string) bool {
	for i := 0; i < 3; i++ {
		x, y := segment(a, i), segment(b, i)
		if x != y {
			return x < y
		}
	}
	return false
}

func segment(name string, i int) int64 {
	parts := strings.Split(name, ".")
	if i >= len(parts) {
		return -1
	}
	n, err := strconv.ParseInt(parts[i], 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// HostTag is a tag on this host: its object, the commit it names ("" when
// unknown) and when it was made (zero when unknown).
type HostTag struct {
	Name, Object, Commit string
	Created              time.Time
}

// TwinTag is a tag on a backup twin.
type TwinTag struct {
	Name, Object, Commit string
}

// Facts are what keeps a tag: the versions any pin names, the versions in
// flight, the commits any kept tree pins as a gitlink, the clock, the
// youngest age that may go and how many of the newest always stay.
type Facts struct {
	Pinned, InFlight, Gitlinks map[string]bool
	Now                        time.Time
	MinAge                     time.Duration
	KeepNewest                 int
	// AnyAge judges without YOUNG: age keeps nothing, nor what a young tag's
	// tree pins.
	AnyAge bool
}

// Verdicts are one repository's: the kept tags with why, and the deleted.
type Verdicts struct {
	Kept    map[string]string
	Deleted []string
}

// JudgeHost judges a repository's release tags on this host
// (TagKeepRule.judgeHost): the newest KeepNewest stay, then any tag a pin
// names, whose commit a kept tree pins, in flight, or younger than MinAge
// (an unknown age is young). The rest go, oldest first.
func JudgeHost(tags []HostTag, f Facts) Verdicts {
	var rel []HostTag
	for _, t := range tags {
		if IsCalVer(t.Name) {
			rel = append(rel, t)
		}
	}
	sort.SliceStable(rel, func(i, j int) bool { return less(rel[j].Name, rel[i].Name) })
	v := Verdicts{Kept: map[string]string{}}
	for i, t := range rel {
		if reason := keepReason(t, i < f.KeepNewest, f); reason != "" {
			v.Kept[t.Name] = reason
		} else {
			v.Deleted = append(v.Deleted, t.Name)
		}
	}
	sort.SliceStable(v.Deleted, func(i, j int) bool { return less(v.Deleted[i], v.Deleted[j]) })
	return v
}

func keepReason(t HostTag, newest bool, f Facts) string {
	switch {
	case newest:
		return Newest
	case f.Pinned[t.Name]:
		return PinnedVersion
	case t.Commit != "" && f.Gitlinks[t.Commit]:
		return Gitlink
	case f.InFlight[t.Name]:
		return InFlight
	case f.AnyAge:
	case t.Created.IsZero() || t.Created.After(f.Now.Add(-f.MinAge)):
		return Young
	}
	return ""
}

// TwinVerdicts are a twin's: the kept twin-only tags with why, and the
// tags to delete with the object each must still be at.
type TwinVerdicts struct {
	Kept    map[string]string
	Deleted map[string]string
}

// JudgeTwin judges a twin's release tags (TagKeepRule.judgeTwin). A tag
// this host also holds follows the host: it goes from the twin only once it
// went from the host (gone). A tag only the twin holds stays when a pin
// names it, a kept tree pins its commit or object, or it is in flight; its
// age and rank do not keep it.
func JudgeTwin(twin []TwinTag, host, gone map[string]bool, f Facts) TwinVerdicts {
	v := TwinVerdicts{Kept: map[string]string{}, Deleted: map[string]string{}}
	for _, t := range twin {
		switch {
		case !IsCalVer(t.Name):
		case host[t.Name]:
			if gone[t.Name] {
				v.Deleted[t.Name] = t.Object
			}
		case f.Pinned[t.Name]:
			v.Kept[t.Name] = PinnedVersion
		case f.Gitlinks[t.Commit] || f.Gitlinks[t.Object]:
			v.Kept[t.Name] = Gitlink
		case f.InFlight[t.Name]:
			v.Kept[t.Name] = InFlight
		default:
			v.Deleted[t.Name] = t.Object
		}
	}
	return v
}

// Read is what one repository holds: its tags and the gitlinks its main
// pins.
type Read struct {
	ID, Name     string
	Tags         []HostTag
	MainGitlinks map[string]bool
}

// GitlinkReader reads the gitlinks a repository's commit pins.
type GitlinkReader func(repoID, commit string) (map[string]bool, error)

// Plan is the judgement across every repository: Sweep false when a
// gitlink could not be read, so nothing may go anywhere.
type Plan struct {
	Sweep    bool
	Verdicts map[string]Verdicts
	Facts    Facts
	Error    string
	// Err is what could not be read, when Sweep is false.
	Err error
}

// MakePlan judges every repository together (TagKeepRule.plan): a tag a
// release elsewhere pins as a gitlink is kept, and so is whatever that
// kept tag's tree pins in turn, until no new gitlink turns up. A gitlink
// that cannot be read sweeps nothing anywhere.
func MakePlan(reads []Read, base Facts, gitlinks GitlinkReader) Plan {
	links := map[string]bool{}
	for k := range base.Gitlinks {
		links[k] = true
	}
	for _, r := range reads {
		for k := range r.MainGitlinks {
			links[k] = true
		}
	}
	seen := map[string]map[string]bool{}
	for {
		f := base
		f.Gitlinks = links
		found := map[string]bool{}
		for _, r := range reads {
			v := JudgeHost(r.Tags, f)
			for _, t := range r.Tags {
				if v.Kept[t.Name] == "" || t.Commit == "" {
					continue
				}
				key := r.ID + " " + t.Commit
				got, ok := seen[key]
				if !ok {
					var err error
					if got, err = gitlinks(r.ID, t.Commit); err != nil {
						return Plan{Facts: f, Err: fmt.Errorf("%s: could not read the gitlinks of %s: %w", r.Name, t.Name, err), Error: r.Name + ": could not read the gitlinks of " + t.Name +
							", so nothing was swept anywhere — its gitlinks may be what keeps a release elsewhere: " + oneLine(err.Error())}
					}
					seen[key] = got
				}
				for k := range got {
					found[k] = true
				}
			}
		}
		grown := false
		for k := range found {
			if !links[k] {
				links[k] = true
				grown = true
			}
		}
		if !grown {
			break
		}
	}
	f := base
	f.Gitlinks = links
	p := Plan{Sweep: true, Verdicts: map[string]Verdicts{}, Facts: f}
	for _, r := range reads {
		p.Verdicts[r.ID] = JudgeHost(r.Tags, f)
	}
	return p
}

// PinnedVersions are the release versions anywhere in pins: every string
// that is one, at any depth, by its tag's name also where a go.mod spells it (qits-4788).
func PinnedVersions(pins any) map[string]bool {
	return versions(pins, func(map[string]any) bool { return false })
}

// BaselineVersions are PinnedVersions without the pins on a consumer's pacts,
// the package <consumer>-pacts-<provider> (qits-5380): a provider that tests
// against a release's pacts reads none of its baselines.
func BaselineVersions(pins any) map[string]bool {
	return versions(pins, func(pin map[string]any) bool {
		name, _ := pin["name"].(string)
		return strings.Contains(name, "-pacts-")
	})
}

// versions are the release versions in pins, outside the objects skip names.
func versions(pins any, skip func(map[string]any) bool) map[string]bool {
	out := map[string]bool{}
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			if tag := releaseOf(strings.TrimSpace(x)); tag != "" {
				out[tag] = true
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			if skip(x) {
				return
			}
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(pins)
	return out
}

// oneLine flattens a message to one line of at most 500 characters.
func oneLine(msg string) string {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return "no detail"
	}
	lines := strings.Split(msg, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	flat := strings.Join(lines, " / ")
	if r := []rune(flat); len(r) > 500 {
		return string(r[:500]) + "…"
	}
	return flat
}
