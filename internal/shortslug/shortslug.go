// Package shortslug proposes and checks a repository's short slug: a short
// name, unique on the platform, that the release service names its requests
// and branches with (qrels-rr-1, rel/qrels-rr-1/…).
//
// The owner's scheme (epic qits-3368): the first letter of the project, 2 to
// 4 letters of the component, the first letter of the role. qits-release-service
// in project qits is qrels.
//
// The component is read from the repository name, whose grammar is
// <component>[-<modifier>]-[<language>]<role> after the project's prefix. The
// name alone cannot tell the component from a modifier, so every segment
// before the role is the stem: its letters, hyphens dropped, give the
// component letters. A modifier and a language prefix are the marks: when
// the plain slug is taken, a mark's first letter takes the place of the
// stem's third (or fourth) letter. qits-githost-service is qgits, and
// qits-githost-goservice then qgigs. A name with no component, such as
// nodes-goservice in project nodes, takes its component letters from the
// project's slug.
package shortslug

import (
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Pattern is what a short slug looks like: 4 to 6 lowercase letters.
const Pattern = "^[a-z]{4,6}$"

var valid = regexp.MustCompile(Pattern)

// Valid reports whether s is a well-formed short slug.
func Valid(s string) bool { return valid.MatchString(s) }

// Roles are the role words of the repository name grammar, longest first so
// "monorepo" is not read as a language "mono" and the role "repo".
var roles = []string{"monorepo", "frontend", "service", "daemon", "app", "oci", "cli", "lib"}

// Name is a repository name taken apart.
type Name struct {
	// Stem is the letters of every segment before the role: the component
	// and any modifiers, or the project's slug when there is none.
	Stem string
	// Role is the role's first letter.
	Role byte
	// Marks are the modifiers, then the language prefix: what tells two
	// repositories of one component and role apart.
	Marks []string
	// Plain is true when the name has no mark.
	Plain bool
}

// Parse takes a repository name apart. projectSlug, when the name starts
// with it and a hyphen, is not part of the component. A last segment that is
// no known role still gives the role letter, its first one; a name of one
// segment is its own stem. A name with no component takes its component
// letters from the project's slug.
func Parse(projectSlug, name string) Name {
	rest := strings.ToLower(name)
	if p := strings.ToLower(projectSlug) + "-"; projectSlug != "" && strings.HasPrefix(rest, p) && len(rest) > len(p) {
		rest = rest[len(p):]
	}
	segs := []string{}
	for _, s := range strings.Split(rest, "-") {
		if s = letters(s); s != "" {
			segs = append(segs, s)
		}
	}
	if len(segs) == 0 {
		return Name{}
	}
	last := segs[len(segs)-1]
	n := Name{}
	language := ""
	known := false
	for _, r := range roles {
		if strings.HasSuffix(last, r) {
			n.Role, language, known = r[0], strings.TrimSuffix(last, r), true
			break
		}
	}
	body := segs[:len(segs)-1]
	if !known {
		n.Role = last[0]
		if len(segs) == 1 {
			body = segs
		}
	}
	n.Stem = strings.Join(body, "")
	if n.Stem == "" {
		n.Stem = letters(strings.ToLower(projectSlug))
	}
	if len(body) > 1 {
		n.Marks = append(n.Marks, body[1:]...)
	}
	if language != "" {
		n.Marks = append(n.Marks, language)
	}
	n.Plain = len(n.Marks) == 0
	return n
}

func letters(s string) string {
	var b strings.Builder
	for _, c := range s {
		if c >= 'a' && c <= 'z' {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// ErrNone is a name no slug can be proposed for: no letter in the project
// or the name, or every candidate taken.
var ErrNone = errors.New("shortslug: no free short slug for this repository")

// Propose returns the first free short slug for the repository name in the
// project, in this order of component letters:
//
//  1. the stem's first 3 letters;
//  2. for each mark: the stem's first 2 letters and the mark's first, then
//     the stem's first 3 and the mark's first;
//  3. the stem's first 4 letters, then its first 2;
//  4. the stem's first 2 and then 3 letters with each letter a to z.
//
// taken holds the slugs other repositories hold.
func Propose(projectSlug, name string, taken map[string]bool) (string, error) {
	p := letters(strings.ToLower(projectSlug))
	n := Parse(projectSlug, name)
	if p == "" || n.Role == 0 {
		return "", ErrNone
	}
	for _, middle := range candidates(n) {
		slug := p[:1] + middle + string(n.Role)
		if Valid(slug) && !taken[slug] {
			return slug, nil
		}
	}
	return "", ErrNone
}

func candidates(n Name) []string {
	stem := n.Stem
	prefix := func(k int) string { return stem[:min(k, len(stem))] }
	out := []string{prefix(3)}
	for _, m := range n.Marks {
		out = append(out, prefix(2)+m[:1], prefix(3)+m[:1])
	}
	out = append(out, prefix(4), prefix(2))
	for _, k := range []int{2, 3} {
		for c := 'a'; c <= 'z'; c++ {
			out = append(out, prefix(k)+string(c))
		}
	}
	return out
}

// Assign proposes a slug for each name in turn, plain names first, then in
// name order, each one taken before the next is proposed. It is how a set of
// repositories gets its slugs at once; taken holds the slugs already held
// and is not changed. A name nothing can be proposed for is left out.
func Assign(projectSlug string, names []string, taken map[string]bool) map[string]string {
	held := maps.Clone(taken)
	if held == nil {
		held = map[string]bool{}
	}
	order := append([]string(nil), names...)
	plain := func(s string) bool { return Parse(projectSlug, s).Plain }
	slices.SortStableFunc(order, func(a, b string) int {
		switch pa, pb := plain(a), plain(b); {
		case pa && !pb:
			return -1
		case !pa && pb:
			return 1
		}
		return strings.Compare(a, b)
	})
	out := map[string]string{}
	for _, name := range order {
		slug, err := Propose(projectSlug, name, held)
		if err != nil {
			continue
		}
		held[slug] = true
		out[name] = slug
	}
	return out
}
