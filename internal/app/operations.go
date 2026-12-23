package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
)

// What the operations of docs/openapi.yml share: their gate, their bodies and their refusals.

// Gate lets the roles of an operation in, each time qits:system too (access.Require). One whose
// roles are nil is open to everyone.
func (d *Deps) Gate(roles map[apicall.Operation][]string) apicall.Gate {
	return func(op apicall.Operation, next http.Handler) http.Handler {
		admitted, ok := roles[op]
		switch {
		case !ok:
			panic("the operation " + op.ID + " has no roles")
		case admitted == nil:
			return next
		}
		return d.Auth.Require(admitted...)(watchBody(next))
	}
}

// Refusal is an answer other than the asked one: a status, the code the APIs put in error, and a
// sentence, which may be missing.
type Refusal struct {
	Status       int
	Code, Detail string
}

func (r *Refusal) Error() string { return r.Code + ": " + r.Detail }

func (r *Refusal) body() apigen.PrimitiveError {
	return apigen.PrimitiveError{Error: r.Code, Detail: r.Detail}
}

// Refuse is a Refusal.
func Refuse(status int, code, detail string) error { return &Refusal{status, code, detail} }

// BadRequest is the refusal of a call that is not of its form.
func BadRequest(detail string) error {
	return Refuse(http.StatusBadRequest, "bad-request", detail)
}

// Refusals are an operation's answers for the statuses a Refusal may have. One of another status
// is a fault: docs/openapi.yml has to name it first.
type Refusals[A any] map[int]func(apigen.PrimitiveError) A

// Of is the answer of an operation that ended in err.
func (rs Refusals[A]) Of(answer A, err error) (A, error) {
	var r *Refusal
	if errors.As(err, &r) && rs[r.Status] != nil {
		return rs[r.Status](r.body()), nil
	}
	return answer, err
}

type fault struct {
	what string
	err  error
}

func (f *fault) Error() string { return f.what + " failed: " + f.err.Error() }

func (f *fault) Unwrap() error { return f.err }

// Fault is an error the caller cannot put right: a 500 without a body, logged with what failed.
func Fault(what string, err error) error { return &fault{what, err} }

// Failed logs why r failed. The 500 has no body.
func (d *Deps) Failed(r *http.Request, err error) any {
	what := "answer a request"
	var f *fault
	if errors.As(err, &f) {
		what, err = f.what, f.err
	}
	d.LogFailure(r.Context(), what+" failed", err)
	return nil
}

// Answer answers err for a handler that writes its answers itself.
func (d *Deps) Answer(w http.ResponseWriter, r *http.Request, err error) {
	var refused *Refusal
	if errors.As(err, &refused) {
		JSON(w, refused.Status, refused.body())
		return
	}
	d.Failed(r, err)
	w.WriteHeader(http.StatusInternalServerError)
}

// Instant is an instant in the digits it has: a time.Time would drop the zeros at its end.
func Instant(at *string) json.RawMessage {
	if at == nil {
		return nil
	}
	return json.RawMessage(`"` + *at + `"`)
}

// watched is a request's body, which keeps its first character that is no space, and why it could
// not be read to its end.
type watched struct {
	io.ReadCloser
	first byte
	err   error
	query url.Values
}

func (b *watched) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	for i := 0; i < n && b.first == 0; i++ {
		if c := p[i]; c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			b.first = c
		}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		b.err = err
	}
	return n, err
}

type watchedKey struct{}

func watchBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			body := &watched{ReadCloser: r.Body, query: r.URL.Query()}
			r = r.WithContext(context.WithValue(r.Context(), watchedKey{}, body))
			r.Body = body
		}
		next.ServeHTTP(w, r)
	})
}

// QueryText is a query parameter as the caller wrote it. An operation that removes something reads
// its flag so: only the one word it always took may count.
func QueryText(ctx context.Context, name string) string {
	body, _ := ctx.Value(watchedKey{}).(*watched)
	if body == nil {
		return ""
	}
	return body.query.Get(name)
}

// Body is what a caller sent, as Read tells the operations.
type Body[T any] struct {
	Value T
	// First is the body's first character that is no space, 0 when it has none.
	First byte
	// Unread is why the body could not be read to its end, and Err why it is no T.
	Unread, Err error
}

// Read reads the body of a generated call, whose Body function read is. The operations tell more
// refusals apart than its error does.
func Read[T any](ctx context.Context, read func(limit int64) (T, error), limit int64) Body[T] {
	v, err := read(limit)
	body, _ := ctx.Value(watchedKey{}).(*watched)
	if body == nil {
		body = &watched{}
	}
	out := Body[T]{Value: v, First: body.first}
	var tooLarge *http.MaxBytesError
	switch {
	case body.err != nil:
		out.Unread = body.err
	case errors.As(err, &tooLarge):
		out.Unread = err
	default:
		out.Err = shown(err)
	}
	return out
}

// bodyNames are the names callers know the bodies by, from the detail of a body with a member of
// another type.
var bodyNames = map[string]string{
	"AdoptProjectRepository": "catalog.adoptBody", "Author": "refs.author", "BackupResetRequest": "backups.resetBody",
	"CommitRequest": "refs.commitRequest", "CreateProjectRepository": "catalog.createBody", "MergeRequest": "refs.mergeRequest",
	"ProjectRepositoriesDeleteRequest": "catalog.deleteAllBody", "ProjectWrapperRequest": "catalog.wrapperBody",
	"RenameProjectRepository": "catalog.renameBody", "RepositoryRowBackup": "records.backupBody", "RepositoryRowWrite": "records.upsertBody",
	"Resolution": "refs.resolution", "RestoreProjectRepository": "archives.restoreBody", "SetMainBranch": "catalog.mainBranchBody",
	"ShortSlugRequest": "records.shortSlugBody", "TagRequest": "refs.tagRequest",
}

func shown(err error) error {
	var wrong *json.UnmarshalTypeError
	if !errors.As(err, &wrong) {
		return err
	}
	if name, ok := bodyNames[wrong.Struct]; ok {
		in, short, _ := strings.Cut(name, ".")
		if in == "refs" { // these are told without the body's name
			short = ""
		}
		wrong.Struct = short
	}
	text := wrong.Error()
	if name, ok := bodyNames[wrong.Type.Name()]; ok {
		text = strings.Replace(text, wrong.Type.String(), name, 1)
	}
	return errors.New(text)
}

// Object is the body of a call that has to be a JSON object. unread is the sentence for a body
// that cannot be read, up to why.
func Object[T any](ctx context.Context, read func(limit int64) (T, error), limit int64, unread string) (T, error) {
	b := Read(ctx, read, limit)
	switch {
	case b.Unread != nil:
		return b.Value, BadRequest(unread + b.Unread.Error())
	case b.First != '{':
		return b.Value, BadRequest("the body must be a JSON object")
	case b.Err != nil:
		return b.Value, BadRequest("the body is not valid JSON: " + b.Err.Error())
	}
	return b.Value, nil
}

// AnyCase is the member name of a body, called in for its errors, that is a string or null in the
// document's enum in any case.
func AnyCase(raw json.RawMessage, in, name string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	var v *string
	if err := json.Unmarshal(raw, &v); err != nil {
		var wrong *json.UnmarshalTypeError
		if errors.As(err, &wrong) {
			wrong.Struct, wrong.Field = in, name
		}
		return nil, BadRequest("the body is not valid JSON: " + err.Error())
	}
	return v, nil
}
