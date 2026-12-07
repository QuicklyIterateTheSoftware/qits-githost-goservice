package wrapper

import (
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// ComponentsDir is the first segment of every wrapper path.
const ComponentsDir = "components"

// Path is a .gitmodules path read under the project's one grammar,
// components/<component>/<name> (qits-projects' WrapperPath): the path says
// which component, never what kind.
type Path struct {
	Path      string
	Component string
	Name      string
}

// ParsePath reads path as components/<component>/<name>. ok is false for
// anything else: another first segment, fewer or more segments, a blank
// one. Segment validates each segment before it reaches git or the file
// system.
func ParsePath(path string) (Path, bool) {
	trimmed := strings.TrimSpace(path)
	segs := strings.Split(trimmed, "/")
	if len(segs) != 3 || segs[0] != ComponentsDir || strings.TrimSpace(segs[1]) == "" || strings.TrimSpace(segs[2]) == "" {
		return Path{}, false
	}
	return Path{Path: trimmed, Component: segs[1], Name: segs[2]}, true
}

// Segment reports whether s may be a component or a repository name: the
// repository name rule (1 to 64 letters, digits and dashes, starting with a
// letter or a digit), so no segment is ".", "..", starts with a dash git
// could read as an option, or holds a slash, a space or a control character.
func Segment(s string) bool { return gitrepo.ValidID(s) }

// ComponentDir is the directory an entry of component mounts under.
func ComponentDir(component string) string { return ComponentsDir + "/" + component }

// Dir is path without its last segment ("" for a single segment).
func Dir(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[:i]
	}
	return ""
}

// Join is name under dir, or name alone when dir is "".
func Join(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// Base is the last segment of path.
func Base(path string) string { return path[strings.LastIndexByte(path, '/')+1:] }

// SafePath reports whether path may be handed to git as a tree path: not
// blank, relative, no ".", ".." or empty segment, no control character.
func SafePath(path string) bool {
	if path == "" || strings.HasPrefix(path, "/") || strings.ContainsFunc(path, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return false
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// BranchName reports whether b is a branch name git takes (git
// check-ref-format) that git cannot read as an option.
func BranchName(b string) bool {
	if strings.TrimSpace(b) == "" || strings.HasPrefix(b, "-") || strings.HasPrefix(b, "/") || strings.HasSuffix(b, "/") ||
		strings.HasSuffix(b, ".") || strings.Contains(b, "..") || strings.Contains(b, "//") || strings.Contains(b, "@{") ||
		b == "@" || strings.ContainsFunc(b, func(r rune) bool { return r <= 0x20 || r == 0x7f || strings.ContainsRune("~^:?*[\\", r) }) {
		return false
	}
	for _, part := range strings.Split(b, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}
