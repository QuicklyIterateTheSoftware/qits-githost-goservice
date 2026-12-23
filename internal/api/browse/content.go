package browse

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/loc"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
)

// MaxContentBytes is the largest file /file answers with content. A larger
// one comes back as binary with its real size: the page shows "too large"
// as an answer, not an error.
const MaxContentBytes = 2 * 1024 * 1024

// MaxRawBytes is the largest blob /raw answers. Past it the answer is a 413
// naming the real size.
const MaxRawBytes = 16 * 1024 * 1024

// rawTypes are the types /raw serves inline, by lower-case extension.
// Raster images only: everything else, SVG included (it can hold script),
// is an attachment.
var rawTypes = map[string]string{
	"png":  "image/png",
	"jpg":  "image/jpeg",
	"jpeg": "image/jpeg",
	"gif":  "image/gif",
	"webp": "image/webp",
}

const rawCSP = "default-src 'none'; sandbox"

// commitSHA is a full commit sha: an answer at one never changes.
var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

type treeResponse struct {
	Rev       string   `json:"rev"`
	CommitSHA string   `json:"commitSha"`
	Paths     []string `json:"paths"`
}

// tree answers every file path at a rev in one read, in git's tree order.
// Directories are implied by the paths. A submodule gitlink is left out: it
// has nothing to show here.
func (a *api) tree(w http.ResponseWriter, r *http.Request) {
	const what = "list the tree"
	o := a.open(w, r, what)
	if o == nil {
		return
	}
	commit := a.commit(w, r, o, what)
	if commit == "" {
		return
	}
	entries, err := o.repo.List(r.Context(), commit, true)
	if err != nil {
		a.d.Fail(w, r, what, err)
		return
	}
	out := treeResponse{Rev: o.rev, CommitSHA: commit, Paths: []string{}}
	for _, e := range entries {
		if e.Type != "commit" {
			out.Paths = append(out.Paths, e.Path)
		}
	}
	send(w, http.StatusOK, out)
}

type fileResponse struct {
	Path    string  `json:"path"`
	Binary  bool    `json:"binary"`
	Size    int64   `json:"size"`
	Content *string `json:"content,omitempty"`
}

// readable is a file the viewer can show: a regular or executable blob, or
// a symlink, whose content is its target.
func readable(e gitrepo.Entry) bool {
	return e.IsFile() || e.Mode == "120000"
}

// entry checks the path query parameter and finds it at the rev. It answers
// the request itself and returns ok false when it cannot go on.
func (a *api) entry(w http.ResponseWriter, r *http.Request, what string) (o *opened, e gitrepo.Entry, ok bool) {
	id := r.PathValue("repoId")
	if !gitrepo.ValidID(id) {
		badRequest(w, "repoId must match "+gitrepo.IDPattern)
		return nil, e, false
	}
	q := r.URL.Query()
	rev, path := q.Get("rev"), q.Get("path")
	if rev != "" && !server.ValidRev(rev) {
		badRequest(w, "rev must match "+server.RevPattern)
		return nil, e, false
	}
	if path == "" || !server.ValidPath(path) {
		badRequest(w, "path must be a repository-relative file path")
		return nil, e, false
	}
	if o = a.openRev(w, r, id, rev, what); o == nil {
		return nil, e, false
	}
	commit := a.commit(w, r, o, what)
	if commit == "" {
		return nil, e, false
	}
	e, found, err := o.repo.Lookup(r.Context(), commit, path)
	if err != nil {
		a.d.Fail(w, r, what, err)
		return nil, e, false
	}
	if !found || !readable(e) {
		notFound(w, noSuchPath)
		return nil, e, false
	}
	return o, e, true
}

// file answers one file as JSON. binary is true for a binary blob and for
// one past MaxContentBytes; size is always the real size.
func (a *api) file(w http.ResponseWriter, r *http.Request) {
	const what = "read a file"
	o, e, ok := a.entry(w, r, what)
	if !ok {
		return
	}
	path := r.URL.Query().Get("path")
	data, tooBig, err := o.repo.Cat(r.Context(), e.SHA, e.Size, MaxContentBytes)
	if err != nil {
		a.d.Fail(w, r, what, err)
		return
	}
	if tooBig || loc.IsBinary(data, true) {
		send(w, http.StatusOK, fileResponse{Path: path, Binary: true, Size: e.Size})
		return
	}
	content := string(data)
	send(w, http.StatusOK, fileResponse{Path: path, Size: e.Size, Content: &content})
}

type tooLargeBody struct {
	Error string `json:"error"`
	Size  int64  `json:"size"`
}

// raw answers one file's bytes for a browser to show. The ETag is the blob
// id, so If-None-Match answers 304 without reading the blob. A rev spelled
// as a full commit sha is cached for good; a branch or tag moves and is
// revalidated every time.
func (a *api) raw(w http.ResponseWriter, r *http.Request) {
	const what = "read a raw file"
	o, e, ok := a.entry(w, r, what)
	if !ok {
		return
	}
	path := r.URL.Query().Get("path")
	etag := `"` + e.SHA + `"`
	h := w.Header()
	if matchesETag(strings.Join(r.Header.Values("If-None-Match"), ","), etag) {
		rawHeaders(h, etag, o.asked)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	data, tooBig, err := o.repo.Cat(r.Context(), e.SHA, e.Size, MaxRawBytes)
	if err != nil {
		a.d.Fail(w, r, what, err)
		return
	}
	if tooBig {
		send(w, http.StatusRequestEntityTooLarge, tooLargeBody{"too-large", e.Size})
		return
	}
	contentType, inline := rawTypes[extension(path)]
	if !inline {
		contentType = "application/octet-stream"
		h.Set("Content-Disposition", attachment(path))
	}
	h.Set("Content-Type", contentType)
	rawHeaders(h, etag, o.asked)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// rawHeaders are on every /raw 200 and 304. The cache rule reads the rev as
// spelled: a branch that names the same commit today may not tomorrow.
func rawHeaders(h http.Header, etag, rev string) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", rawCSP)
	h.Set("ETag", etag)
	if commitSHA.MatchString(rev) {
		h.Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "private, no-cache")
	}
}

// matchesETag reports whether If-None-Match names etag (weak or strong, in
// a list) or is *.
func matchesETag(ifNoneMatch, etag string) bool {
	if strings.TrimSpace(ifNoneMatch) == "" {
		return false
	}
	for _, candidate := range strings.Split(ifNoneMatch, ",") {
		tag := strings.TrimPrefix(strings.TrimSpace(candidate), "W/")
		if tag == "*" || tag == etag {
			return true
		}
	}
	return false
}

// extension is the lower-case extension of the path's last segment.
func extension(path string) string {
	name := path[strings.LastIndexByte(path, '/')+1:]
	dot := strings.LastIndexByte(name, '.')
	if dot < 0 {
		return ""
	}
	return strings.ToLower(name[dot+1:])
}

// attachment is `attachment; filename="<basename>"`, with the quoted name
// kept to printable ASCII without quotes or backslashes, so no path can
// break out of the header. A name that needed changing also carries its
// exact spelling as an RFC 5987 filename*.
func attachment(path string) string {
	name := path[strings.LastIndexByte(path, '/')+1:]
	var safe strings.Builder
	// Java walks UTF-16 code units; one '_' per unit keeps the same answer.
	for _, c := range name {
		if c >= 0x10000 {
			safe.WriteString("__")
			continue
		}
		if c < 0x20 || c > 0x7e || c == '"' || c == '\\' {
			safe.WriteByte('_')
			continue
		}
		safe.WriteRune(c)
	}
	header := `attachment; filename="` + safe.String() + `"`
	if safe.String() != name {
		header += "; filename*=UTF-8''" + javaURLEncode(name)
	}
	return header
}

// javaURLEncode is Java's URLEncoder.encode in UTF-8, with a space as %20.
func javaURLEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '-', c == '*', c == '_':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
