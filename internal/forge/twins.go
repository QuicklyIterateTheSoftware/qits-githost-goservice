package forge

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// TwinCheck asks the forge whether a backup twin exists before its url is
// stored (qits-projects' BackupTwinCheck): `git ls-remote` with the backup
// push's own credential, so "the check passed" and "the backup can reach
// it" are one fact. An empty forge repository answers nothing and exits 0,
// so the exit code alone decides. It is the githost's catalog.Twins.
type TwinCheck struct {
	Git *Git
	// Enabled is the backup switch; off, no twin is checked.
	Enabled bool
	// Timeout bounds the question; zero is 30 seconds.
	Timeout time.Duration
}

// Admit returns nil when twin answers, or when there is nothing to check
// (no twin, backups off); else the refusal a person reads.
func (c *TwinCheck) Admit(ctx context.Context, projectID, twin, name string) error {
	if twin == "" || !c.Enabled {
		return nil
	}
	failure := c.probe(ctx, projectID, twin)
	if failure == "" {
		return nil
	}
	return fmt.Errorf("The backup twin %s does not answer. It was derived from the wrapper's forge url plus ../%s.git,"+
		" and a blank repository is created only once its twin exists. Either the forge repository does not exist —"+
		" create it first, or check the name for a typo — or the platform holds no forge credentials for it — sign in"+
		" to its remote. git: %s", twin, name, failure)
}

// probe is "" when the twin answered, else the line saying why not.
func (c *TwinCheck) probe(ctx context.Context, projectID, twin string) string {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	git := *c.Git
	git.Timeout = timeout
	_, err := git.LsRemoteForProject(ctx, projectID, "", twin)
	var f *Failure
	switch {
	case err == nil:
		return ""
	case errors.As(err, &f):
		return FirstErrorLine(f)
	default:
		return "the url is not one this host pushes to"
	}
}
