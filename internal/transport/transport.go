// Package transport serves git's smart HTTP protocol (v0, v1 and v2) by
// running `git http-backend` as a CGI program against the repository on
// disk. The pack bytes stream through; nothing is buffered in this process.
package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cgi"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/hooks"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
)

// The three smart-HTTP operations.
const (
	InfoRefs    = "info/refs"
	UploadPack  = "git-upload-pack"
	ReceivePack = "git-receive-pack"
)

// Backend runs git http-backend.
type Backend struct {
	// Git is the git binary.
	Git string
	// ReposDir holds the repositories (GIT_PROJECT_ROOT).
	ReposDir string
	// StateDir holds one scratch directory per push.
	StateDir string
	// HooksDir holds the hook scripts (core.hooksPath).
	HooksDir string
	// HookBin is the binary the hook scripts exec.
	HookBin string
	// PushToken is what -o qits.token= must match.
	PushToken string
	// MaxNegotiation bounds a fetch negotiation body.
	MaxNegotiation int64
	// PackReuse is pack.allowPackReuse for upload-pack: "multi" where git
	// has it (2.44 on), else "true". Empty is "true".
	PackReuse string
	Log       *slog.Logger
}

// Push is what a receive-pack request was decided to be allowed, before git
// starts: the credential's scope and the ref the seatbelt protects.
type Push struct {
	Scope        refrules.Scope
	ProtectedRef string
	// Record is written to the push's state directory (RecordFile) before
	// git starts, so a restart can replay what the push moved.
	Record []byte
	// Announce is told what the push moved, after git has finished and
	// before the response ends and the state directory goes. Its work must
	// be durable when it returns; an error keeps the state directory, so a
	// later Recover announces the push again.
	Announce func(Received) error
	// Name is the repository's name in the log and in a refusal; empty is its
	// id in the log.
	Name string
}

// Received is what one push moved.
type Received struct {
	// PushID names the push: its state directory's name. Event ids derive
	// from it, so a replay publishes the same ids again.
	PushID string
	Moves  []refrules.Command
}

// A push's state directory is made as TmpPrefix*, locked, then renamed to
// PushPrefix*; only the latter is the recovery's to look at.
const (
	TmpPrefix  = ".push-tmp-"
	PushPrefix = "push-"
)

// RecordFile is Push.Record in a push's state directory.
const RecordFile = "record.json"

// LockFile is held (flock) by the process serving the push, for as long as
// it runs. Recovery leaves a locked directory alone.
const LockFile = "lock"

// Serve answers one smart-HTTP request against repo. op is InfoRefs,
// UploadPack or ReceivePack; push is required for ReceivePack. It returns
// the refs a push moved, read after git has finished.
func (b *Backend) Serve(w http.ResponseWriter, r *http.Request, repo *gitrepo.Repo, op string, push *Push, user string) ([]refrules.Command, error) {
	switch op {
	case InfoRefs:
		service := r.URL.Query().Get("service")
		if service != UploadPack && service != ReceivePack {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "only smart HTTP is supported")
			return nil, nil
		}
		if service == ReceivePack && push == nil {
			push = &Push{Scope: refrules.Nothing()}
		}
	case UploadPack:
		if b.MaxNegotiation > 0 {
			r.Body = http.MaxBytesReader(w, r.Body, b.MaxNegotiation)
		}
	case ReceivePack:
		if push == nil {
			push = &Push{Scope: refrules.Nothing()}
		}
	default:
		http.NotFound(w, r)
		return nil, nil
	}

	env := b.env(user, hidesReserved(r, op))
	state := ""
	keep := false
	if op == ReceivePack {
		// Made under a name the recovery ignores, locked, and only then named
		// push-*: the recovery never sees an unlocked push of a live process.
		tmp, err := os.MkdirTemp(b.StateDir, TmpPrefix)
		if err != nil {
			return nil, err
		}
		lock, err := os.OpenFile(filepath.Join(tmp, LockFile), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			os.RemoveAll(tmp)
			return nil, err
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			os.RemoveAll(tmp)
			return nil, err
		}
		dir := filepath.Join(b.StateDir, PushPrefix+strings.TrimPrefix(filepath.Base(tmp), TmpPrefix))
		if err := os.Rename(tmp, dir); err != nil {
			os.RemoveAll(tmp)
			return nil, err
		}
		defer func() {
			if !keep {
				os.RemoveAll(dir)
			}
		}()
		state = dir
		if push.Record != nil {
			if err := writeSynced(filepath.Join(dir, RecordFile), push.Record); err != nil {
				return nil, err
			}
		}
		scope, err := json.Marshal(push.Scope)
		if err != nil {
			return nil, err
		}
		env = append(env,
			hooks.EnvState+"="+state,
			hooks.EnvScope+"="+string(scope),
			hooks.EnvProtectedRef+"="+push.ProtectedRef,
			hooks.EnvPushToken+"="+b.PushToken,
			hooks.EnvRepository+"="+push.Name,
		)
	}

	// The credential stays here: git and its hooks get the decision, never
	// the token.
	req := r.Clone(r.Context())
	req.Header.Del("Authorization")
	req.Header.Del("Cookie")
	req.URL.Path = "/" + repo.ID + ".git/" + op
	req.URL.RawPath = ""
	// A large push arrives chunked. net/http/cgi refuses a chunked body, but
	// git http-backend reads to the end of its input when CONTENT_LENGTH is
	// absent, so hand the body over as one of unknown length.
	if len(req.TransferEncoding) > 0 {
		req.TransferEncoding = nil
		req.ContentLength = -1
	}
	handler := &cgi.Handler{
		Path:   b.Git,
		Args:   []string{"http-backend"},
		Dir:    repo.Dir,
		Env:    env,
		Stderr: logWriter{b.log(), repo.ID},
	}
	if op != ReceivePack {
		handler.ServeHTTP(w, req)
		return nil, nil
	}
	handler.ServeHTTP(deaf{w}, req)
	b.logRefused(cmp.Or(push.Name, repo.ID), sanitize(user), hooks.Refused(state))
	moved, err := hooks.Received(state)
	if err != nil {
		keep = true // what moved may be read later
		return nil, err
	}
	if push.Announce != nil && len(moved) > 0 {
		if err := push.Announce(Received{PushID: filepath.Base(state), Moves: moved}); err != nil {
			keep = true
			b.log().Error("a push's events are not stored; its record is kept for a replay", "repository", repo.ID, "push", filepath.Base(state), "error", err)
		}
	}
	return moved, nil
}

// hidesReserved reports whether git leaves the host's own refs (qits-5025) out
// of what it advertises. Protocols v0 and v1 and every push list all refs
// before the client says what it wants, so there they are left out: they only
// ever grow in number. In protocol v2 the client names the prefixes it asks
// for, and a clone or fetch asks for branches and tags; there they stay, so
// that a kept commit is fetched by its ref. Of a push only the advertisement
// is concerned: moving such a ref is for the hooks to refuse and to log.
func hidesReserved(r *http.Request, op string) bool {
	if op == ReceivePack {
		return false
	}
	if op == InfoRefs && r.URL.Query().Get("service") == ReceivePack {
		return true
	}
	return !slices.Contains(strings.Split(r.Header.Get("Git-Protocol"), ":"), "version=2")
}

// The most refs a refusal's line names, and the longest reason it gives.
const (
	loggedRefs   = 5
	loggedReason = 500
)

// logRefused writes one line per rule that refused a push: usually one, two
// only when single refs were refused for different rules. A caller's error is
// INFO, as the server's other refusals are; a check of this host that broke
// is WARN. A workspace's daemon tries a refused push again with growing
// pauses, and each try is a push, so it has its line.
func (b *Backend) logRefused(repository, subject string, refusals []hooks.Refusal) {
	byRule := map[string]*hooks.Refusal{}
	var order []*hooks.Refusal
	for _, r := range refusals {
		if same := byRule[r.Rule]; same != nil {
			same.Refs = append(same.Refs, r.Refs...)
			continue
		}
		byRule[r.Rule] = &r
		order = append(order, &r)
	}
	for _, r := range order {
		level := slog.LevelInfo
		if r.Rule == hooks.RuleNoVerdict || r.Rule == hooks.RuleHookFailed {
			level = slog.LevelWarn
		}
		branches := make([]string, 0, loggedRefs)
		for _, ref := range r.Refs[:min(loggedRefs, len(r.Refs))] {
			branches = append(branches, strings.TrimPrefix(ref, "refs/heads/"))
		}
		branch := strings.Join(branches, ", ")
		if more := len(r.Refs) - loggedRefs; more > 0 {
			branch += fmt.Sprintf(" and %d more", more)
		}
		attrs := []any{"repository", repository, "branch", branch, "subject", subject, "rule", r.Rule}
		if r.Reason != "" {
			attrs = append(attrs, "reason", strings.ToValidUTF8(r.Reason[:min(loggedReason, len(r.Reason))], ""))
		}
		if r.Commits > 0 {
			attrs = append(attrs, "commits", r.Commits, "commit", r.Commit)
		}
		b.log().Log(context.Background(), level, "push refused", attrs...)
	}
}

// deaf writes to a caller who may have left. cgi closes git's output when a
// write fails, and git, which moves the refs before it reports them, then dies
// of its report before it runs post-receive: nobody would know what moved.
type deaf struct{ http.ResponseWriter }

func (d deaf) Write(p []byte) (int, error) {
	_, _ = d.ResponseWriter.Write(p)
	return len(p), nil
}

func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (b *Backend) env(user string, hideReserved bool) []string {
	config := [][2]string{
		{"core.hooksPath", b.HooksDir},
		{"http.receivepack", "true"},
		{"http.uploadpack", "true"},
		{"receive.advertisePushOptions", "true"},
		{"uploadpack.allowFilter", "true"},
		{"uploadpack.allowAnySHA1InWant", "true"},
		{"safe.directory", "*"},
		// Small and steady memory is the point of this service. Each request
		// gets one pack thread and bounded caches, and a blob above 8 MiB is
		// sent as it is stored rather than searched for deltas.
		{"pack.threads", "1"},
		{"pack.windowMemory", "64m"},
		{"pack.deltaCacheSize", "16m"},
		{"core.deltaBaseCacheLimit", "16m"},
		{"core.packedGitLimit", "16m"},
		{"core.packedGitWindowSize", "1m"},
		{"core.bigFileThreshold", "8m"},
		// A clone of a repacked repository sends the bitmapped pack as it is
		// stored, instead of counting and compressing every object.
		{"pack.useBitmaps", "true"},
		{"pack.allowPackReuse", cmp.Or(b.PackReuse, "true")},
	}
	if hideReserved {
		config = append(config, [2]string{"transfer.hideRefs", strings.TrimSuffix(refrules.ReservedPrefix, "/")})
	}
	env := []string{
		"GIT_PROJECT_ROOT=" + b.ReposDir,
		"GIT_HTTP_EXPORT_ALL=1",
		"GIT_CONFIG_NOSYSTEM=1",
		"REMOTE_USER=" + sanitize(user),
		"HOME=" + b.StateDir,
		hooks.EnvBin + "=" + b.HookBin,
		"GIT_CONFIG_COUNT=" + strconv.Itoa(len(config)),
	}
	for i, kv := range config {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return env
}

func sanitize(user string) string {
	if user == "" {
		return "anonymous"
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, user)
}

func (b *Backend) log() *slog.Logger {
	if b.Log != nil {
		return b.Log
	}
	return slog.Default()
}

// logWriter sends git's stderr to the log, one record per write.
type logWriter struct {
	log  *slog.Logger
	repo string
}

func (l logWriter) Write(p []byte) (int, error) {
	if msg := strings.TrimSpace(string(p)); msg != "" {
		l.log.Info("git http-backend", "repository", l.repo, "stderr", msg)
	}
	return len(p), nil
}
