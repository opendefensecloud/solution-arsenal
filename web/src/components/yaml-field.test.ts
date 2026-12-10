// Copyright 2026 BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, vi } from 'vitest'
import { act, render, screen, waitFor } from '@testing-library/react'
import { createElement } from 'react'
import { undo } from '@codemirror/commands'
import { EditorView } from '@codemirror/view'
import { parseYaml, stringifyYaml, YamlField } from './yaml-field'

describe('parseYaml', () => {
  it('treats blank input as unset', () => {
    expect(parseYaml(' \n\n\t')).toEqual({ ok: true, value: undefined })
  })

  it('parses YAML', () => {
    expect(parseYaml('a: 1\nb:\n  - x\n  - y')).toEqual({
      ok: true,
      value: { a: 1, b: ['x', 'y'] },
    })
  })

  it('parses JSON too (YAML is a superset)', () => {
    expect(parseYaml('{"a": 1}')).toEqual({ ok: true, value: { a: 1 } })
  })

  it('reports an error on malformed YAML', () => {
    const r = parseYaml('a: [1, 2')
    expect(r.ok).toBe(false)
  })
})

describe('stringifyYaml', () => {
  it('leaves unset values blank', () => {
    expect(stringifyYaml(undefined)).toBe('')
  })

  it.each([
    ['|-', ''],
    ['|', '\n'],
    ['|+', '\n\n'],
  ])('round-trips a trailing %s block scalar', (header, suffix) => {
    const value = { text: `first\nlast${suffix}` }
    const yaml = stringifyYaml(value)
    expect(yaml.split('\n', 1)[0]).toBe(`text: ${header}`)
    expect(parseYaml(yaml)).toEqual({ ok: true, value })
  })

  it('keeps spaces before the final document newline', () => {
    const value = { text: 'first\nlast  ' }
    expect(parseYaml(stringifyYaml(value))).toEqual({ ok: true, value })
  })
})

it('marks a forward alias on its own line and clears the diagnostic when resolved', async () => {
  const label = 'Userdata (YAML)'
  const onChange = vi.fn()
  const value = 'base: &base 1\nvalid: *base\nalias: *later # comment\nlater: &later 2'
  const { rerender, unmount } = render(createElement(YamlField, { label, value, onChange }))
  try {
    const textbox = screen.getByRole('textbox', { name: label })
    await waitFor(() => {
      expect(textbox).toHaveAccessibleDescription(/unresolved alias.*later/i)
      expect(textbox.querySelector('.cm-yaml-error-line')).toHaveTextContent(
        /^alias: \*later # comment$/
      )
      expect(textbox.querySelector('.cm-lintRange-error')).toHaveTextContent(/^\*later$/)
    })

    const resolved = 'base: &base 1\nvalid: *base\nlater: &later 2\nalias: *later # comment'
    rerender(createElement(YamlField, { label, value: resolved, onChange }))
    await waitFor(() => expect(textbox).not.toHaveAttribute('aria-invalid'))
    expect(textbox.querySelector('.cm-yaml-error-line, .cm-lintRange-error')).toBeNull()
    expect(parseYaml(resolved)).toEqual({
      ok: true,
      value: { base: 1, valid: 1, later: 2, alias: 2 },
    })
  } finally {
    unmount()
  }
})

it('clears live validation and undo history when the controlled document is reset', async () => {
  const label = 'Userdata (YAML)'
  const onChange = vi.fn()
  const draft = 'alias: *missing'
  const { rerender, unmount } = render(createElement(YamlField, { label, value: 'a: 1', onChange }))
  try {
    const textbox = screen.getByRole('textbox', { name: label })
    const view = EditorView.findFromDOM(textbox.closest<HTMLElement>('.cm-editor')!)!
    act(() => view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: draft } }))
    rerender(createElement(YamlField, { label, value: draft, onChange }))
    await waitFor(() => {
      expect(textbox).toHaveAccessibleDescription(/unresolved alias/i)
      expect(textbox.querySelector('.cm-lintRange-error')).toHaveTextContent(/^\*missing$/)
    })

    rerender(createElement(YamlField, { label, value: '', onChange }))
    act(() => {
      undo(view)
    })
    expect(screen.getByText('key: value')).toBeInTheDocument()
    expect(onChange).toHaveBeenCalledExactlyOnceWith(draft)
    await waitFor(() => expect(textbox).not.toHaveAttribute('aria-invalid'))
  } finally {
    unmount()
  }
})
