// Copyright 2026 BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, vi, afterEach } from 'vitest'
import { render, screen, cleanup } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { Condition, Release, ReleaseBinding, Target } from '@/api/types'
import { PipelinePage } from './index'

const { bindings, list, NOW } = vi.hoisted(() => ({
  bindings: { items: [] as ReleaseBinding[] },
  list: (name: string, items: () => unknown[]) => ({
    list: (namespace: string) => ({
      queryKey: [name, namespace],
      queryFn: () => Promise.resolve({ items: items() }),
    }),
  }),
  NOW: '2026-11-09T12:00:00Z',
}))

vi.mock('@/api/queries', () => ({
  releaseQueries: list('releases', () => [
    {
      metadata: { name: 'app', namespace: 'team-a', creationTimestamp: NOW },
      spec: {},
    } as unknown as Release,
  ]),
  targetQueries: list('targets', () => [
    {
      metadata: { name: 'edge-01', namespace: 'team-a', creationTimestamp: NOW },
      spec: { renderRegistryRef: { name: 'reg' } },
    } satisfies Target,
  ]),
  releaseBindingQueries: list('releasebindings', () => bindings.items),
  renderTaskQueries: list('rendertasks', () => []),
}))
vi.mock('@/hooks/useSSE', () => ({ useSSE: () => {} }))
vi.mock('@/hooks/useNamespace', () => ({ useNamespace: () => ({ namespace: 'team-a' }) }))

const binding = (deployed?: Partial<Condition>, name = 'app-edge-01'): ReleaseBinding => ({
  metadata: { name, namespace: 'team-a', creationTimestamp: NOW },
  spec: { targetRef: { name: 'edge-01' }, releaseRef: { name: 'app' } },
  status: deployed && {
    conditions: [
      { type: 'Deployed', status: 'False', message: '', lastTransitionTime: NOW, ...deployed },
    ] as Condition[],
  },
})

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  render(
    <QueryClientProvider client={client}>
      <PipelinePage />
    </QueryClientProvider>
  )
}

describe('PipelinePage', () => {
  afterEach(cleanup)

  it('shows a filtered binding as Skipped with the reason', async () => {
    const message = 'uniqueName "app" is taken by team-a/other'
    bindings.items = [binding({ reason: 'Filtered', message })]
    renderPage()

    expect(await screen.findByText('Skipped')).toBeTruthy()
    expect(screen.getByTitle(message)).toBeTruthy()
    // Only the release row header, which has no RenderTask either.
    expect(screen.getAllByText('Pending')).toHaveLength(1)
  })

  it('shows an unresolved binding as Unresolved', async () => {
    bindings.items = [binding({ status: 'Unknown', reason: 'Unresolved', message: 'no grant' })]
    renderPage()

    expect(await screen.findByTitle('no grant')).toBeTruthy()
  })

  it('follows the accepted binding when another one for the same cell is filtered', async () => {
    bindings.items = [
      binding({ status: 'True', reason: 'Ready' }, 'manual'),
      binding({ reason: 'Filtered', message: 'duplicate' }, 'from-profile'),
    ]
    renderPage()

    expect(await screen.findAllByText('Pending')).toHaveLength(2)
    expect(screen.queryByText('Skipped')).toBeNull()
  })

  it('follows the accepted binding when an unresolved one for the same cell comes first', async () => {
    bindings.items = [
      binding({ status: 'Unknown', reason: 'Unresolved', message: 'orphaned' }, 'orphan'),
      binding({ status: 'True', reason: 'Ready' }, 'manual'),
    ]
    renderPage()

    expect(await screen.findAllByText('Pending')).toHaveLength(2)
    expect(screen.queryByTitle('orphaned')).toBeNull()
  })

  it('shows a bound, unrendered binding as Pending', async () => {
    bindings.items = [binding()]
    renderPage()

    // The release row header says Pending too.
    expect(await screen.findAllByText('Pending')).toHaveLength(2)
  })
})
