package wrapper

import (
	"net/url"
	"strings"
)

// ResolveURL folds a relative submodule url against the superproject's url
// as git's resolve_relative_url does (qits-projects' GitSubmoduleParser):
// each leading ../ drops the last path segment, never the scheme, host or
// scp-style host: head, and ./ drops nothing. A url that starts with
// neither is absolute and returned as it is.
func ResolveURL(super, raw string) string {
	rel := strings.TrimSpace(raw)
	if !strings.HasPrefix(rel, "./") && !strings.HasPrefix(rel, "../") {
		return rel
	}
	base := strings.TrimSpace(super)
	head, path := "", base
	if i := strings.Index(base, "://"); i >= 0 {
		head, path = base, ""
		if slash := strings.IndexByte(base[i+3:], '/'); slash >= 0 {
			head, path = base[:i+3+slash], base[i+3+slash:]
		}
	} else if colon := strings.IndexByte(base, ':'); colon > 0 && !strings.Contains(base[:colon], "/") {
		head, path = base[:colon+1], base[colon+1:]
	}
	for len(path) > 1 && strings.HasSuffix(path, "/") {
		path = path[:len(path)-1]
	}
	for strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "./") {
		if strings.HasPrefix(rel, "../") {
			path = Dir(path)
			rel = rel[3:]
		} else {
			rel = rel[2:]
		}
	}
	return head + path + "/" + rel
}

// HostURL reports whether u points at a qits git host (/git or /git/… right
// after the authority): such a url is never a backup twin.
func HostURL(u string) bool {
	u = strings.TrimSpace(u)
	i := strings.Index(u, "://")
	if i < 0 {
		return false
	}
	slash := strings.IndexByte(u[i+3:], '/')
	if slash < 0 {
		return false
	}
	path := u[i+3+slash:]
	return path == "/git" || strings.HasPrefix(path, "/git/")
}

// SafeURL reports whether git may be handed u: not blank, no leading dash
// (an option), not the ext:: transport (a command), no control character.
func SafeURL(u string) bool {
	t := strings.TrimSpace(u)
	return t != "" && !strings.HasPrefix(t, "-") && !strings.HasPrefix(strings.ToLower(t), "ext::") &&
		!strings.ContainsFunc(t, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// BackupURLError is a backup url this host refuses to store: it would send
// a repository's content somewhere other than the wrapper's own forge.
// Error says why.
type BackupURLError struct{ Reason string }

func (e *BackupURLError) Error() string { return e.Reason }

func refused(reason string) error { return &BackupURLError{reason} }

// forge is where the wrapper's own backup sits: its scheme, its host (with
// any port, in lower case) and its directory on that host, ending in "/"
// (the forge organisation, "/org/" for https://forge/org/qits-qits.git).
type forge struct{ scheme, host, dir string }

// plain reports whether u holds only letters, digits and . _ ~ / : - so
// it has no credentials (@), query (?), fragment (#), percent-encoding,
// backslash or space.
func plain(u string) bool {
	return u != "" && !strings.ContainsFunc(u, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._~/:-", r))
	})
}

// parsePlain reads u as an https-like url with a host and a clean path: every
// segment not blank, "." or "..". It answers the url's forge and its path.
func parsePlain(u string) (forge, string, bool) {
	if !plain(u) {
		return forge{}, "", false
	}
	p, err := url.Parse(u)
	if err != nil || p.Opaque != "" || p.User != nil || p.Host == "" || p.RawQuery != "" || p.Fragment != "" || !strings.HasPrefix(p.Path, "/") {
		return forge{}, "", false
	}
	for _, seg := range strings.Split(p.Path[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return forge{}, "", false
		}
	}
	return forge{scheme: strings.ToLower(p.Scheme), host: strings.ToLower(p.Host)}, p.Path, true
}

// forgeOf is the forge of the wrapper's backup url: an https url with a
// host and a path, not on a qits git host.
func forgeOf(wrapperURL string) (forge, bool) {
	u := strings.TrimRight(strings.TrimSpace(wrapperURL), "/")
	f, path, ok := parsePlain(u)
	if !ok || f.scheme != "https" || HostURL(u) {
		return forge{}, false
	}
	f.dir = path[:strings.LastIndexByte(path, '/')+1]
	return f, true
}

// WrapperTarget is the backup url a person states for a project's wrapper, in
// the form that is stored, or why it is refused (a *BackupURLError). It is
// as strict as BackupTarget: a plain https url of <organisation>/<repository>
// on the forge of current, the wrapper's backup url. A wrapper without a
// usable one is held to platform, the forge this platform is configured for
// (https://<host>).
func WrapperTarget(current, platform, raw string) (string, error) {
	u := strings.TrimSpace(raw)
	g, path, ok := parsePlain(u)
	switch {
	case !ok || g.scheme != "https":
		return "", refused("the url is not a plain https url: no credentials, query, fragment, percent-encoding," +
			" empty, . or .. segments, and no slash at its end.")
	case HostURL(u):
		return "", refused("the url '" + u + "' is on a qits git host, and a repository cannot be its own backup.")
	case strings.Count(path, "/") < 2:
		return "", refused("the url '" + u + "' names no repository of an organisation: https://<forge>/<organisation>/<repository>.git.")
	}
	f, usable := forgeOf(current)
	whose := "the forge of the wrapper's present backup url"
	if !usable {
		whose = "the forge this platform is configured for"
		if f, _, ok = parsePlain(platform + "/x"); !ok || f.scheme != "https" {
			return "", refused("the platform is configured for no forge, so there is nothing to hold the url to.")
		}
	}
	if g.host != f.host {
		return "", refused("the url '" + u + "' is not on " + whose + " (https://" + f.host + ").")
	}
	return g.scheme + "://" + g.host + path, nil
}

// BackupTarget is the backup twin an entry's url implies (qits-projects'
// WrapperReconcileService syncTargetFor, made stricter because the target
// is where this repository's content is pushed). It fails closed:
//
//   - A relative url (./ or ../) is folded against the wrapper's backup url.
//     The result must stay on the wrapper's scheme and host and under the
//     wrapper's directory there, its forge organisation.
//   - An absolute url is accepted only on the wrapper's scheme and host.
//   - Both must be plain: no credentials, query, fragment, percent-encoding
//     or "." and ".." segments. Other hosts, file urls, local paths and
//     scp-style host:path are refused.
//
// With no wrapper backup url a relative url gives no target and an absolute
// one is refused. A wrapper backup url that is not a usable https url, or is
// on a qits git host, gives no target and a warning; the entry is still read.
// err is a *BackupURLError.
func BackupTarget(wrapperURL, entryURL string) (target, warning string, err error) {
	raw := strings.TrimSpace(entryURL)
	if raw == "" {
		return "", "", nil
	}
	relative := strings.HasPrefix(raw, "./") || strings.HasPrefix(raw, "../")
	wrapperURL = strings.TrimSpace(wrapperURL)
	f, usable := forgeOf(wrapperURL)
	switch {
	case !relative && wrapperURL == "":
		return "", "", refused("the url '" + raw + "' is absolute and the wrapper has no backup url to compare it with." +
			" Commit it as a relative url, ../<name>.git.")
	case !relative && !usable:
		return "", "", refused("the url '" + raw + "' is absolute and the wrapper's backup url is not an https url on a forge," +
			" so no absolute url is accepted. Commit it as a relative url, ../<name>.git.")
	case relative && wrapperURL == "":
		return "", "", nil
	}
	candidate := raw
	if relative {
		candidate = ResolveURL(wrapperURL, raw)
		if HostURL(candidate) {
			return "", "The backup target this entry implies (" + candidate + ") is qits' own git host, so it was not applied —" +
				" a repository cannot be its own backup. Commit the entry's url as a relative one and give the wrapper a forge remote.", nil
		}
		if !usable {
			return "", "The wrapper's backup url is not an https url on a forge, so the backup target this entry implies was not applied.", nil
		}
	}
	g, path, ok := parsePlain(candidate)
	switch {
	case !ok:
		return "", "", refused("the url '" + raw + "' is not a plain https url: no credentials, query, fragment," +
			" percent-encoding or . and .. segments.")
	case g.scheme != f.scheme || g.host != f.host:
		return "", "", refused("the url '" + raw + "' is not on the wrapper's forge (" + f.scheme + "://" + f.host + ").")
	case relative && !strings.HasPrefix(path, f.dir):
		return "", "", refused("the url '" + raw + "' climbs out of the wrapper's forge organisation (" + f.dir + ").")
	}
	return candidate, "", nil
}
