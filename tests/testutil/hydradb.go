package testutil

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/alibaba/UnifiedModel/internal/bootstrap"
	"github.com/alibaba/UnifiedModel/internal/graphstore"
	driver "github.com/neo4j/neo4j-go-driver/v5/neo4j"
)

// HydraDBApp only connects when explicitly opted in. Each test owns uniquely
// named workspaces; cleanup never deletes records from any other workspace.
func HydraDBApp(t *testing.T, root string) *bootstrap.App {
	t.Helper()
	if os.Getenv("UMODEL_TEST_HYDRADB") != "1" {
		t.Skip("set UMODEL_TEST_HYDRADB=1 and HYDRADB_* to run HydraDB integration tests")
	}
	app, err := bootstrap.NewAppWithGraphStore(root, graphstore.ProviderConfig{Type: graphstore.ProviderTypeHydraDB})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	return app
}

func HydraDBWorkspace(t *testing.T) string {
	t.Helper()
	id := fmt.Sprintf("hydradb-test-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		uri, username, database := os.Getenv("HYDRADB_URI"), os.Getenv("HYDRADB_USERNAME"), os.Getenv("HYDRADB_DATABASE")
		if uri == "" {
			uri = "bolt://localhost:7687"
		}
		if username == "" {
			username = "hydradb"
		}
		if database == "" {
			database = "default"
		}
		d, err := driver.NewDriverWithContext(uri, driver.BasicAuth(username, os.Getenv("HYDRADB_PASSWORD"), ""), func(config *driver.Config) {
			config.TelemetryDisabled = true
		})
		if err != nil {
			t.Error(err)
			return
		}
		defer d.Close(ctx)
		session := d.NewSession(ctx, driver.SessionConfig{DatabaseName: database, AccessMode: driver.AccessModeWrite})
		defer session.Close(ctx)
		for _, statement := range []string{
			`MATCH (s:UModelEntity)-[r:UMODEL_RELATION]->(d:UModelEntity) WHERE r.workspace = $workspace RETURN r.id AS id`,
			`MATCH (n:UModelEntity) WHERE n.workspace = $workspace RETURN n.id AS id`,
			`MATCH (n:UModelElement) WHERE n.workspace = $workspace RETURN n.id AS id`,
			`MATCH (n:UModelWorkspace) WHERE n.workspace = $workspace RETURN n.id AS id`,
		} {
			result, err := session.Run(ctx, statement, map[string]any{"workspace": id})
			if err != nil {
				t.Errorf("cleanup test workspace: %v", err)
				return
			}
			records, err := result.Collect(ctx)
			if err != nil {
				t.Errorf("cleanup test workspace: %v", err)
				return
			}
			rows := make([]map[string]any, 0, len(records))
			for _, record := range records {
				rows = append(rows, map[string]any{"vertex": record.Values[0]})
			}
			if statement == `MATCH (s:UModelEntity)-[r:UMODEL_RELATION]->(d:UModelEntity) WHERE r.workspace = $workspace RETURN r.id AS id` {
				for _, row := range rows {
					del, err := session.Run(ctx, `MATCH (s:UModelEntity)-[r:UMODEL_RELATION {id: $id}]->(d:UModelEntity) DELETE r`, map[string]any{"id": row["vertex"]})
					if err != nil {
						t.Errorf("cleanup test workspace: %v", err)
						return
					}
					if _, err := del.Consume(ctx); err != nil {
						t.Errorf("cleanup test workspace: %v", err)
						return
					}
				}
				continue
			}
			if len(rows) == 0 {
				continue
			}
			del, err := session.Run(ctx, `UNWIND $vertices AS row MATCH (n {id: row.vertex}) DETACH DELETE n`, map[string]any{"vertices": rows})
			if err != nil {
				t.Errorf("cleanup test workspace: %v", err)
				return
			}
			if _, err := del.Consume(ctx); err != nil {
				t.Errorf("cleanup test workspace: %v", err)
				return
			}
		}
	})
	return id
}
