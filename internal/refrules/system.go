package refrules

import "strings"

// SystemRules are the only rules a push with a qits:system bearer meets
// (owner ruling): the scope, the maintenance prefix, the default branch's
// seatbelt and the commit message check do not apply. It never forces, never moves a tag
// and never deletes a protected ref; one such ref refuses the whole push.
// defaultRef is HEAD's branch; ff reports whether an update is a
// fast-forward. It returns nil when the push is allowed.
func SystemRules(commands []Command, defaultRef string, ff func(Command) bool) []Refusal {
	var first *Refusal
	reasons := map[string]string{}
	for _, c := range commands {
		reason := ""
		switch c.Kind() {
		case "UPDATE":
			if strings.HasPrefix(c.Ref, "refs/tags/") {
				reason = "a qits:system push never forces: " + c.Ref + " is a tag, and tags never move"
			} else if !ff(c) {
				reason = "a qits:system push never forces: " + c.Ref + " is not a fast-forward"
			}
		case "DELETE":
			if !SystemMayDelete(c.Ref, defaultRef) {
				reason = "a qits:system push never deletes a protected ref: " + c.Ref
			}
		}
		if reason != "" {
			reasons[c.Ref] = reason
			if first == nil {
				first = &Refusal{Ref: c.Ref, Reason: reason}
			}
		}
	}
	if first == nil {
		return nil
	}
	return all(commands, func(c Command) string {
		if r, ok := reasons[c.Ref]; ok {
			return r
		}
		return "refused with the whole push, because another ref of it was refused"
	})
}

// SystemMayDelete reports whether a qits:system push may delete ref: a branch, but not
// the default branch, main or a release branch. Tags are never deleted.
func SystemMayDelete(ref, defaultRef string) bool {
	if !strings.HasPrefix(ref, "refs/heads/") {
		return false
	}
	if ref == defaultRef || ref == "refs/heads/main" || strings.HasPrefix(ref, "refs/heads/release/") {
		return false
	}
	return true
}
