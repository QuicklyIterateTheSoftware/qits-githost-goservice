// Package transport serves git's smart HTTP protocol (v0, v1 and v2) by
// running `git http-backend` as a CGI program against the repository on
// disk. The pack bytes stream through; nothing is buffered in this process.
package transport

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cgi"
	"os"
	"strconv"
	"strings"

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
}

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

	env := b.env(user)
	state := ""
	if op == ReceivePack {
		dir, err := os.MkdirTemp(b.StateDir, "push-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		state = dir
		scope, err := json.Marshal(push.Scope)
		if err != nil {
			return nil, err
		}
		env = append(env,
			hooks.EnvState+"="+state,
			hooks.EnvScope+"="+string(scope),
			hooks.EnvProtectedRef+"="+push.ProtectedRef,
			hooks.EnvPushToken+"="+b.PushToken,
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
	handler.ServeHTTP(w, req)
	if op != ReceivePack {
		return nil, nil
	}
	return hooks.Received(state)
}

func (b *Backend) env(user string) []string {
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
