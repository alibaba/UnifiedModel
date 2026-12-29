package hydradb

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/UnifiedModel/internal/graphstore"
	"github.com/alibaba/UnifiedModel/pkg/model"
)

func TestConfiguration(t *testing.T) {
	t.Setenv("HYDRADB_URI", "bolt://example.com:7687")
	t.Setenv("HYDRADB_USERNAME", "environment-user")
	t.Setenv("HYDRADB_PASSWORD", "environment-password")
	t.Setenv("HYDRADB_DATABASE", "environment-graph")
	t.Setenv("HYDRADB_TIMEOUT", "3s")
	c, err := configuration(nil)
	if err != nil || c.uri != "bolt://example.com:7687" || c.username != "environment-user" || c.password != "environment-password" || c.database != "environment-graph" || c.timeout != 3*time.Second {
		t.Fatalf("environment configuration not applied: %+v %v", c, err)
	}
	c, err = configuration(map[string]string{"uri": "bolt://localhost:17687", "username": "option-user", "password": "option-password", "database": "option-graph", "timeout": "1s"})
	if err != nil || c.uri != "bolt://localhost:17687" || c.username != "option-user" || c.password != "option-password" || c.database != "option-graph" || c.timeout != time.Second {
		t.Fatalf("options must override the environment: %+v %v", c, err)
	}
	for _, options := range []map[string]string{
		{"password": ""}, {"username": ""}, {"database": ""}, {"timeout": "0s"}, {"timeout": "invalid"},
		{"uri": "http://localhost:7687"}, {"uri": "bolt://"}, {"uri": "bolt://localhost/database"},
		{"uri": "neo4j://localhost:7687"}, {"uri": "bolt://user:private-password@localhost:7687"},
		{"uri": "bolt://user:private-password@%"},
	} {
		_, err := configuration(options)
		if err == nil {
			t.Fatalf("invalid configuration was accepted: %+v", options)
		}
		if strings.Contains(err.Error(), "private-password") || strings.Contains(err.Error(), "environment-password") || strings.Contains(err.Error(), "option-password") {
			t.Fatal("configuration error exposed credentials")
		}
	}
}

func TestConfigurationDefaults(t *testing.T) {
	t.Setenv("HYDRADB_URI", "bolt://localhost:7687")
	t.Setenv("HYDRADB_USERNAME", "hydradb")
	t.Setenv("HYDRADB_PASSWORD", "token")
	t.Setenv("HYDRADB_DATABASE", "default")
	t.Setenv("HYDRADB_TIMEOUT", "10s")
	c, err := configuration(nil)
	if err != nil || c.uri != "bolt://localhost:7687" || c.username != "hydradb" || c.database != "default" || c.timeout != 10*time.Second {
		t.Fatalf("defaults: %+v %v", c, err)
	}
}

func TestHydraDBRegistryRequiresConfiguration(t *testing.T) {
	_, err := graphstore.NewProvider(graphstore.ProviderConfig{
		Type: graphstore.ProviderTypeHydraDB, Options: map[string]string{"password": "", "uri": "bolt://localhost:7687"},
	})
	if err == nil || !strings.Contains(err.Error(), "HYDRADB_PASSWORD") {
		t.Fatalf("expected registered provider configuration error, got %v", err)
	}
	if strings.Contains(err.Error(), "token") {
		t.Fatal("registry error exposed credentials")
	}
}

func TestRecordIDsAreDeterministicAndDistinct(t *testing.T) {
	a := recordID(kindEntity, "ws-a", "key")
	if a < 0 || a != recordID(kindEntity, "ws-a", "key") {
		t.Fatalf("id must be deterministic and non-negative: %d", a)
	}
	if a == recordID(kindEntity, "ws-b", "key") {
		t.Fatal("ids must differ across workspaces")
	}
	if a == recordID(kindModel, "ws-a", "key") || a == recordID(kindRelation, "ws-a", "key") || a == recordID(kindWorkspace, "ws-a", "key") {
		t.Fatal("ids must differ across record kinds")
	}
	if recordID(kindEntity, "ab", "c") == recordID(kindEntity, "a", "bc") {
		t.Fatal("length-prefixed encoding must keep neighbouring strings distinct")
	}
}

func TestGeneratedStatementsStayInHydraDBSubset(t *testing.T) {
	forbidden := []string{
		"BEGIN", "COMMIT", "ROLLBACK", "CREATE INDEX", "CREATE CONSTRAINT", "DROP INDEX",
		"RETURN *", "CONTAINS", "ENDS WITH", "ON CREATE", "ON MATCH", "ExecuteWrite", "ExecuteRead",
	}
	for _, statement := range generatedStatements() {
		upper := strings.ToUpper(statement)
		for _, token := range forbidden {
			if strings.Contains(upper, strings.ToUpper(token)) {
				t.Fatalf("statement uses unsupported %q: %s", token, statement)
			}
		}
		if strings.Contains(upper, "MERGE") && strings.Contains(upper, "UNWIND") && !strings.Contains(statement, "SET n:") && !strings.Contains(statement, "UMODEL_RELATION") {
			t.Fatalf("node upsert must SET a label: %s", statement)
		}
	}
}

func TestSplitRows(t *testing.T) {
	rows := make([]map[string]any, 1025)
	for i := range rows {
		rows[i] = map[string]any{"id": i}
	}
	batches := splitRows(rows, maxBatchRows)
	if len(batches) != 2 || len(batches[0]) != 1024 || len(batches[1]) != 1 {
		t.Fatalf("unexpected batches: %d", len(batches))
	}
	if splitRows(nil, maxBatchRows) != nil {
		t.Fatal("empty input should produce no batches")
	}
}

func TestDecodeJSONPreservesNumbers(t *testing.T) {
	var payload model.EntityPayload
	if err := decodeJSON("entity", `{"n":9007199254740993,"nested":{"ok":true}}`, &payload); err != nil {
		t.Fatal(err)
	}
	n, ok := payload["n"].(json.Number)
	if !ok || n.String() != "9007199254740993" {
		t.Fatalf("expected json.Number, got %#v", payload["n"])
	}
	if err := decodeJSON("bad", `{`, &payload); err == nil {
		t.Fatal("invalid JSON was accepted")
	}
}

func TestIdentityMismatchAndCollisionGuard(t *testing.T) {
	node := storedNode{id: 7, workspace: "ws", key: "a", kind: kindEntity}
	if identityMismatch(kindEntity, "ws", "a", node) {
		t.Fatal("matching identity reported a collision")
	}
	if !identityMismatch(kindEntity, "other", "a", node) || !identityMismatch(kindEntity, "ws", "b", node) || !identityMismatch(kindModel, "ws", "a", node) {
		t.Fatal("collision was not detected")
	}
}

func TestEncodeChangesRejectsUnsupportedValuesBeforeWrite(t *testing.T) {
	snapshot := graphstore.WorkspaceSnapshot{Entities: map[string]model.EntityPayload{
		"ok":  {"__entity_id__": "ok"},
		"bad": {"unsupported": make(chan int)},
	}}
	result := model.WriteResult{Accepted: 2, Items: []model.BatchItemResult{{ID: "ok", OK: true}, {ID: "bad", OK: true}}}
	if _, err := encodeChanges("ws", entities, snapshot, result); err == nil {
		t.Fatal("unsupported payload was encoded")
	}
}

func TestCancelledLockHonoursContext(t *testing.T) {
	p := &Provider{timeout: time.Second, gate: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := p.lock(ctx); err == nil {
		t.Fatal("cancelled lock succeeded")
	}
}

func TestSanitizeErrorRedactsPassword(t *testing.T) {
	err := sanitizeError(errString("auth failed for private-password"), "private-password")
	if err == nil || strings.Contains(err.Error(), "private-password") {
		t.Fatalf("password leaked: %v", err)
	}
}

type errString string

func (e errString) Error() string { return string(e) }
