package query

import (
	"testing"

	"github.com/alibaba/UnifiedModel/pkg/model"
)

// The id branches in prometheusQueryMatchers and elasticsearchLogQuery must
// only inject an entity-id matcher when fields_mapping explicitly declares
// `id: <label>`. The identity fallback in mappedStorageField used to resolve
// an unmapped "id" to the literal label name "id", so every plan built with
// ids=[...] silently gained an unmatchable id="<entity-id>" matcher and
// returned zero points.

func TestPrometheusQueryMatchersSkipsIDWithoutExplicitMapping(t *testing.T) {
	storage := model.UModelElement{Kind: "prometheus", Domain: "devops", Name: "devops.prometheus.core", Spec: map[string]any{}}
	storageLinkMapping := map[string]any{"service_id": "service_id", "environment": "environment"}

	t.Run("without id mapping", func(t *testing.T) {
		dataLinkMapping := map[string]any{"service_id": "service_id", "environment": "environment"}
		matchers, _ := prometheusQueryMatchers(storage, dataLinkMapping, storageLinkMapping, []string{"svc-1"}, "", "", "", nil)
		for _, matcher := range matchers {
			if matcher.Label == "id" {
				t.Fatalf("expected no id matcher without explicit id mapping, got %+v", matchers)
			}
		}
	})

	t.Run("with explicit id mapping", func(t *testing.T) {
		dataLinkMapping := map[string]any{"id": "service_id", "environment": "environment"}
		matchers, _ := prometheusQueryMatchers(storage, dataLinkMapping, storageLinkMapping, []string{"svc-1"}, "", "", "", nil)
		found := false
		for _, matcher := range matchers {
			if matcher.Label == "service_id" && matcher.Operator == "=" && matcher.Value == "svc-1" {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected explicit id mapping to inject service_id=\"svc-1\", got %+v", matchers)
		}
	})
}

func TestElasticsearchLogQuerySkipsIDWithoutExplicitMapping(t *testing.T) {
	logSet := model.UModelElement{Kind: "log_set", Domain: "devops", Name: "devops.log.service", Spec: map[string]any{}}
	storage := model.UModelElement{Kind: "elasticsearch", Domain: "devops", Name: "devops.elasticsearch.logs", Spec: map[string]any{
		"index":      "devops-service-logs-*",
		"time_field": "event_time",
	}}

	t.Run("without id mapping", func(t *testing.T) {
		dataLinkMapping := map[string]any{"service_id": "svc_id", "environment": "env"}
		out := elasticsearchLogQuery(logSet, storage, dataLinkMapping, map[string]any{}, []string{"svc-1"}, "", "", "", nil, 0)
		assertNoESIDFilter(t, out["body"].(map[string]any))
	})

	t.Run("with explicit id mapping", func(t *testing.T) {
		dataLinkMapping := map[string]any{"id": "svc_id"}
		out := elasticsearchLogQuery(logSet, storage, dataLinkMapping, map[string]any{}, []string{"svc-1"}, "", "", "", nil, 0)
		body := out["body"].(map[string]any)
		if !hasESFilterField(body, "svc_id", "svc-1") {
			t.Fatalf("expected explicit id mapping to inject svc_id term, got %s", mustJSON(body))
		}
	})
}

// assertNoESIDFilter fails when any term/terms clause in the ES body filters
// on a field literally named "id" — the signature of the identity fallback.
func assertNoESIDFilter(t *testing.T, body map[string]any) {
	t.Helper()
	for _, field := range esFilterFields(body) {
		if field == "id" {
			t.Fatalf("unexpected id filter without explicit id mapping, got %s", mustJSON(body))
		}
	}
}

func hasESFilterField(body map[string]any, wantField, wantValue string) bool {
	for _, clause := range esFilterClauses(body) {
		for _, kind := range []string{"term", "terms"} {
			terms, ok := clause[kind].(map[string]any)
			if !ok {
				continue
			}
			if value, exists := terms[wantField]; exists {
				switch typed := value.(type) {
				case string:
					if typed == wantValue {
						return true
					}
				case []any:
					for _, candidate := range typed {
						if candidate == wantValue {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

func esFilterFields(body map[string]any) []string {
	fields := []string{}
	for _, clause := range esFilterClauses(body) {
		for _, kind := range []string{"term", "terms"} {
			terms, ok := clause[kind].(map[string]any)
			if !ok {
				continue
			}
			for field := range terms {
				fields = append(fields, field)
			}
		}
	}
	return fields
}

// esFilterClauses collects every term/terms clause in the ES body's bool
// filter tree, including clauses nested by row-scoped entity filters
// ({"bool":{"filter":[...]}} groups).
func esFilterClauses(body map[string]any) []map[string]any {
	clauses := []map[string]any{}
	var walk func(clause map[string]any)
	walk = func(clause map[string]any) {
		for _, kind := range []string{"term", "terms"} {
			if _, ok := clause[kind].(map[string]any); ok {
				clauses = append(clauses, clause)
			}
		}
		if nested, ok := clause["bool"].(map[string]any); ok {
			for _, sub := range esFilterItems(nested["filter"]) {
				walk(sub)
			}
		}
	}
	root, ok := body["query"].(map[string]any)
	if !ok {
		return clauses
	}
	if top, ok := root["bool"].(map[string]any); ok {
		for _, clause := range esFilterItems(top["filter"]) {
			walk(clause)
		}
	}
	return clauses
}

// esFilterItems accepts a bool.filter list in either shape: the JSON-decoded
// []any or the []map[string]any the ES query builder produces in-process.
func esFilterItems(raw any) []map[string]any {
	switch items := raw.(type) {
	case []map[string]any:
		return items
	case []any:
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			if clause, ok := item.(map[string]any); ok {
				out = append(out, clause)
			}
		}
		return out
	}
	return nil
}
