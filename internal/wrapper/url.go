package wrapper

import "strings"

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

// BackupTarget is the backup twin an entry's url implies, folded against the
// wrapper's own backup url (qits-projects' WrapperReconcileService
// syncTargetFor): "" when there is nothing to fold against or the entry
// names none; a target on a qits git host is refused with a warning.
func BackupTarget(wrapperURL, entryURL string) (target, warning string) {
	raw := strings.TrimSpace(entryURL)
	if raw == "" {
		return "", ""
	}
	folded := raw
	if strings.HasPrefix(raw, "./") || strings.HasPrefix(raw, "../") {
		if strings.TrimSpace(wrapperURL) == "" {
			return "", ""
		}
		folded = ResolveURL(wrapperURL, raw)
	}
	if HostURL(folded) {
		return "", "The backup target this entry implies (" + folded + ") is qits' own git host, so it was not applied —" +
			" a repository cannot be its own backup. Commit the entry's url as a relative one and give the wrapper a forge remote."
	}
	if !SafeURL(folded) {
		return "", "The backup target this entry implies is not a url git may be given, so it was not applied."
	}
	return folded, ""
}
