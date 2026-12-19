package browse_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// pactOf is a pact v4 file with one interaction per operationId, as the
// platform's pact tooling records them.
func pactOf(ops ...string) []byte {
	var is []string
	for _, op := range ops {
		is = append(is, fmt.Sprintf(`{"description":"calls %s","comments":{"references":{"qits-call":{"app":"qits-x","operationId":%q}}}}`, op, op))
	}
	return []byte(`{"consumer":{"name":"c"},"provider":{"name":"qits-x"},"interactions":[` + strings.Join(is, ",") + `],"metadata":{"pactSpecification":{"version":"4.0"}}}` + "\n")
}

// introduced reads the introductions as operationId -> short subject.
func introduced(t *testing.T, body map[string]any) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, i := range list(body["introductions"]) {
		out[i["operationId"].(string)] = i["subject"].(string) + " " + strings.Join(strs(i["qualifiedIds"]), ",")
	}
	return out
}

// The commit named is the newest that added the operation, on the branch
// that brought it, not the merge; an operation removed and added again is
// named at its return; a commit that only touched other operations is
// passed over.
func TestIntroductionsNameTheCommitThatAddedEachOperation(t *testing.T) {
	f := start(t, nil)
	h := f.history(t)
	const path = "pacts/qits-landing-app_qits-x.json"
	root := h.commit(nil, map[string][]byte{"README.md": text("r\n")}, nil, "feat(qits-1): root")
	c1 := h.commit([]string{root}, map[string][]byte{path: pactOf("listA")}, nil, "feat(qits-2): list A")
	c2 := h.commit([]string{c1}, map[string][]byte{path: pactOf("listA", "getB")}, nil, "feat(qits-3, qits-4): get B")
	c3 := h.commit([]string{c2}, map[string][]byte{path: pactOf("getB")}, nil, "fix(qits-5): drop A")
	side := h.commit([]string{c3}, map[string][]byte{path: pactOf("getB", "putC")}, nil, "feat(qits-6): put C")
	main := h.commit([]string{c3}, map[string][]byte{"README.md": text("m\n")}, nil, "feat(qits-7): unrelated")
	merge := h.commit([]string{main, side}, map[string][]byte{path: pactOf("getB", "putC")}, nil, "Merge branch 'ticket/qits-6'")
	again := h.commit([]string{merge}, map[string][]byte{path: pactOf("listA", "getB", "putC")}, nil, "tidy: list A again")
	h.ref("main", again)
	id := h.repo.ID

	body := f.getJSON(t, api+id+"/introductions?path="+path, 200)
	want := map[string]string{"getB": "feat(qits-3, qits-4): get B qits-3,qits-4", "putC": "feat(qits-6): put C qits-6", "listA": "tidy: list A again "}
	if got := introduced(t, body); !reflect.DeepEqual(got, want) {
		t.Fatalf("introductions: %v", got)
	}
	if body["commitSha"] != again || body["rev"] != "main" || body["truncated"] != false || len(strs(body["absent"])) != 0 {
		t.Fatalf("answer: %v", body)
	}
	first := list(body["introductions"])[0]
	if first["operationId"] != "getB" || first["hash"] != c2 || first["authorName"] == "" || first["date"] == "" || len(first["shortHash"].(string)) < 7 {
		t.Fatalf("getB: %v", first)
	}

	// At an older rev, asking for some: an operation not in the file is
	// absent.
	body = f.getJSON(t, api+id+"/introductions?path="+path+"&rev="+c3+"&operationId=getB&operationId=listA&operationId=putC", 200)
	if got := introduced(t, body); !reflect.DeepEqual(got, map[string]string{"getB": want["getB"]}) {
		t.Fatalf("at c3: %v", got)
	}
	if got := strs(body["absent"]); !reflect.DeepEqual(got, []string{"listA", "putC"}) {
		t.Fatalf("absent: %v", got)
	}

	f.wantError(t, api+id+"/introductions?path=pacts/absent.json", 404, "no-such-path")
	f.wantError(t, api+id+"/introductions?path="+path+"&rev=absent", 404, "no-such-rev")
	f.wantError(t, api+id+"/introductions?path=README.md", 422, "not-a-pact")
	f.wantError(t, api+id+"/introductions", 400, "")
	f.wantError(t, api+id+"/introductions?path="+path+"&operationId=-x", 400, "")
}
