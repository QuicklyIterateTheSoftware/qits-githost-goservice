package gitrepo

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"strconv"
	"strings"
)

// EachBlob reads the objects shas through one `git cat-file --batch` and
// calls fn with each one's content, in the order given. It stops at the
// first error fn returns. A sha the repository does not hold is an error.
func (r *Repo) EachBlob(ctx context.Context, shas []string, fn func(sha string, data []byte) error) error {
	return r.EachBlobUpTo(ctx, math.MaxInt64, shas, fn)
}

// EachBlobUpTo is EachBlob that holds no object larger than max bytes: one
// is an error.
func (r *Repo) EachBlobUpTo(ctx context.Context, max int64, shas []string, fn func(sha string, data []byte) error) error {
	if len(shas) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.git, "--git-dir="+r.Dir, "cat-file", "--batch")
	cmd.Dir = r.Dir
	cmd.Env = BaseEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		w := bufio.NewWriter(stdin)
		for _, sha := range shas {
			if _, err := w.WriteString(sha + "\n"); err != nil {
				break
			}
		}
		_ = w.Flush()
		_ = stdin.Close()
	}()
	readErr := readBatch(bufio.NewReader(stdout), max, shas, fn)
	if readErr != nil {
		readErr = ended(ctx, readErr)
		cancel()
		_, _ = io.Copy(io.Discard, stdout)
		_ = cmd.Wait()
		return readErr
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("git cat-file --batch: %w: %s", ended(ctx, err), strings.TrimSpace(stderr.String()))
	}
	return nil
}

// readBatch reads `git cat-file --batch` answers: a header line
// "<sha> <type> <size>", the content and one newline.
func readBatch(out *bufio.Reader, max int64, shas []string, fn func(string, []byte) error) error {
	for _, sha := range shas {
		header, err := out.ReadString('\n')
		if err != nil {
			return fmt.Errorf("git cat-file --batch: reading the header of %s: %w", sha, err)
		}
		f := strings.Fields(header)
		if len(f) == 2 && f[1] == "missing" {
			return fmt.Errorf("git cat-file --batch: %s is missing", sha)
		}
		if len(f) != 3 {
			return fmt.Errorf("git cat-file --batch: bad header %q", header)
		}
		size, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil || size < 0 {
			return fmt.Errorf("git cat-file --batch: bad size in %q", header)
		}
		if size > max {
			return fmt.Errorf("git cat-file --batch: %s is %d bytes, more than %d", sha, size, max)
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(out, data); err != nil {
			return fmt.Errorf("git cat-file --batch: reading %s: %w", sha, err)
		}
		if b, err := out.ReadByte(); err != nil || b != '\n' {
			return errors.New("git cat-file --batch: no newline after an object")
		}
		if err := fn(f[0], data); err != nil {
			return err
		}
	}
	return nil
}
