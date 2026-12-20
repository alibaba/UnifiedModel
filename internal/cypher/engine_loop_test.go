package cypher

import (
	"reflect"
	"testing"
)

func TestExecuteSelfLoopDirections(t *testing.T) {
	graph := Graph{
		Nodes: map[string]Node{"a": {Labels: []string{"Start"}}, "b": {}},
		Edges: []Edge{
			{ID: "out", From: "a", To: "b", Type: "calls"},
			{ID: "loop", From: "a", To: "a", Type: "calls"},
			{ID: "in", From: "b", To: "a", Type: "calls"},
			{ID: "audit", From: "a", To: "a", Type: "audits"},
		},
	}
	for _, tc := range []struct {
		name, pattern string
		want          [][]string
	}{
		{"outgoing", "(a:Start)-[:calls]->(b)", [][]string{{"loop"}, {"out"}}},
		{"incoming", "(a:Start)<-[:calls]-(b)", [][]string{{"loop"}, {"in"}}},
		{"undirected", "(a)-[:calls]-(a)", [][]string{{"loop"}, {"loop"}}},
		{"parallel loops", "(a)-[]->(a)-[]->(a)", [][]string{{"audit", "loop"}, {"loop", "audit"}}},
		{"bounded cycle", "(a:Start)-[:calls*1..2]->(a)", [][]string{{"loop"}, {"out", "in"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := "MATCH p = " + tc.pattern + " RETURN [step IN relationships(p) | id(step)] AS trail"
			got, err := Execute(query, graph, nil, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Rows) != len(tc.want) {
				t.Fatalf("want trails %v, got %v", tc.want, got.Rows)
			}
			for i, want := range tc.want {
				if !reflect.DeepEqual(got.Rows[i]["trail"], want) {
					t.Fatalf("trail %d: want %v, got %v", i, want, got.Rows[i])
				}
			}
		})
	}
}

func TestExecuteBoundSelfLoopCount(t *testing.T) {
	graph := testGraph()
	cart := "apm/apm.service/" + cartID
	graph.Edges = append(graph.Edges, Edge{ID: "self", From: cart, To: cart, Type: "calls"})
	for _, tc := range []struct {
		pattern string
		want    int
	}{
		{"(n)-[r]->(n)", 1},
		{"(n)<-[r]-(n)", 1},
		{"(n)-[r]-(n)", 2},
	} {
		query := "MATCH (n) OPTIONAL MATCH " + tc.pattern + " RETURN count(r) AS total"
		got, err := Execute(query, graph, nil, Options{})
		if err != nil || len(got.Rows) != 1 || got.Rows[0]["total"] != tc.want {
			t.Errorf("%s: want %d, got %v, err=%v", tc.pattern, tc.want, got.Rows, err)
		}
	}
}
