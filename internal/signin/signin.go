// Package signin is the remote sign-in terminal (qits-3386; qits-projects'
// RemoteLoginSessions and RemoteLoginSession): an interactive `git push` of
// a repository's main to its backup twin, in a terminal of its own, so git
// asks for a username and password and the credential store keeps what the
// forge took. Every later backup to that forge then signs in with it.
//
// One session per repository at most. A client attaches with the output so
// far replayed; the session outlives a client that goes away, for Linger,
// so a reconnect resumes the same prompt. It ends when git exits, or when
// Linger passes with no client. A session being hung up takes no client:
// the next one starts a fresh session (qits-5084).
//
// The terminal is a pseudo-terminal this process opens itself. The child's
// end is opened with O_NOCTTY, so this process never takes it as its own
// controlling terminal (qits-projects' service did, as PID 1 in its
// container, and the session's hang-up then stopped the service); the
// child takes it in a session of its own (setsid, TIOCSCTTY).
package signin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
)

// The terminal's size until the client reports its own.
const (
	initialColumns = 80
	initialRows    = 24
	// ringBytes bounds the output kept for replay.
	ringBytes = 256 << 10
	// grace is how long a terminated git has to exit after the hang-up.
	grace = 2 * time.Second
)

// Sink receives a session's output. Write must not block for long.
type Sink interface {
	Write(text string)
}

// ErrNoRemote is a repository without a backup twin: there is nothing to
// sign in to.
var ErrNoRemote = errors.New("Repository has no backup remote configured; configure one before signing in.")

// Sessions is the registry of live sign-in terminals, by repository.
//
// Neither lock is ever taken while holding the other: r.mu guards the
// registry, s.mu a session, and a sink's Write (up to the websocket's
// write timeout) runs under s.mu only, so it never holds up the registry.
type Sessions struct {
	Rows  *repositories.Rows
	Repos *gitrepo.Store
	Git   *forge.Git
	// Linger is how long a session with no client lives on.
	Linger time.Duration
	Log    *slog.Logger

	mu   sync.Mutex
	live map[string]*session
}

// session is one repository's terminal: git on the child's end, this
// process on the master.
type session struct {
	id     string
	master *os.File
	cmd    *exec.Cmd
	owner  *Sessions

	mu      sync.Mutex
	ring    [][]byte
	size    int
	clients map[*Handle]func(code int)
	// ending is a session whose termination has begun (the linger ran
	// out, or Close): it takes no client and leaves the registry.
	ending bool
	done   bool
	code   int
	linger *time.Timer
}

// Handle is one client's attachment: input, resize and detach reach the
// session it attached to, never a newer one of the same repository.
type Handle struct {
	s    *session
	sink Sink
}

// Open attaches sink to id's terminal, starting one when none runs. The
// output so far is replayed first. onEnd is called with git's exit code
// when the session ends (at once for one that has ended). The error is
// repositories.ErrNotFound, ErrNoRemote, or why git could not start.
//
// A session found ending refuses the client; it is dropped from the
// registry, if still there, and a fresh one starts.
func (r *Sessions) Open(ctx context.Context, id string, sink Sink, onEnd func(code int)) (*Handle, error) {
	for {
		r.mu.Lock()
		s := r.live[id]
		if s == nil {
			var err error
			if s, err = r.spawn(ctx, id); err != nil {
				r.mu.Unlock()
				return nil, err
			}
			if r.live == nil {
				r.live = map[string]*session{}
			}
			r.live[id] = s
			go s.read()
		}
		r.mu.Unlock()
		if h := s.attach(sink, onEnd); h != nil {
			return h, nil
		}
		r.drop(s)
	}
}

// drop takes s out of the registry, unless a newer session holds its slot.
func (r *Sessions) drop(s *session) {
	r.mu.Lock()
	if r.live[s.id] == s {
		delete(r.live, s.id)
	}
	r.mu.Unlock()
}

// Live reports whether id has a session that takes clients.
func (r *Sessions) Live(id string) bool {
	r.mu.Lock()
	s := r.live[id]
	r.mu.Unlock()
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.ending && !s.done
}

// Close ends every session: each leaves the registry and takes no client
// from then on.
func (r *Sessions) Close() {
	r.mu.Lock()
	all := make([]*session, 0, len(r.live))
	for id, s := range r.live {
		all = append(all, s)
		delete(r.live, id)
	}
	r.mu.Unlock()
	for _, s := range all {
		s.mu.Lock()
		s.ending = true
		s.mu.Unlock()
		s.terminate()
	}
}

func (r *Sessions) spawn(ctx context.Context, id string) (*session, error) {
	row, err := r.Rows.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if row.BackupURL == nil || strings.TrimSpace(*row.BackupURL) == "" {
		return nil, ErrNoRemote
	}
	url := *row.BackupURL
	if r.Git.Check(url) != nil {
		return nil, errors.New("The stored backup remote is not one this host pushes to.")
	}
	repo, err := r.Repos.Open(id)
	if err != nil {
		r.Log.Error("a sign-in terminal could not read the repository", "repository", id, "error", err)
		return nil, fmt.Errorf("The git host cannot read repository %s now.", id)
	}
	if repo == nil {
		return nil, fmt.Errorf("The git host holds no repository %s.", id)
	}
	branch := ""
	if row.MainBranch != nil {
		branch = strings.TrimSpace(*row.MainBranch)
	}
	if branch == "" {
		if branch, err = repo.DefaultBranch(ctx); err != nil {
			return nil, fmt.Errorf("The main branch could not be read: %w", err)
		}
	}
	if !gitrepo.BranchName(branch) {
		return nil, fmt.Errorf("The main branch %q is not a branch name git takes.", branch)
	}
	master, child, err := openPTY()
	if err != nil {
		return nil, fmt.Errorf("Failed to start the sign-in terminal: %w", err)
	}
	defer child.Close()
	ref := "refs/heads/" + branch
	// Not bound to ctx: the session outlives the request that opened it.
	cmd := r.Git.Command(context.WithoutCancel(ctx), repo.Dir, true, "push", "--end-of-options", url, ref+":"+ref)
	cmd.Env = append(cmd.Env, "TERM=xterm-256color")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = child, child, child
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	cmd.Cancel = nil
	if err := cmd.Start(); err != nil {
		master.Close()
		return nil, fmt.Errorf("Failed to start the sign-in terminal: %w", err)
	}
	s := &session{id: id, master: master, cmd: cmd, owner: r, clients: map[*Handle]func(int){}}
	s.keep([]byte("Signing in to " + url + "\r\ngit will prompt for a username and password — use a scoped personal access" +
		" token (PAT) rather than your account password. Successful credentials are stored for every later push" +
		" and backup to this host.\r\n\r\n"))
	r.Log.Info("sign-in terminal started", "repository", id, "remote", url)
	return s, nil
}

// openPTY opens a pseudo-terminal: the master for this process and the
// child's end, opened with O_NOCTTY.
func openPTY() (master, child *os.File, err error) {
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	fd := int(m.Fd())
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err == nil {
		err = unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0)
	}
	if err == nil {
		child, err = os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	}
	if err == nil {
		err = unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Col: initialColumns, Row: initialRows})
	}
	if err != nil {
		m.Close()
		if child != nil {
			child.Close()
		}
		return nil, nil, err
	}
	return m, child, nil
}

// keep adds output to the replay ring, dropping the oldest beyond ringBytes.
func (s *session) keep(b []byte) {
	s.ring = append(s.ring, b)
	s.size += len(b)
	for s.size > ringBytes && len(s.ring) > 1 {
		s.size -= len(s.ring[0])
		s.ring = s.ring[1:]
	}
}

// read drains the terminal to the clients until git exits, then ends the
// session.
func (s *session) read() {
	buf := make([]byte, 8192)
	for {
		n, err := s.master.Read(buf)
		if n > 0 {
			chunk := append([]byte(nil), buf[:n]...)
			s.mu.Lock()
			s.keep(chunk)
			sinks := make([]Sink, 0, len(s.clients))
			for h := range s.clients {
				sinks = append(sinks, h.sink)
			}
			s.mu.Unlock()
			for _, sink := range sinks {
				sink.Write(string(chunk))
			}
		}
		if err != nil {
			break
		}
	}
	code := 0
	if err := s.cmd.Wait(); err != nil {
		code = -1
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		}
	}
	s.master.Close()
	s.finish(code)
}

// finish ends the session: it leaves the registry (unless a fresh one
// holds its slot already), then every client hears the exit code.
func (s *session) finish(code int) {
	r := s.owner
	r.drop(s)
	s.mu.Lock()
	s.done, s.code = true, code
	if s.linger != nil {
		s.linger.Stop()
	}
	ends := make([]func(int), 0, len(s.clients))
	for _, end := range s.clients {
		ends = append(ends, end)
	}
	s.clients = map[*Handle]func(int){}
	s.mu.Unlock()
	r.Log.Info("sign-in terminal ended", "repository", s.id, "code", code)
	for _, end := range ends {
		end(code)
	}
}

// attach adds a client with the output so far replayed, or answers nil for
// a session that is ending. The replay is written under s.mu, so no later
// output reaches the sink before it.
func (s *session) attach(sink Sink, onEnd func(int)) *Handle {
	h := &Handle{s: s, sink: sink}
	s.mu.Lock()
	if s.ending {
		s.mu.Unlock()
		return nil
	}
	replay := make([]byte, 0, s.size)
	for _, b := range s.ring {
		replay = append(replay, b...)
	}
	done, code := s.done, s.code
	if !done {
		if s.linger != nil {
			s.linger.Stop()
			s.linger = nil
		}
		s.clients[h] = onEnd
	}
	sink.Write(string(replay))
	s.mu.Unlock()
	if done {
		onEnd(code)
	}
	return h
}

// Input types into the terminal.
func (h *Handle) Input(data []byte) {
	_, _ = h.s.master.Write(data)
}

// Resize sets the terminal's size; nonsense sizes are ignored.
func (h *Handle) Resize(cols, rows int) {
	if cols <= 0 || rows <= 0 || cols > 1000 || rows > 1000 {
		return
	}
	_ = unix.IoctlSetWinsize(int(h.s.master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: uint16(cols), Row: uint16(rows)})
}

// Detach takes the client off the session. The last client to go arms the
// linger: the session ends unless one attaches within Linger. Once the
// linger decides, the session is ending: it takes no client, so one that
// comes too late starts a fresh session instead of hearing this one's end.
func (h *Handle) Detach() {
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.clients[h]; !ok {
		return
	}
	delete(s.clients, h)
	if len(s.clients) == 0 && !s.done && !s.ending {
		var timer *time.Timer
		timer = time.AfterFunc(s.owner.Linger, func() {
			s.mu.Lock()
			current := s.linger == timer && len(s.clients) == 0 && !s.done && !s.ending
			if current {
				s.ending = true
			}
			s.mu.Unlock()
			if current {
				s.owner.drop(s)
				s.owner.Log.Info("ending an unattended sign-in terminal", "repository", s.id)
				s.terminate()
			}
		})
		s.linger = timer
	}
}

// terminate hangs git up and kills it if it does not go within grace; the
// reader then ends the session.
func (s *session) terminate() {
	pid := s.cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		for i := 0; i < int(grace/(50*time.Millisecond)); i++ {
			s.mu.Lock()
			d := s.done
			s.mu.Unlock()
			if d {
				close(done)
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		close(done)
	}()
	<-done
}
