package server

import (
	"net/http"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// content serves the two content reads, blob and tree, on both schemes. It
// reports false when the request is not one, so the caller tries the next
// route. The public scheme is tried first and hands a name it does not hold
// on; the id scheme hands the clone shape /git/<p>/<blob|tree>/info/refs on.
func (g *gitHandler) content(w http.ResponseWriter, r *http.Request, segs []string) bool {
	n := len(segs)
	if n >= 5 && segs[2] == "blob" || n >= 4 && segs[2] == "tree" {
		o, res, err := g.byName(r, segs[0], segs[1])
		switch {
		case err != nil:
			g.unavailable(w, r, err)
			return true
		case res == absent:
			if g.reach(w, r, nil) {
				w.WriteHeader(http.StatusNotFound)
			}
			return true
		case res == found:
			if !g.reach(w, r, o) {
				return true
			}
			if o.fault != nil {
				g.d.Fail(w, r, "git-"+segs[2], o.fault)
				return true
			}
			rev, path := unescape(segs[3]), tail(segs[4:])
			if segs[2] == "blob" {
				g.blob(w, r, o.repo, rev, path)
			} else {
				g.tree(w, r, o.repo, rev, path)
			}
			return true
		}
	}
	if n >= 4 && segs[1] == "blob" || n >= 3 && segs[1] == "tree" {
		rev, path := unescape(segs[2]), tail(segs[3:])
		if rev == "info" && path == "refs" {
			return false
		}
		blob := segs[1] == "blob"
		g.guarded(w, r, true, func(w http.ResponseWriter, r *http.Request) {
			o := g.byID(segs[0])
			if !g.reach(w, r, o) {
				return
			}
			if blob && !blobWellFormed(w, rev, path) || !blob && !treeWellFormed(w, rev, path) {
				return
			}
			if o == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if o.fault != nil {
				g.d.Fail(w, r, "git-"+segs[1], o.fault)
				return
			}
			if blob {
				g.blob(w, r, o.repo, rev, path)
			} else {
				g.tree(w, r, o.repo, rev, path)
			}
		})
		return true
	}
	return false
}

// tail joins escaped segments into one unescaped path without a trailing
// slash.
func tail(segs []string) string {
	return strings.TrimRight(unescape(strings.Join(segs, "/")), "/")
}

func blobWellFormed(w http.ResponseWriter, rev, path string) bool {
	if !ValidRev(rev) {
		app.Text(w, http.StatusBadRequest, "rev must match "+RevPattern)
		return false
	}
	if path == "" || !ValidPath(path) {
		app.Text(w, http.StatusBadRequest, "path must be a repository-relative file path")
		return false
	}
	return true
}

func treeWellFormed(w http.ResponseWriter, rev, path string) bool {
	if !ValidRev(rev) {
		app.Text(w, http.StatusBadRequest, "rev must match "+RevPattern)
		return false
	}
	if !ValidPath(path) {
		app.Text(w, http.StatusBadRequest, "path must be a repository-relative directory path")
		return false
	}
	return true
}

// blob answers the bytes at path in rev, with the resolved commit in
// Git-Commit-Sha.
func (g *gitHandler) blob(w http.ResponseWriter, r *http.Request, repo *gitrepo.Repo, rev, path string) {
	if !blobWellFormed(w, rev, path) {
		return
	}
	ctx := r.Context()
	commit, ok, err := repo.ResolveCommit(ctx, rev)
	if err != nil {
		g.d.Fail(w, r, "git-blob", err)
		return
	}
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	e, ok, err := repo.Lookup(ctx, commit, path)
	if err != nil {
		g.d.Fail(w, r, "git-blob", err)
		return
	}
	if !ok || !e.IsFile() {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	data, tooBig, err := repo.Cat(ctx, e.SHA, e.Size, MaxBlobBytes)
	if err != nil {
		g.d.Fail(w, r, "git-blob", err)
		return
	}
	if tooBig {
		app.Text(w, http.StatusRequestEntityTooLarge, "blob is larger than the "+strconv.Itoa(MaxBlobBytes)+" bytes this route serves")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set(CommitSHAHeader, commit)
	_, _ = w.Write(data)
}

// TreeEntry is one entry of a tree read. A gitlink (type commit) carries
// the pinned sha and mode 160000; a recursive read carries the path.
type TreeEntry struct {
	Name string `json:"name"`
	Type string `json:"type"`
	SHA  string `json:"sha,omitempty"`
	Mode string `json:"mode,omitempty"`
	Path string `json:"path,omitempty"`
}

type treeBody struct {
	Entries   []TreeEntry `json:"entries"`
	Recursive bool        `json:"recursive,omitempty"`
}

// EntryOf is the JSON shape of a tree entry.
func EntryOf(e gitrepo.Entry) TreeEntry {
	if e.Type == "commit" {
		return TreeEntry{Name: e.Name(), Type: "commit", SHA: e.SHA, Mode: "160000"}
	}
	t := "blob"
	if e.Type == "tree" {
		t = "tree"
	}
	return TreeEntry{Name: e.Name(), Type: t}
}

// tree answers the entries of the directory at path in rev.
func (g *gitHandler) tree(w http.ResponseWriter, r *http.Request, repo *gitrepo.Repo, rev, path string) {
	if !treeWellFormed(w, rev, path) {
		return
	}
	ctx := r.Context()
	commit, ok, err := repo.ResolveCommit(ctx, rev)
	if err != nil {
		g.d.Fail(w, r, "git-tree", err)
		return
	}
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	e, ok, err := repo.Lookup(ctx, commit, path)
	if err != nil {
		g.d.Fail(w, r, "git-tree", err)
		return
	}
	if !ok || e.Type != "tree" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	recursive := r.URL.Query().Get("recursive") == "true"
	list, err := repo.List(ctx, e.SHA, recursive)
	if err != nil {
		g.d.Fail(w, r, "git-tree", err)
		return
	}
	out := treeBody{Entries: []TreeEntry{}, Recursive: recursive}
	for _, item := range list {
		entry := EntryOf(item)
		if recursive {
			entry.Path = item.Path
		}
		out.Entries = append(out.Entries, entry)
	}
	w.Header().Set(CommitSHAHeader, commit)
	app.JSON(w, http.StatusOK, out)
}
