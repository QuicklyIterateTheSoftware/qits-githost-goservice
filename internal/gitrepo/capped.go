package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
)

// RunCapped runs git in the repository and returns at most max bytes of its
// stdout. over reports that git wrote more; git is then stopped, and what it
// wrote so far is not returned. A non-zero exit is an *Error.
func (r *Repo) RunCapped(ctx context.Context, max int, args ...string) (out []byte, over bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.git, append([]string{"--git-dir=" + r.Dir}, args...)...)
	cmd.Dir = r.Dir
	cmd.Env = BaseEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, int64(max)+1))
	if readErr == nil && len(data) > max {
		cancel()
		_, _ = io.Copy(io.Discard, stdout)
		_ = cmd.Wait()
		return nil, true, nil
	}
	err = cmd.Wait()
	if readErr != nil {
		return nil, false, readErr
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, false, &Error{Repo: r.ID, Args: args, Code: exit.ExitCode(), Stderr: stderr.String(), Err: ctx.Err()}
		}
		return nil, false, err
	}
	return data, false, nil
}
