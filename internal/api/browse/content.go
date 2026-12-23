package browse

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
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

// The shapes of the API, as docs/openapi.yml has them.
type (
	treeResponse = apigen.RepositoryTree
	fileResponse = apigen.RepositoryFile
)

// tree answers every file path at a rev in one read, in git's tree order.
// Directories are implied by the paths. A submodule gitlink is left out: it
// has nothing to show here.
func (a *api) tree(ctx context.Context, call apigen.GetRepositoryTreeCall) (none apigen.GetRepositoryTreeAnswer, _ error) {
	const what = "list the tree"
	o, err := a.open(ctx, call.RepoID(), call.Rev(), what)
	if err != nil {
		return none, err
	}
	commit, err := a.commit(ctx, o, what)
	if err != nil {
		return none, err
	}
	entries, err := o.repo.List(ctx, commit, true)
	if err != nil {
		return none, app.Fault(what, err)
	}
	out := treeResponse{Rev: o.rev, CommitSha: commit, Paths: []string{}}
	for _, e := range entries {
		if e.Type != "commit" {
			out.Paths = append(out.Paths, e.Path)
		}
	}
	return apigen.GetRepositoryTree200(out), nil
}

// readable is a file the viewer can show: a regular or executable blob, or
// a symlink, whose content is its target.
func readable(e gitrepo.Entry) bool {
	return e.IsFile() || e.Mode == "120000"
}

// entry checks the path query parameter and finds it at the rev.
func (a *api) entry(ctx context.Context, id, rev, path, what string) (o *opened, e gitrepo.Entry, err error) {
	if !gitrepo.ValidID(id) {
		return nil, e, badRequest("repoId must match " + gitrepo.IDPattern)
	}
	if rev != "" && !server.ValidRev(rev) {
		return nil, e, badRequest("rev must match " + server.RevPattern)
	}
	if path == "" || !server.ValidPath(path) {
		return nil, e, badRequest("path must be a repository-relative file path")
	}
	if o, err = a.openRev(ctx, id, rev, what); err != nil {
		return nil, e, err
	}
	commit, err := a.commit(ctx, o, what)
	if err != nil {
		return nil, e, err
	}
	e, found, err := o.repo.Lookup(ctx, commit, path)
	if err != nil {
		return nil, e, app.Fault(what, err)
	}
	if !found || !readable(e) {
		return nil, e, notFound(noSuchPath)
	}
	return o, e, nil
}

// file answers one file as JSON. binary is true for a binary blob and for
// one past MaxContentBytes; size is always the real size.
func (a *api) file(ctx context.Context, call apigen.GetRepositoryFileCall) (none apigen.GetRepositoryFileAnswer, _ error) {
	const what = "read a file"
	path := call.Path()
	o, e, err := a.entry(ctx, call.RepoID(), call.Rev(), path, what)
	if err != nil {
		return none, err
	}
	data, tooBig, err := o.repo.Cat(ctx, e.SHA, e.Size, MaxContentBytes)
	if err != nil {
		return none, app.Fault(what, err)
	}
	if tooBig || loc.IsBinary(data, true) {
		return apigen.GetRepositoryFile200(fileResponse{Path: path, Binary: true, Size: e.Size}), nil
	}
	return apigen.GetRepositoryFile200(fileResponse{Path: path, Size: e.Size, Content: string(data), Binary: false}), nil
}

type tooLargeBody struct {
	Error string `json:"error"`
	Size  int64  `json:"size"`
}

// GetRaw answers one file's bytes for a browser to show. The ETag is the blob
// id, so If-None-Match answers 304 without reading the blob. A rev spelled
// as a full commit sha is cached for good; a branch or tag moves and is
// revalidated every time.
func (a *api) GetRaw(w http.ResponseWriter, r *http.Request) {
	const what = "read a raw file"
	q := r.URL.Query()
	path := q.Get("path")
	o, e, err := a.entry(r.Context(), r.PathValue("repoId"), q.Get("rev"), path, what)
	if err != nil {
		a.failed(w, r, err)
		return
	}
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
