package refrules

import (
	"regexp"
	"strings"
)

var itemID = regexp.MustCompile(`^` + idPattern + `$`)

// RejectItemBranchDeletion refuses the whole push when a credential with a
// git_refs list deletes the branch of a ticket or an epic (qits-5460): an
// agent gives it up instead, which asks for a reason, looks for an open
// release request and keeps the last commit. The platform's service clients
// have no such list; the lists of a release step and of a person name no
// branch of a ticket or an epic. repository is the name the push used, ""
// when it used none.
func RejectItemBranchDeletion(commands []Command, s Scope, repository string) []Refusal {
	if s.Rule != RuleGitRefs {
		return nil
	}
	deletes := func(c Command) bool { return c.Kind() == "DELETE" && itemBranch(c.Ref) != "" }
	for _, first := range commands {
		if !deletes(first) {
			continue
		}
		return all(commands, func(c Command) string {
			if deletes(c) {
				return s.deletionRefusal(c.Ref, repository)
			}
			return "refused with the whole push, because it deletes " + first.Ref
		})
	}
	return nil
}

// itemBranch is ref without refs/heads/ when it is named as a branch of a
// ticket or an epic, else "".
func itemBranch(ref string) string {
	branch, _ := strings.CutPrefix(ref, branchPrefix)
	if strings.HasPrefix(branch, "ticket/") || strings.HasPrefix(branch, "epic/") {
		return branch
	}
	return ""
}

func (s Scope) deletionRefusal(ref, repository string) string {
	branch, id := itemBranch(ref), s.itemOf(ref)
	if repository == "" {
		repository = "<repository>"
	}
	command := "qits work branch give-up --entity " + id + " --repository " + repository
	if _, name, _ := strings.Cut(branch, "/"); name != id {
		command += " --branch " + branch
	}
	return "an agent does not delete the branch of a ticket or an epic with a push. Give it up instead, and its last commit is kept: `" +
		command + ` --reason "<why>"` + "`. In another project's repository than the item's, have a person delete it"
}

// itemOf is the id of the item ref belongs to, by the longest entry that
// covers it: the name alone does not say where an id ends. "<id>" when no
// entry tells.
func (s Scope) itemOf(ref string) string {
	longest := ""
	for _, entry := range s.Refs {
		if of := strings.TrimSuffix(entry, "-*"); len(of) > len(longest) && Matches(entry, ref) {
			longest = of
		}
	}
	if _, name, _ := strings.Cut(itemBranch(longest), "/"); itemID.MatchString(name) {
		return name
	}
	return "<id>"
}
