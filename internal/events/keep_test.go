package events_test

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// Every name constant of events.go has a retention.
func TestEveryEventHasAKeep(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "events.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	names := 0
	ast.Inspect(file, func(n ast.Node) bool {
		v, ok := n.(*ast.ValueSpec)
		if !ok || len(v.Values) != 1 {
			return true
		}
		if lit, ok := v.Values[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
			name, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}
			names++
			if !events.Keeps[name].Declared() {
				t.Errorf("%s declares no retention", name)
			}
		}
		return true
	})
	if names != len(events.Keeps) {
		t.Errorf("%d names, %d retentions", names, len(events.Keeps))
	}
}

func TestPublishDeclaresTheKeep(t *testing.T) {
	bus := &testkit.Bus{}
	if _, err := events.Publish(context.Background(), bus, eventstream.Event{Name: events.RepositoryRenamed}); err != nil {
		t.Fatal(err)
	}
	if _, err := events.Publish(context.Background(), bus, eventstream.Event{Name: "X"}); err == nil {
		t.Fatal("an event without a retention was published")
	}
	if got := bus.Take(); len(got) != 1 || got[0].Keep != eventstream.KeepForever {
		t.Fatalf("%+v", got)
	}
}
