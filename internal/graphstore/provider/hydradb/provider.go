// Package hydradb persists GraphStore records in HydraDB over Neo4j Bolt.
// Query evaluation stays in the shared Go engine so workspace and lifecycle
// semantics match the other GraphStore providers.
package hydradb

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/alibaba/UnifiedModel/internal/graphstore"
	"github.com/alibaba/UnifiedModel/pkg/contract"
	"github.com/alibaba/UnifiedModel/pkg/model"
	driver "github.com/neo4j/neo4j-go-driver/v5/neo4j"
)

const (
	kindWorkspace = "workspace"
	kindModel     = "model"
	kindEntity    = "entity"
	kindRelation  = "relation"
	maxBatchRows  = 1024
)

// Provider serializes operations in one instance. HydraDB commits each
// statement on its own, so a failed multi-statement write can leave a partial
// result. Retrying overwrites the same ids. Run one writing instance per graph.
type Provider struct {
	driver   driver.DriverWithContext
	database string
	timeout  time.Duration
	gate     chan struct{}
	closed   bool
}

var _ contract.GraphStore = (*Provider)(nil)

type settings struct {
	uri, username, password, database string
	timeout                           time.Duration
}

func configuration(options map[string]string) (settings, error) {
	value := func(key, fallback string) string {
		if v, ok := options[key]; ok {
			return v
		}
		if v, ok := os.LookupEnv("HYDRADB_" + strings.ToUpper(key)); ok {
			return v
		}
		return fallback
	}
	c := settings{
		uri: value("uri", "bolt://localhost:7687"), username: value("username", "hydradb"),
		password: value("password", ""), database: value("database", "default"),
	}
	u, err := url.Parse(c.uri)
	if err != nil || u.Hostname() == "" {
		return c, fmt.Errorf("hydradb: uri must be a valid Bolt URI")
	}
	switch u.Scheme {
	case "bolt", "bolt+s", "bolt+ssc":
	default:
		return c, fmt.Errorf("hydradb: unsupported URI scheme")
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return c, fmt.Errorf("hydradb: URI must not contain credentials, a path, a query, or a fragment; use username/password/database options")
	}
	if c.username == "" || c.password == "" || c.database == "" {
		return c, fmt.Errorf("hydradb: username, password, and database are required (set HYDRADB_USERNAME, HYDRADB_PASSWORD, HYDRADB_DATABASE or ProviderConfig.Options)")
	}
	c.timeout, err = time.ParseDuration(value("timeout", "10s"))
	if err != nil || c.timeout <= 0 {
		return c, fmt.Errorf("hydradb: timeout must be a positive duration")
	}
	return c, nil
}

func init() {
	graphstore.RegisterProvider(graphstore.ProviderTypeHydraDB, func(config graphstore.ProviderConfig) (contract.GraphStore, error) {
		return NewProvider(config)
	})
}

func NewProvider(config graphstore.ProviderConfig) (*Provider, error) {
	c, err := configuration(config.Options)
	if err != nil {
		return nil, err
	}
	d, err := driver.NewDriverWithContext(c.uri, driver.BasicAuth(c.username, c.password, ""), func(config *driver.Config) {
		config.SocketConnectTimeout = c.timeout
		config.ConnectionAcquisitionTimeout = c.timeout
		config.MaxTransactionRetryTime = c.timeout
		config.TelemetryDisabled = true
	})
	if err != nil {
		return nil, fmt.Errorf("hydradb: create driver: %w", sanitizeError(err, c.password))
	}
	p := &Provider{driver: d, database: c.database, timeout: c.timeout, gate: make(chan struct{}, 1)}
	if err := p.initialize(context.Background()); err != nil {
		_ = p.Close()
		return nil, fmt.Errorf("hydradb: initialize: %w", err)
	}
	return p, nil
}

func sanitizeError(err error, password string) error {
	if err == nil || password == "" {
		return err
	}
	msg := err.Error()
	if strings.Contains(msg, password) {
		return fmt.Errorf("%s", strings.ReplaceAll(msg, password, "[redacted]"))
	}
	return err
}

func (p *Provider) Close() error {
	p.gate <- struct{}{}
	defer func() { <-p.gate }()
	if p.closed {
		return nil
	}
	p.closed = true
	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	defer cancel()
	return p.driver.Close(ctx)
}

func (p *Provider) lock(ctx context.Context) (context.Context, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	select {
	case p.gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-p.gate
			cancel()
			return nil, nil, err
		}
		if p.closed {
			<-p.gate
			cancel()
			return nil, nil, fmt.Errorf("hydradb: provider is closed; reopen it before retrying")
		}
		return ctx, func() { <-p.gate; cancel() }, nil
	case <-ctx.Done():
		cancel()
		return nil, nil, ctx.Err()
	}
}

func (p *Provider) initialize(ctx context.Context) error {
	_, err := p.Health(ctx)
	return err
}

// recordID maps (kind, workspace, key) onto a deterministic non-negative int64.
// The encoding is length-prefixed so distinct triples cannot collide as strings.
func recordID(kind, workspace, key string) int64 {
	h := sha256.New()
	writeField := func(value string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(value)))
		_, _ = h.Write(n[:])
		_, _ = h.Write([]byte(value))
	}
	writeField(kind)
	writeField(workspace)
	writeField(key)
	sum := h.Sum(nil)
	return int64(binary.BigEndian.Uint64(sum[:8]) & 0x7fffffffffffffff)
}

func splitRows(rows []map[string]any, size int) [][]map[string]any {
	if size <= 0 {
		size = maxBatchRows
	}
	if len(rows) == 0 {
		return nil
	}
	batches := make([][]map[string]any, 0, (len(rows)+size-1)/size)
	for start := 0; start < len(rows); start += size {
		end := start + size
		if end > len(rows) {
			end = len(rows)
		}
		batches = append(batches, rows[start:end])
	}
	return batches
}

const (
	stmtHealth = `MATCH (n:UModelWorkspace) RETURN count(n) AS total`

	stmtReadWorkspace = `MATCH (n:UModelWorkspace) WHERE n.workspace = $workspace RETURN n.id AS id, n.workspace AS workspace, n.key AS key, n.kind AS kind, n.data AS data`

	stmtReadModels = `MATCH (n:UModelElement) WHERE n.workspace = $workspace RETURN n.id AS id, n.workspace AS workspace, n.key AS key, n.kind AS kind, n.data AS data`

	stmtReadEntities = `MATCH (n:UModelEntity) WHERE n.workspace = $workspace RETURN n.id AS id, n.workspace AS workspace, n.key AS key, n.kind AS kind, n.data AS data`

	stmtReadRelations = `MATCH (s:UModelEntity)-[r:UMODEL_RELATION]->(d:UModelEntity) WHERE r.workspace = $workspace RETURN r.id AS id, r.workspace AS workspace, r.key AS key, r.data AS data`

	stmtReadNodeByID = `MATCH (n {id: $id}) RETURN n.id AS id, n.workspace AS workspace, n.key AS key, n.kind AS kind, n.data AS data`

	stmtReadRelationByID = `MATCH (s:UModelEntity)-[r:UMODEL_RELATION {id: $id}]->(d:UModelEntity) RETURN r.id AS id, r.workspace AS workspace, r.key AS key, r.data AS data`

	stmtUpsertWorkspace = `UNWIND $rows AS row MERGE (n {id: row.id}) SET n:UModelWorkspace, n.workspace = row.workspace, n.key = row.key, n.kind = row.kind`

	stmtUpsertModels = `UNWIND $rows AS row MERGE (n {id: row.id}) SET n:UModelElement, n.workspace = row.workspace, n.key = row.key, n.kind = row.kind, n.data = row.data, n.domain = row.domain, n.element_kind = row.element_kind, n.name = row.name`

	stmtUpsertEntities = `UNWIND $rows AS row MERGE (n {id: row.id}) SET n:UModelEntity, n.workspace = row.workspace, n.key = row.key, n.kind = row.kind, n.data = row.data, n.domain = row.domain, n.entity_type = row.entity_type, n.entity_id = row.entity_id`

	stmtUpsertPlaceholders = `UNWIND $rows AS row MERGE (n {id: row.id}) SET n:UModelEntity, n.workspace = row.workspace, n.key = row.key, n.kind = row.kind`

	stmtUpsertRelations = `UNWIND $rows AS row MATCH (s:UModelEntity {id: row.src}), (d:UModelEntity {id: row.dest}) MERGE (s)-[r:UMODEL_RELATION {id: row.rid}]->(d) SET r.workspace = row.workspace, r.key = row.key, r.data = row.data, r.relation_type = row.relation_type`

	stmtDeleteNodes = `UNWIND $vertices AS row MATCH (n {id: row.vertex}) DETACH DELETE n`
)

func generatedStatements() []string {
	return []string{
		stmtHealth, stmtReadWorkspace, stmtReadModels, stmtReadEntities, stmtReadRelations,
		stmtReadNodeByID, stmtReadRelationByID, stmtUpsertWorkspace, stmtUpsertModels,
		stmtUpsertEntities, stmtUpsertPlaceholders, stmtUpsertRelations, stmtDeleteNodes,
	}
}

func (p *Provider) run(ctx context.Context, write bool, statement string, params map[string]any) ([]*driver.Record, error) {
	mode := driver.AccessModeRead
	if write {
		mode = driver.AccessModeWrite
	}
	session := p.driver.NewSession(ctx, driver.SessionConfig{DatabaseName: p.database, AccessMode: mode})
	defer session.Close(ctx)
	result, err := session.Run(ctx, statement, params)
	if err != nil {
		return nil, err
	}
	records, err := result.Collect(ctx)
	if err != nil {
		return nil, err
	}
	return records, nil
}

func (p *Provider) consume(ctx context.Context, write bool, statement string, params map[string]any) error {
	_, err := p.run(ctx, write, statement, params)
	return err
}

func asString(value any) (string, bool) {
	if value == nil {
		return "", false
	}
	s, ok := value.(string)
	return s, ok
}

func asInt64(value any) (int64, bool) {
	switch n := value.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	default:
		return 0, false
	}
}

func decodeJSON(key, data string, target any) error {
	decoder := json.NewDecoder(strings.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("hydradb: decode record %q: %w", key, err)
	}
	return nil
}

type storedNode struct {
	id                         int64
	workspace, key, kind, data string
	hasData                    bool
}

func readNode(record *driver.Record) (storedNode, error) {
	id, ok := asInt64(record.Values[0])
	if !ok {
		return storedNode{}, fmt.Errorf("hydradb: invalid stored id")
	}
	workspace, _ := asString(record.Values[1])
	key, _ := asString(record.Values[2])
	node := storedNode{id: id, workspace: workspace, key: key}
	dataIndex := 3
	if len(record.Values) >= 5 {
		node.kind, _ = asString(record.Values[3])
		dataIndex = 4
	}
	if dataIndex < len(record.Values) && record.Values[dataIndex] != nil {
		data, ok := asString(record.Values[dataIndex])
		if !ok {
			return storedNode{}, fmt.Errorf("hydradb: invalid stored data")
		}
		node.data = data
		node.hasData = true
	}
	return node, nil
}

func identityMismatch(kind, workspace, key string, node storedNode) bool {
	if node.workspace != "" && node.workspace != workspace {
		return true
	}
	if node.key != "" && node.key != key {
		return true
	}
	if node.kind != "" && node.kind != kind {
		return true
	}
	return false
}

func (p *Provider) loadNodesByID(ctx context.Context, ids []int64) (map[int64]storedNode, error) {
	found := make(map[int64]storedNode, len(ids))
	seen := map[int64]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		records, err := p.run(ctx, false, stmtReadNodeByID, map[string]any{"id": id})
		if err != nil {
			return nil, err
		}
		if len(records) > 1 {
			return nil, fmt.Errorf("hydradb: duplicate graph id %d; repair duplicate data and use one writing instance", id)
		}
		if len(records) == 0 {
			continue
		}
		node, err := readNode(records[0])
		if err != nil {
			return nil, err
		}
		found[node.id] = node
	}
	return found, nil
}

func (p *Provider) checkNodeIdentities(ctx context.Context, kind, workspace string, keys []string) error {
	ids := make([]int64, 0, len(keys))
	want := make(map[int64]string, len(keys))
	for _, key := range keys {
		id := recordID(kind, workspace, key)
		if other, exists := want[id]; exists && other != key {
			return fmt.Errorf("hydradb: id collision for %s records %q and %q in workspace %q", kind, other, key, workspace)
		}
		want[id] = key
		ids = append(ids, id)
	}
	found, err := p.loadNodesByID(ctx, ids)
	if err != nil {
		return err
	}
	for id, key := range want {
		node, exists := found[id]
		if !exists {
			continue
		}
		if identityMismatch(kind, workspace, key, node) {
			return fmt.Errorf("hydradb: id %d is already used by another record; refusing to overwrite or delete", id)
		}
	}
	return nil
}

func (p *Provider) checkRelationIdentities(ctx context.Context, workspace string, keys []string) error {
	want := make(map[int64]string, len(keys))
	for _, key := range keys {
		id := recordID(kindRelation, workspace, key)
		if other, exists := want[id]; exists && other != key {
			return fmt.Errorf("hydradb: id collision for relation records %q and %q in workspace %q", other, key, workspace)
		}
		want[id] = key
	}
	found := map[int64]storedNode{}
	for id := range want {
		records, err := p.run(ctx, false, stmtReadRelationByID, map[string]any{"id": id})
		if err != nil {
			return err
		}
		if len(records) > 1 {
			return fmt.Errorf("hydradb: duplicate relation id %d; repair duplicate data and use one writing instance", id)
		}
		if len(records) == 0 {
			continue
		}
		node, err := readNode(records[0])
		if err != nil {
			return err
		}
		found[node.id] = node
	}
	for id, key := range want {
		node, exists := found[id]
		if !exists {
			continue
		}
		if identityMismatch(kindRelation, workspace, key, node) {
			return fmt.Errorf("hydradb: relation id %d is already used by another record; refusing to overwrite", id)
		}
	}
	return nil
}

type collection int

const (
	models collection = 1 << iota
	entities
	relations
)

func (p *Provider) loadSnapshot(ctx context.Context, workspace string, c collection, keys []string) (graphstore.WorkspaceSnapshot, error) {
	snapshot := graphstore.WorkspaceSnapshot{
		UModels: make(map[string]model.UModelElement), Entities: make(map[string]model.EntityPayload),
		Relations: make(map[string]model.RelationPayload),
	}
	if c&models != 0 {
		if err := p.loadModels(ctx, workspace, keys, snapshot.UModels); err != nil {
			return snapshot, err
		}
	}
	if c&entities != 0 {
		if err := p.loadEntities(ctx, workspace, keys, snapshot.Entities); err != nil {
			return snapshot, err
		}
	}
	if c&relations != 0 {
		if err := p.loadRelations(ctx, workspace, keys, snapshot.Relations); err != nil {
			return snapshot, err
		}
	}
	return snapshot, nil
}

func (p *Provider) loadModels(ctx context.Context, workspace string, keys []string, dest map[string]model.UModelElement) error {
	nodes, err := p.loadCollectionNodes(ctx, workspace, kindModel, stmtReadModels, keys)
	if err != nil {
		return err
	}
	for _, node := range nodes {
		if !node.hasData {
			continue
		}
		if _, exists := dest[node.key]; exists {
			return fmt.Errorf("hydradb: duplicate graph record %q in workspace %q; repair duplicate data and use one writing instance", node.key, workspace)
		}
		var value model.UModelElement
		if err := decodeJSON(node.key, node.data, &value); err != nil {
			return err
		}
		dest[node.key] = value
	}
	return nil
}

func (p *Provider) loadEntities(ctx context.Context, workspace string, keys []string, dest map[string]model.EntityPayload) error {
	nodes, err := p.loadCollectionNodes(ctx, workspace, kindEntity, stmtReadEntities, keys)
	if err != nil {
		return err
	}
	for _, node := range nodes {
		if !node.hasData {
			continue
		}
		if _, exists := dest[node.key]; exists {
			return fmt.Errorf("hydradb: duplicate graph record %q in workspace %q; repair duplicate data and use one writing instance", node.key, workspace)
		}
		var value model.EntityPayload
		if err := decodeJSON(node.key, node.data, &value); err != nil {
			return err
		}
		dest[node.key] = value
	}
	return nil
}

func (p *Provider) loadRelations(ctx context.Context, workspace string, keys []string, dest map[string]model.RelationPayload) error {
	var records []*driver.Record
	if keys == nil {
		var err error
		records, err = p.run(ctx, false, stmtReadRelations, map[string]any{"workspace": workspace})
		if err != nil {
			return err
		}
	} else {
		for _, key := range keys {
			part, err := p.run(ctx, false, stmtReadRelationByID, map[string]any{"id": recordID(kindRelation, workspace, key)})
			if err != nil {
				return err
			}
			records = append(records, part...)
		}
	}
	for _, record := range records {
		node, err := readNode(record)
		if err != nil {
			return err
		}
		if node.workspace != "" && node.workspace != workspace {
			return fmt.Errorf("hydradb: relation id %d belongs to another workspace", node.id)
		}
		if keys != nil && node.key != "" {
			matched := false
			for _, key := range keys {
				if key == node.key {
					matched = true
					break
				}
			}
			if !matched {
				return fmt.Errorf("hydradb: relation id %d is already used by another record", node.id)
			}
		}
		if !node.hasData {
			continue
		}
		if _, exists := dest[node.key]; exists {
			return fmt.Errorf("hydradb: duplicate graph record %q in workspace %q; repair duplicate data and use one writing instance", node.key, workspace)
		}
		var value model.RelationPayload
		if err := decodeJSON(node.key, node.data, &value); err != nil {
			return err
		}
		dest[node.key] = value
	}
	return nil
}

func (p *Provider) loadCollectionNodes(ctx context.Context, workspace, kind, fullStatement string, keys []string) ([]storedNode, error) {
	var records []*driver.Record
	if keys == nil {
		var err error
		records, err = p.run(ctx, false, fullStatement, map[string]any{"workspace": workspace})
		if err != nil {
			return nil, err
		}
	} else {
		for _, key := range keys {
			part, err := p.run(ctx, false, stmtReadNodeByID, map[string]any{"id": recordID(kind, workspace, key)})
			if err != nil {
				return nil, err
			}
			records = append(records, part...)
		}
	}
	nodes := make([]storedNode, 0, len(records))
	for _, record := range records {
		node, err := readNode(record)
		if err != nil {
			return nil, err
		}
		if keys != nil {
			matchedKey := ""
			for _, key := range keys {
				if recordID(kind, workspace, key) == node.id {
					matchedKey = key
					break
				}
			}
			if matchedKey == "" {
				continue
			}
			if identityMismatch(kind, workspace, matchedKey, node) {
				return nil, fmt.Errorf("hydradb: id %d is already used by another record", node.id)
			}
			if node.key == "" {
				node.key = matchedKey
			}
		} else if node.workspace != "" && node.workspace != workspace {
			continue
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}

func (p *Provider) prepareWorkspace(ctx context.Context, workspace string) error {
	if err := p.checkNodeIdentities(ctx, kindWorkspace, workspace, []string{workspace}); err != nil {
		return err
	}
	row := map[string]any{
		"id": recordID(kindWorkspace, workspace, workspace), "workspace": workspace,
		"key": workspace, "kind": kindWorkspace,
	}
	return p.consume(ctx, true, stmtUpsertWorkspace, map[string]any{"rows": []map[string]any{row}})
}

func (p *Provider) OpenWorkspace(ctx context.Context, workspace model.WorkspaceMetadata) error {
	if workspace.ID == "" {
		return fmt.Errorf("workspace is required")
	}
	ctx, unlock, err := p.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return p.prepareWorkspace(ctx, workspace.ID)
}

func (p *Provider) EnsureSchema(ctx context.Context, workspace string) error {
	return p.OpenWorkspace(ctx, model.WorkspaceMetadata{ID: workspace})
}

type pendingWrite struct {
	rows    []map[string]any
	deleted []map[string]any
	nodes   []string
	rels    []string
	ends    []string
}

func encodeChanges(workspace string, c collection, snapshot graphstore.WorkspaceSnapshot, result model.WriteResult) (pendingWrite, error) {
	pending := pendingWrite{}
	seen := map[string]bool{}
	for _, item := range result.Items {
		if !item.OK || seen[item.ID] {
			continue
		}
		seen[item.ID] = true
		row := map[string]any{"key": item.ID, "workspace": workspace}
		var payload any
		switch c {
		case models:
			element, exists := snapshot.UModels[item.ID]
			if !exists {
				pending.deleted = append(pending.deleted, map[string]any{"vertex": recordID(kindModel, workspace, item.ID)})
				pending.nodes = append(pending.nodes, item.ID)
				continue
			}
			payload = element
			row["id"] = recordID(kindModel, workspace, item.ID)
			row["kind"] = kindModel
			row["domain"], row["element_kind"], row["name"] = element.Domain, element.Kind, element.Name
			pending.nodes = append(pending.nodes, item.ID)
		case entities:
			entity := snapshot.Entities[item.ID]
			payload = entity
			row["id"] = recordID(kindEntity, workspace, item.ID)
			row["kind"] = kindEntity
			row["domain"], row["entity_type"], row["entity_id"] = entity["__domain__"], entity["__entity_type__"], entity["__entity_id__"]
			pending.nodes = append(pending.nodes, item.ID)
		case relations:
			relation := snapshot.Relations[item.ID]
			payload = relation
			src, dest := endpointKey(relation, "src"), endpointKey(relation, "dest")
			row["rid"] = recordID(kindRelation, workspace, item.ID)
			row["src"] = recordID(kindEntity, workspace, src)
			row["dest"] = recordID(kindEntity, workspace, dest)
			row["src_key"], row["dest_key"] = src, dest
			row["relation_type"] = relation["__relation_type__"]
			pending.rels = append(pending.rels, item.ID)
			pending.ends = append(pending.ends, src, dest)
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return pendingWrite{}, fmt.Errorf("hydradb: encode record %q: %w", item.ID, err)
		}
		row["data"] = string(data)
		pending.rows = append(pending.rows, row)
	}
	return pending, nil
}

func endpointKey(payload model.RelationPayload, side string) string {
	return graphstore.EntityKey(model.EntityPayload{
		"__domain__": payload["__"+side+"_domain__"], "__entity_type__": payload["__"+side+"_entity_type__"],
		"__entity_id__": payload["__"+side+"_entity_id__"],
	})
}

func (p *Provider) saveChanges(ctx context.Context, workspace string, c collection, pending pendingWrite) error {
	switch c {
	case models:
		if err := p.checkNodeIdentities(ctx, kindModel, workspace, pending.nodes); err != nil {
			return err
		}
		for _, batch := range splitRows(pending.deleted, maxBatchRows) {
			if err := p.consume(ctx, true, stmtDeleteNodes, map[string]any{"vertices": batch}); err != nil {
				return err
			}
		}
		for _, batch := range splitRows(pending.rows, maxBatchRows) {
			if err := p.consume(ctx, true, stmtUpsertModels, map[string]any{"rows": batch}); err != nil {
				return err
			}
		}
	case entities:
		if err := p.checkNodeIdentities(ctx, kindEntity, workspace, pending.nodes); err != nil {
			return err
		}
		for _, batch := range splitRows(pending.rows, maxBatchRows) {
			if err := p.consume(ctx, true, stmtUpsertEntities, map[string]any{"rows": batch}); err != nil {
				return err
			}
		}
	case relations:
		if err := p.checkRelationIdentities(ctx, workspace, pending.rels); err != nil {
			return err
		}
		uniqueEnds := uniqueStrings(pending.ends)
		if err := p.checkNodeIdentities(ctx, kindEntity, workspace, uniqueEnds); err != nil {
			return err
		}
		existing, err := p.loadNodesByID(ctx, entityIDs(workspace, uniqueEnds))
		if err != nil {
			return err
		}
		placeholders := make([]map[string]any, 0)
		for _, key := range uniqueEnds {
			id := recordID(kindEntity, workspace, key)
			if _, exists := existing[id]; exists {
				continue
			}
			placeholders = append(placeholders, map[string]any{
				"id": id, "workspace": workspace, "key": key, "kind": kindEntity,
			})
		}
		for _, batch := range splitRows(placeholders, maxBatchRows) {
			if err := p.consume(ctx, true, stmtUpsertPlaceholders, map[string]any{"rows": batch}); err != nil {
				return err
			}
		}
		for _, batch := range splitRows(pending.rows, maxBatchRows) {
			if err := p.consume(ctx, true, stmtUpsertRelations, map[string]any{"rows": batch}); err != nil {
				return err
			}
		}
	}
	return nil
}

func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

func entityIDs(workspace string, keys []string) []int64 {
	ids := make([]int64, 0, len(keys))
	for _, key := range keys {
		ids = append(ids, recordID(kindEntity, workspace, key))
	}
	return ids
}

func (p *Provider) mutate(ctx context.Context, workspace string, c collection, keys []string, apply func(context.Context, *graphstore.MemoryStore) (model.WriteResult, error)) (model.WriteResult, error) {
	if workspace == "" {
		return model.WriteResult{}, fmt.Errorf("workspace is required")
	}
	ctx, unlock, err := p.lock(ctx)
	if err != nil {
		return model.WriteResult{}, err
	}
	defer unlock()
	if err := p.prepareWorkspace(ctx, workspace); err != nil {
		return model.WriteResult{}, err
	}
	snapshot, err := p.loadSnapshot(ctx, workspace, c, keys)
	if err != nil {
		return model.WriteResult{}, err
	}
	memory := graphstore.NewMemoryStoreFromSnapshot(workspace, snapshot)
	result, err := apply(ctx, memory)
	if err != nil || result.Accepted == 0 {
		return result, err
	}
	pending, err := encodeChanges(workspace, c, memory.SnapshotWorkspace(workspace), result)
	if err != nil {
		return model.WriteResult{}, err
	}
	if err := p.saveChanges(ctx, workspace, c, pending); err != nil {
		return model.WriteResult{}, err
	}
	return result, nil
}

func (p *Provider) PutUModelElements(ctx context.Context, batch model.UModelElementBatch) (model.WriteResult, error) {
	keys := make([]string, 0, len(batch.Elements))
	for _, e := range batch.Elements {
		keys = append(keys, model.UModelElementKey(e))
	}
	return p.mutate(ctx, batch.Workspace, models, keys, func(ctx context.Context, s *graphstore.MemoryStore) (model.WriteResult, error) {
		return s.PutUModelElements(ctx, batch)
	})
}

func (p *Provider) DeleteUModelElements(ctx context.Context, workspace string, ids []string) (model.WriteResult, error) {
	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		keys = append(keys, strings.TrimSpace(id))
	}
	return p.mutate(ctx, workspace, models, keys, func(ctx context.Context, s *graphstore.MemoryStore) (model.WriteResult, error) {
		return s.DeleteUModelElements(ctx, workspace, ids)
	})
}

func (p *Provider) WriteEntities(ctx context.Context, batch model.EntityWriteBatch) (model.WriteResult, error) {
	keys := make([]string, 0, len(batch.Entities))
	for _, e := range batch.Entities {
		keys = append(keys, graphstore.EntityKey(e))
	}
	return p.mutate(ctx, batch.Workspace, entities, keys, func(ctx context.Context, s *graphstore.MemoryStore) (model.WriteResult, error) {
		return s.WriteEntities(ctx, batch)
	})
}

func (p *Provider) WriteRelations(ctx context.Context, batch model.RelationWriteBatch) (model.WriteResult, error) {
	keys := make([]string, 0, len(batch.Relations))
	for _, r := range batch.Relations {
		keys = append(keys, graphstore.RelationKey(r))
	}
	return p.mutate(ctx, batch.Workspace, relations, keys, func(ctx context.Context, s *graphstore.MemoryStore) (model.WriteResult, error) {
		return s.WriteRelations(ctx, batch)
	})
}

func (p *Provider) read(ctx context.Context, workspace string, c collection) (*graphstore.MemoryStore, error) {
	if workspace == "" {
		return nil, fmt.Errorf("workspace is required")
	}
	ctx, unlock, err := p.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	snapshot, err := p.loadSnapshot(ctx, workspace, c, nil)
	if err != nil {
		return nil, err
	}
	return graphstore.NewMemoryStoreFromSnapshot(workspace, snapshot), nil
}

func (p *Provider) GetUModelSnapshot(ctx context.Context, req model.UModelSnapshotRequest) (model.UModelSnapshot, error) {
	s, err := p.read(ctx, req.Workspace, models)
	if err != nil {
		return model.UModelSnapshot{}, err
	}
	if req.Version == "" {
		req.Version = graphstore.ProviderTypeHydraDB
	}
	return s.GetUModelSnapshot(ctx, req)
}

func (p *Provider) QueryEntities(ctx context.Context, plan model.EntityQueryPlan) (model.QueryResult, error) {
	s, err := p.read(ctx, plan.Workspace, entities)
	if err != nil {
		return model.QueryResult{}, err
	}
	return s.QueryEntities(ctx, plan)
}

func (p *Provider) QueryTopo(ctx context.Context, plan model.TopoQueryPlan) (model.QueryResult, error) {
	c := relations
	if plan.GraphCall != nil && plan.GraphCall.Name == "cypher" {
		c |= entities
	}
	s, err := p.read(ctx, plan.Workspace, c)
	if err != nil {
		return model.QueryResult{}, err
	}
	return s.QueryTopo(ctx, plan)
}

func (p *Provider) Capabilities(ctx context.Context) (model.GraphStoreCapabilities, error) {
	c, err := graphstore.NewMemoryStore().Capabilities(ctx)
	c.Timeout = p.timeout.String()
	return c, err
}

func (p *Provider) Health(ctx context.Context) (model.GraphStoreHealth, error) {
	ctx, unlock, err := p.lock(ctx)
	health := model.GraphStoreHealth{
		Provider: graphstore.ProviderTypeHydraDB, Status: "ok",
		Message: "auto-commit writes: a failed multi-statement write can leave a partial result; retrying overwrites the same ids; use one writing provider instance per graph",
	}
	if err != nil {
		health.Status = "unavailable"
		health.Message = "HydraDB database is unavailable"
		return health, err
	}
	defer unlock()
	_, err = p.run(ctx, false, stmtHealth, nil)
	if err != nil {
		health.Status = "unavailable"
		health.Message = "HydraDB database is unavailable"
	}
	return health, err
}
