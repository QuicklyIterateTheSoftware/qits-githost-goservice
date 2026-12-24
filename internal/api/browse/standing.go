package browse

import (
	"bytes"
	"context"
	"fmt"
	"math/bits"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// standing is how far one tip stands from the main branch: the commits it
// has that main has not (ahead) and the other way round (behind), as
// `git rev-list --left-right --count main...tip` counts them.
type standing struct{ ahead, behind int }

// standings counts every tip against main from one `git rev-list --parents`
// walk over main and all the tips (qits-5180): a listing starts one git
// whatever its number of branches, where one rev-list per branch started
// hundreds and ran the container out of memory. Every tip and main are
// commit shas. Any failure of the walk, or output it cannot read, is an
// error; no tip is left uncounted.
func standings(ctx context.Context, repo *gitrepo.Repo, main string, tips []string) (map[string]standing, error) {
	var in strings.Builder
	in.WriteString(main + "\n")
	asked := map[string]bool{main: true}
	for _, t := range tips {
		if !asked[t] {
			asked[t] = true
			in.WriteString(t + "\n")
		}
	}
	out, err := repo.Run(ctx, strings.NewReader(in.String()), "rev-list", "--parents", "--stdin")
	if err != nil {
		return nil, err
	}
	g, err := parseParents(out)
	if err != nil {
		return nil, err
	}
	m, ok := g.index[main]
	if !ok {
		return nil, fmt.Errorf("git rev-list --parents: main's commit %s is not in the walk", main)
	}
	words := (len(g.starts) - 1 + 63) / 64
	mainReach := make([]uint64, words)
	stack := g.reach(m, mainReach, nil)
	mainCount := 0
	for _, w := range mainReach {
		mainCount += bits.OnesCount64(w)
	}
	answer := map[string]standing{main: {}}
	seen := make([]uint64, words)
	for t := range asked {
		if t == main {
			continue
		}
		i, ok := g.index[t]
		if !ok {
			return nil, fmt.Errorf("git rev-list --parents: commit %s is not in the walk", t)
		}
		clear(seen)
		stack = g.reach(i, seen, stack)
		s := standing{}
		common := 0
		for w, word := range seen {
			s.ahead += bits.OnesCount64(word &^ mainReach[w])
			common += bits.OnesCount64(word & mainReach[w])
		}
		s.behind = mainCount - common
		answer[t] = s
	}
	return answer, nil
}

// graph is the parents of every commit of a walk, each commit by its index:
// commit i's parents are parents[starts[i]:starts[i+1]].
type graph struct {
	index   map[string]int32
	starts  []int32
	parents []int32
}

// parseParents reads `git rev-list --parents`: one line per commit, its sha
// then its parents' shas. A walk names every commit it reaches, so a parent
// it does not name is output that cannot be read.
func parseParents(out []byte) (*graph, error) {
	lines := bytes.Split(bytes.TrimSuffix(out, []byte("\n")), []byte("\n"))
	if len(out) == 0 {
		lines = nil
	}
	g := &graph{index: make(map[string]int32, len(lines)), starts: make([]int32, 0, len(lines)+1)}
	fields := make([][]string, len(lines))
	for i, line := range lines {
		f := strings.Fields(string(line))
		if len(f) == 0 || !isSHA(f[0]) {
			return nil, fmt.Errorf("git rev-list --parents: cannot read line %q", line)
		}
		if _, dup := g.index[f[0]]; dup {
			return nil, fmt.Errorf("git rev-list --parents: commit %s twice", f[0])
		}
		g.index[f[0]] = int32(i)
		fields[i] = f
	}
	for _, f := range fields {
		g.starts = append(g.starts, int32(len(g.parents)))
		for _, p := range f[1:] {
			j, ok := g.index[p]
			if !ok {
				return nil, fmt.Errorf("git rev-list --parents: parent %s of %s is not in the walk", p, f[0])
			}
			g.parents = append(g.parents, j)
		}
	}
	g.starts = append(g.starts, int32(len(g.parents)))
	return g, nil
}

// reach marks in seen, a cleared bitset over the commits, every commit
// reachable from commit from, itself included. It walks without recursion,
// so a deep history needs no deep stack; stack is scratch space, returned
// for the next walk to reuse.
func (g *graph) reach(from int32, seen []uint64, stack []int32) []int32 {
	seen[from/64] |= 1 << (from % 64)
	stack = append(stack[:0], from)
	for len(stack) > 0 {
		c := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, p := range g.parents[g.starts[c]:g.starts[c+1]] {
			if seen[p/64]&(1<<(p%64)) == 0 {
				seen[p/64] |= 1 << (p % 64)
				stack = append(stack, p)
			}
		}
	}
	return stack
}

// isSHA is a full object id, SHA-1 or SHA-256, in lower-case hex.
func isSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
