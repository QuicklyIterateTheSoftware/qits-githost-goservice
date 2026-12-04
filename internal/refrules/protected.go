package refrules

import (
	"strings"
)

// The push options the default branch's seatbelt reads.
const (
	ReleaseOption     = "qits.release"
	TokenOptionPrefix = "qits.token="
	IntegrateEndpoint = "POST /workspaces/api/workspaces/{id}/integrate"
)

// Protection is the default branch's seatbelt for one push.
type Protection struct {
	// Ref is the protected ref (HEAD's branch), or "" when nothing is
	// protected for this repository.
	Ref string
	// PushToken is the configured `-o qits.token=` value; "" matches nothing.
	PushToken string
	// TokenBypassAllowed is the scope's TokenBypassAllowed.
	TokenBypassAllowed bool
}

// Check returns a refusal for each command that updates or deletes the
// protected ref without a bypass, as ProtectedRefHook does. Creating the ref
// is always allowed. ff reports whether an UPDATE is a fast-forward; it is
// asked only when `-o qits.release` is given. Commands it does not refuse
// are absent from the result.
func (p Protection) Check(commands []Command, options []string, ff func(Command) bool) []Refusal {
	if p.Ref == "" {
		return nil
	}
	release := false
	tokenPresented := false
	tokenMatches := false
	for _, o := range options {
		if o == ReleaseOption {
			release = true
		}
		if value, ok := strings.CutPrefix(o, TokenOptionPrefix); ok {
			tokenPresented = true
			if p.PushToken != "" && value == p.PushToken {
				tokenMatches = true
			}
		}
	}
	tokenAccepted := p.TokenBypassAllowed && tokenPresented && tokenMatches
	var out []Refusal
	for _, c := range commands {
		if c.Ref != p.Ref || c.Kind() == "CREATE" {
			continue
		}
		if tokenAccepted {
			continue
		}
		// JGit's ReceivePack marks a non-fast-forward update as such before
		// the hook runs, and the seatbelt lets `-o qits.release` through only
		// for a fast-forward; git-core gives no such mark, so it is asked here.
		if release && c.Kind() == "UPDATE" && ff(c) {
			continue
		}
		out = append(out, Refusal{Ref: c.Ref, Reason: p.refusal(c, release, tokenPresented)})
	}
	return out
}

func (p Protection) refusal(c Command, release, tokenPresented bool) string {
	deleting := c.Kind() == "DELETE"
	prefix := "protected ref " + p.Ref + ": "
	if tokenPresented && !p.TokenBypassAllowed {
		return prefix + "-o " + TokenOptionPrefix + "… is accepted only from a platform service client, and this" +
			" credential has a push scope; release through " + IntegrateEndpoint
	}
	if tokenPresented {
		if p.PushToken != "" {
			return prefix + "the -o " + TokenOptionPrefix + "… value does not match this host's push token; release through " + IntegrateEndpoint
		}
		return prefix + "this host has no push token configured, so -o " + TokenOptionPrefix +
			"… cannot authorize a push; release through " + IntegrateEndpoint
	}
	if release {
		what := " is fast-forward only and this push is not a fast-forward — re-merge onto the current tip"
		if deleting {
			what = " never deletes it"
		}
		return prefix + "-o " + ReleaseOption + what + "; a matching -o " + TokenOptionPrefix + "<value> is what overrides that"
	}
	verb := "updating"
	if deleting {
		verb = "deleting"
	}
	return prefix + verb + " it directly is refused — release through " + IntegrateEndpoint +
		", or push with a matching -o " + TokenOptionPrefix + "<value>"
}
