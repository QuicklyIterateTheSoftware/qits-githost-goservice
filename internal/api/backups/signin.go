package backups

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// writeTimeout bounds one frame to a client; a client that takes longer
// is dropped, so it cannot hold the terminal up.
const writeTimeout = 10 * time.Second

// message is what a client sends: {"type":"data","data":…} for keys,
// {"type":"resize","cols":N,"rows":M} for its size.
type message struct {
	Type string `json:"type"`
	Data string `json:"data"`
	Cols *int   `json:"cols"`
	Rows *int   `json:"rows"`
}

// conn is one client's websocket as the terminal's sink.
type conn struct {
	ws     *websocket.Conn
	ctx    context.Context
	mu     sync.Mutex
	closed bool
}

// Write sends text as a text frame; a client that cannot take it is
// closed.
func (c *conn) Write(text string) {
	if text == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, writeTimeout)
	defer cancel()
	if err := c.ws.Write(ctx, websocket.MessageText, []byte(text)); err != nil {
		c.closed = true
		_ = c.ws.CloseNow()
	}
}

// close sends a last line, then closes normally (1000).
func (c *conn) close(last string) {
	c.Write(last)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		_ = c.ws.Close(websocket.StatusNormalClosure, "")
	}
}

// note is a line of the terminal's own, in yellow.
func note(text string) string { return "\r\n\x1b[33m" + text + "\x1b[0m\r\n" }

// remoteLogin is the sign-in terminal over a websocket (qits-projects'
// RemoteLoginTerminalSocket): the server sends the terminal's output as
// text frames, then an exit note and a normal close, the client's cue to
// read the sync status again. Opening attaches to the repository's live
// session, or starts one; closing only detaches.
//
// Stricter than qits-projects, which admits any qits:admin or
// qits:admin-agent bearer: the session replaces the shared credential
// every backup to that forge signs in with, so only a verified person (a
// person's qits CLI token, which the landing app's qits-spa sign-in gets
// too), an admin agent's own token (qits-5558) or qits:system may open it.
//
// A browser cannot set Authorization on a websocket: it offers the
// subprotocols qits.bearer and then its bearer (qits-3502). The gate
// (qits-integrations-golib auth.Normalizer) moves that token into
// Authorization before any check here, so it meets exactly the checks the
// CLI's header does, and leaves qits.bearer offered, which the upgrade
// selects: the token is never echoed.
func (a *api) remoteLogin(w http.ResponseWriter, r *http.Request) {
	if !originAdmitted(r) {
		a.d.Answer(w, r, app.Refuse(http.StatusForbidden, "forbidden-origin", "The sign-in terminal opens from this host, a private platform page or a loopback page only."))
		return
	}
	id := access.From(r.Context())
	// A token bound to one repository never opens it: the session replaces
	// a credential every repository's backups share.
	if _, bound := id.BoundRepository(); bound {
		http.Error(w, access.ScopeRefusal, http.StatusForbidden)
		return
	}
	opener, ok := id.Person()
	if !ok {
		opener, ok = id.AdminAgent()
	}
	if !ok && !id.HasRole(access.MachineRole) {
		a.d.Answer(w, r, app.Refuse(http.StatusForbidden, "forbidden", "Only a person or an admin agent may sign in to a backup remote, verified here: a person's qits CLI"+
			" holding qits:admin or qits:admin-agent, or an admin agent's own token. Service clients, other agents, CI and workstation tokens do not count."))
		return
	}
	rep, err := a.row(r.Context(), r.PathValue("repoId"))
	if err != nil {
		a.d.Answer(w, r, err)
		return
	}
	if !ok {
		opener = id.Name()
	}
	a.d.Log.Info("the sign-in terminal is opened", "repository", rep.ID, "by", opener)
	// originAdmitted already judged the Origin, more widely than the
	// library's same-host default, which would refuse the landing app.
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:       []string{auth.WebSocketBearerMarker},
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	ctx := context.WithoutCancel(r.Context())
	c := &conn{ws: ws, ctx: ctx}
	ended := make(chan struct{})
	h, err := a.d.SignIn.Open(ctx, rep.ID, c, func(code int) {
		c.close(note("[sign-in terminal exited (code " + strconv.Itoa(code) + ")]"))
		close(ended)
	})
	if err != nil {
		if !errors.Is(err, repositories.ErrNotFound) {
			a.d.Log.Info("the sign-in terminal did not start", "repository", rep.ID, "error", err)
		}
		c.close(note(err.Error()))
		return
	}
	defer h.Detach()
	for {
		_, raw, err := ws.Read(ctx)
		if err != nil {
			return
		}
		var m message
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		switch m.Type {
		case "data":
			h.Input([]byte(m.Data))
		case "resize":
			cols, rows := 80, 24
			if m.Cols != nil {
				cols = *m.Cols
			}
			if m.Rows != nil {
				rows = *m.Rows
			}
			h.Resize(cols, rows)
		}
		select {
		case <-ended:
			return
		default:
		}
	}
}
