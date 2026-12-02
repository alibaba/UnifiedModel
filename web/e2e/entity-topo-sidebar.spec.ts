import { expect, test } from '@playwright/test'
import {
  DEFAULT_ENTITY_TOPO_FILTERS,
  ENTITY_TOPO_LIMIT,
  applyEntityTopoCatalog,
  buildEntityTopoData,
  catalogFromCountRows,
  entityTopoCanvasQuery,
  entityTopoDomainCountQuery,
  entityTopoRelationCountQuery,
  entityTopoScopedQuery,
  filterEntityTopoData,
  missingEntityTopoScope,
} from '../src/features/entityTopo/entityTopoModel'

test('sidebar counts keep infra when its edges fall outside the first 1000 relations', () => {
  const rows = [
    ...Array.from({ length: ENTITY_TOPO_LIMIT }, (_, index) => relationRow('app', 'app.app', `app-${index}`, 'middleware', 'middleware.database', `db-${index}`, 'calls')),
    ...Array.from({ length: 50 }, (_, index) => relationRow('infra', 'infra.host', `host-${index}`, 'k8s', 'k8s.node', `node-${index}`, 'runs_on')),
  ]
  expect(rows.length).toBeGreaterThan(ENTITY_TOPO_LIMIT)

  const sample = buildEntityTopoData(queryResult(rows.slice(0, ENTITY_TOPO_LIMIT)), [])
  expect(sample.domains.map((item) => item.domain)).not.toContain('infra')
  expect(sample.clusters.map((item) => item.cluster)).not.toContain('infra@infra.host')

  const catalog = catalogFromCountRows(countDomains(rows), countRelations(rows))
  const withCatalog = applyEntityTopoCatalog(sample, catalog, [])

  expect(withCatalog.domains).toContainEqual({ domain: 'infra', count: 50 })
  expect(withCatalog.clusters).toContainEqual(expect.objectContaining({
    cluster: 'infra@infra.host',
    domain: 'infra',
    entityType: 'infra.host',
    count: 50,
  }))
  expect(withCatalog.relationTypes).toContainEqual({ type: 'runs_on', count: 50 })
  expect(withCatalog.catalog?.entityCount).toBe(ENTITY_TOPO_LIMIT * 2 + 100)
})

test('selecting a domain missing from the sample issues a filtered follow-up and shows its hosts', () => {
  const rows = [
    ...Array.from({ length: ENTITY_TOPO_LIMIT }, (_, index) => relationRow('app', 'app.app', `app-${index}`, 'middleware', 'middleware.database', `db-${index}`, 'calls')),
    ...Array.from({ length: 3 }, (_, index) => relationRow('infra', 'infra.host', `host-${index}`, 'k8s', 'k8s.node', `node-${index}`, 'runs_on')),
  ]
  const sample = buildEntityTopoData(queryResult(rows.slice(0, ENTITY_TOPO_LIMIT)), [])
  const catalog = catalogFromCountRows(countDomains(rows), countRelations(rows))
  const filters = { ...DEFAULT_ENTITY_TOPO_FILTERS, domains: ['infra'] }

  expect(missingEntityTopoScope(sample.nodes, { ...DEFAULT_ENTITY_TOPO_FILTERS, domains: ['app'] })).toBeNull()
  const scope = missingEntityTopoScope(sample.nodes, filters)
  expect(scope).toEqual({ domains: ['infra'], entityTypes: [] })

  const request = entityTopoScopedQuery(scope || { domains: [], entityTypes: [] })
  expect(request?.parameters).toEqual({ domain: 'infra' })
  expect(request?.query).toContain('WHERE (src.__domain__ = $domain OR dest.__domain__ = $domain)')
  expect(request?.query).toContain('LIMIT 1000')
  expect(request?.query).not.toContain("infra' ")

  const typeScope = missingEntityTopoScope(sample.nodes, { ...DEFAULT_ENTITY_TOPO_FILTERS, types: ['infra@infra.host'] })
  expect(typeScope).toEqual({ domains: [], entityTypes: ['infra.host'] })
  const typeRequest = entityTopoScopedQuery(typeScope || { domains: [], entityTypes: [] })
  expect(typeRequest?.parameters).toEqual({ type: 'infra.host' })
  expect(typeRequest?.query).toContain('(src.__entity_type__ = $type OR dest.__entity_type__ = $type)')

  const unsafe = entityTopoScopedQuery({ domains: ["infra' OR '1'='1"], entityTypes: [] })
  expect(unsafe).toBeNull()

  const followUp = applyEntityTopoCatalog(
    buildEntityTopoData(queryResult(rows.slice(ENTITY_TOPO_LIMIT)), []),
    catalog,
    [],
  )
  const visible = filterEntityTopoData(followUp, filters)
  expect(visible.nodes.filter((node) => node.endpoint.entityType === 'infra.host').map((node) => node.endpoint.entityId).sort()).toEqual(['host-0', 'host-1', 'host-2'])
  expect(followUp.domains).toContainEqual({ domain: 'infra', count: 3 })
  expect(followUp.catalog?.entityCount).toBeGreaterThan(visible.nodes.length)
})

test('EntityTopo requests aggregate counts and keeps the canvas query limited to 1000', async ({ page }) => {
  const queryRequests: Array<{ query?: string; limit?: number }> = []

  await page.route('**/healthz', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        status: 'ok',
        graphstore: { provider: 'memory', status: 'ok' },
      }),
    })
  })
  await page.route('**/api/v1/workspaces/demo', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        id: 'demo',
        name: 'Demo',
        paths: { root: '/tmp/demo' },
        status: 'active',
        resource_version: 1,
        created_at: '2026-08-10T00:00:00Z',
        updated_at: '2026-08-10T00:00:00Z',
      }),
    })
  })
  await page.route('**/api/v1/query/demo/execute', async (route) => {
    queryRequests.push(route.request().postDataJSON() as { query?: string; limit?: number })
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        columns: [],
        rows: [],
        page: { limit: queryRequests.at(-1)?.limit },
      }),
    })
  })

  await page.goto('/workspaces/demo/entity-topo')

  await expect.poll(() => queryRequests.map((request) => request.query)).toEqual(expect.arrayContaining([
    entityTopoCanvasQuery(),
    entityTopoDomainCountQuery(),
    entityTopoRelationCountQuery(),
  ]))
  expect(queryRequests).toContainEqual(expect.objectContaining({
    query: entityTopoCanvasQuery(),
    limit: 1000,
  }))
  for (const request of queryRequests) {
    expect(request.limit ?? 0).toBeLessThanOrEqual(1000)
  }
  expect(entityTopoCanvasQuery()).toContain('LIMIT 1000')
  expect(entityTopoDomainCountQuery()).toContain('count(*)')
  expect(entityTopoRelationCountQuery()).toContain('count(*)')
})

function relationRow(srcDomain: string, srcType: string, srcId: string, destDomain: string, destType: string, destId: string, relationType: string) {
  return {
    src: {
      __domain__: srcDomain,
      __entity_type__: srcType,
      __entity_id__: srcId,
      name: srcId,
    },
    dest: {
      __domain__: destDomain,
      __entity_type__: destType,
      __entity_id__: destId,
      name: destId,
    },
    relation: { __relation_type__: relationType },
  }
}

function queryResult(rows: Array<Record<string, unknown>>) {
  return { columns: ['src', 'relation', 'dest'], rows, page: {} }
}

function countDomains(rows: Array<ReturnType<typeof relationRow>>) {
  const counts = new Map<string, number>()
  for (const row of rows) {
    add(counts, `${row.src.__domain__}\n${row.src.__entity_type__}`)
    add(counts, `${row.dest.__domain__}\n${row.dest.__entity_type__}`)
  }
  return [...counts.entries()].map(([key, count]) => {
    const [domain, type] = key.split('\n')
    return { domain, type, c: count }
  })
}

function countRelations(rows: Array<ReturnType<typeof relationRow>>) {
  const counts = new Map<string, number>()
  for (const row of rows) add(counts, row.relation.__relation_type__)
  return [...counts.entries()].map(([type, count]) => ({ type, c: count }))
}

function add(counts: Map<string, number>, key: string) {
  counts.set(key, (counts.get(key) || 0) + 1)
}
