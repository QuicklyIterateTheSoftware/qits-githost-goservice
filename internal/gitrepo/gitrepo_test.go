package gitrepo

import (
	"context"
	"strings"
	"testing"
)

func TestRefSHAIsExact(t *testing.T) {
	ctx := context.Background()
	s, err := NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.Create(ctx, "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	out, err := repo.RunEnv(ctx, []string{"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x"}, nil,
		"commit-tree", "4b825dc642cb6eb9a060e54bf8d69288fbee4904", "-m", "x")
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.TrimSpace(string(out))
	if _, err := repo.Run(ctx, nil, "update-ref", "refs/heads/a/b", sha); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.RefSHA(ctx, "refs/heads/a"); got != "" {
		t.Fatalf("refs/heads/a matched %s", got)
	}
	if got, _ := repo.RefSHA(ctx, "refs/heads/a/b"); got != sha {
		t.Fatalf("got %q", got)
	}
}

func TestRunCappedStopsPastTheCap(t *testing.T) {
	ctx := context.Background()
	s, err := NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.Create(ctx, "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	out, over, err := repo.RunCapped(ctx, 100, "symbolic-ref", "HEAD")
	if err != nil || over || strings.TrimSpace(string(out)) != "refs/heads/main" {
		t.Fatalf("under the cap: %q %v %v", out, over, err)
	}
	out, over, err = repo.RunCapped(ctx, 4, "symbolic-ref", "HEAD")
	if err != nil || !over || out != nil {
		t.Fatalf("past the cap: %q %v %v", out, over, err)
	}
	if _, _, err = repo.RunCapped(ctx, 100, "rev-parse", "--verify", "absent"); ExitCode(err) != 128 {
		t.Fatalf("a failing git: %v", err)
	}
	bad := &Repo{ID: "x", Dir: t.TempDir(), git: "/nonexistent/git"}
	if _, _, err = bad.RunCapped(ctx, 100, "version"); err == nil {
		t.Fatal("a git that does not start")
	}
}
